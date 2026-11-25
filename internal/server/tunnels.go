//go:build !agent && !client

package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"zz/internal/notify"
	"zz/internal/proto"
	"zz/internal/signer"
	"zz/internal/store"
	"zz/internal/transport"
)

// pingEvery / pingTimeout / pingMaxFail:10s 心跳 ×3 判死(PROJECT.md)。
const (
	pingEvery    = 10 * time.Second
	pingTimeout  = 5 * time.Second
	pingMaxFail  = 3
	udpCallWait  = 5 * time.Second
	pushWait     = 8 * time.Second
)

// backoffs 是断线重连退避序列。
var backoffs = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute}

// route 是 agent 侧 sid → 客户端会话(sid) 的回程路由。
type route struct {
	sess      *clientSession
	clientSid uint32
	tunnel    *agentTunnel
}

// TunnelMgr 管理每云一条出站隧道。
type TunnelMgr struct {
	st     *store.Store
	signer *signer.Signer
	cert   tls.Certificate
	stateDir string
	log    *slog.Logger
	notify *notify.Notifier

	mu      sync.Mutex
	tunnels map[string]*agentTunnel
	routes  map[uint32]*route
	nextSid uint32
}

// NewTunnelMgr 构造隧道管理器。
func NewTunnelMgr(st *store.Store, sg *signer.Signer, cert tls.Certificate, stateDir string, nf *notify.Notifier, logger *slog.Logger) *TunnelMgr {
	return &TunnelMgr{
		st: st, signer: sg, cert: cert, stateDir: stateDir, log: logger, notify: nf,
		tunnels: make(map[string]*agentTunnel),
		routes:  make(map[uint32]*route),
	}
}

// agentTunnel 是一条到某云 agent 的隧道。
type agentTunnel struct {
	mgr     *TunnelMgr
	agent   store.Agent
	conn    transport.Conn
	ctrl    transport.Stream
	ctrlMu  sync.Mutex // 串行化控制流写(push/udp_open/udp_close/ping)
	pendMu  sync.Mutex
	pendingUDP map[uint32]chan *proto.UDPOpenResp
	pendingPong map[uint64]chan struct{}
	pendingCfg  chan *proto.ConfigAck
	closeOnce sync.Once
	closeCh   chan struct{}
}

// Manage 运行某云的隧道管理循环(重连退避 5s→30s→2m→5m)。
func (m *TunnelMgr) Manage(ctx context.Context, ag store.Agent) {
	bi := 0
	for {
		if ctx.Err() != nil {
			return
		}
		conn, err := m.dialAgent(ctx, ag)
		if err != nil {
			_ = m.st.UpdateAgentStatus(ctx, ag.ID, "offline")
			m.log.Warn("tunnel dial failed", "cloud", ag.CloudID, "endpoint", ag.Endpoint, "err", err)
			if !sleepCtx(ctx, backoffs[bi]) {
				return
			}
			bi = min(bi+1, len(backoffs)-1)
			continue
		}
		bi = 0
		t := m.attach(ag, conn)
		m.log.Info("tunnel up", "cloud", ag.CloudID, "transport", conn.Transport(), "remote", conn.RemoteAddr().String())
		_ = m.st.UpdateAgentStatus(ctx, ag.ID, "online")

		go t.readLoop(ctx)
		go t.returnPump(ctx)
		go t.pingLoop(ctx)
		// 连上即推最新配置(上线即推配置)
		if err := m.PushLatest(ctx, ag.CloudID); err != nil {
			m.log.Warn("initial config push", "cloud", ag.CloudID, "err", err)
		}

		select {
		case <-ctx.Done():
			t.kill()
			return
		case <-t.closeCh:
			m.log.Warn("tunnel down", "cloud", ag.CloudID)
			_ = m.st.UpdateAgentStatus(ctx, ag.ID, "offline")
			m.detach(t)
			if !sleepCtx(ctx, backoffs[bi]) {
				return
			}
			bi = min(bi+1, len(backoffs)-1)
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (m *TunnelMgr) dialAgent(ctx context.Context, ag store.Agent) (transport.Conn, error) {
	pin, err := transport.ParsePin(ag.CertFP)
	if err != nil {
		return nil, fmt.Errorf("bad agent cert fp: %w", err)
	}
	d := &transport.Dialer{
		ALPN:         agentALPN,
		ServerPin:    pin,
		Cert:         &m.cert,
		LastGoodPath: filepath.Join(m.stateDir, "lastgood-"+ag.CloudID+".json"),
	}
	return d.Dial(ctx, ag.Endpoint)
}

// agentALPN 与 agent 包保持一致(zz-agent/1)。
const agentALPN = "zz-agent/1"

// attach 注册新隧道(同云旧隧道关闭;单活)。
func (m *TunnelMgr) attach(ag store.Agent, conn transport.Conn) *agentTunnel {
	ctrl, err := conn.OpenStream(context.Background(), proto.RoleControl)
	if err != nil {
		conn.Close()
		// 返回一个已死的隧道占位,让调用方走重建逻辑
		t := &agentTunnel{mgr: m, agent: ag, conn: conn, closeCh: make(chan struct{})}
		t.kill()
		return t
	}
	t := &agentTunnel{
		mgr: m, agent: ag, conn: conn, ctrl: ctrl,
		pendingUDP: make(map[uint32]chan *proto.UDPOpenResp),
		pendingPong: make(map[uint64]chan struct{}),
		pendingCfg:  make(chan *proto.ConfigAck, 1),
		closeCh:    make(chan struct{}),
	}
	m.mu.Lock()
	if old := m.tunnels[ag.CloudID]; old != nil {
		go old.kill()
	}
	m.tunnels[ag.CloudID] = t
	m.mu.Unlock()
	return t
}

func (m *TunnelMgr) detach(t *agentTunnel) {
	m.mu.Lock()
	if m.tunnels[t.agent.CloudID] == t {
		delete(m.tunnels, t.agent.CloudID)
	}
	// 清理该隧道的 sid 路由
	for sid, r := range m.routes {
		if r.tunnel == t {
			delete(m.routes, sid)
		}
	}
	m.mu.Unlock()
}

// Get 返回某云的活跃隧道(无则 nil)。
func (m *TunnelMgr) Get(cloudID string) *agentTunnel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tunnels[cloudID]
}

// KillAllTunnels 强制断开全部服务端↔agent 隧道(测试/运维用)。
func (m *TunnelMgr) KillAllTunnels() { m.killAll() }

func (m *TunnelMgr) killAll() {
	m.mu.Lock()
	ts := make([]*agentTunnel, 0, len(m.tunnels))
	for _, t := range m.tunnels {
		ts = append(ts, t)
	}
	m.mu.Unlock()
	for _, t := range ts {
		t.kill()
	}
}

func (t *agentTunnel) kill() {
	t.closeOnce.Do(func() {
		close(t.closeCh)
		t.conn.Close()
	})
}

// unregisterRoute 删除 agent 侧 sid 的回程路由。
func (t *agentTunnel) unregisterRoute(agentSid uint32) {
	t.mgr.mu.Lock()
	delete(t.mgr.routes, agentSid)
	t.mgr.mu.Unlock()
}

// readLoop 控制流读取分发。
func (t *agentTunnel) readLoop(ctx context.Context) {
	for {
		env, err := proto.ReadControlFrame(t.ctrl)
		if err != nil {
			t.kill()
			return
		}
		switch env.Type {
		case proto.TypeConfigAck:
			var ack proto.ConfigAck
			if err := env.Decode(&ack); err == nil {
				select {
				case t.pendingCfg <- &ack:
				default:
				}
			}
		case proto.TypeUDPOpenResp:
			var resp proto.UDPOpenResp
			if err := env.Decode(&resp); err == nil {
				t.pendMu.Lock()
				if ch := t.pendingUDP[resp.SID]; ch != nil {
					delete(t.pendingUDP, resp.SID)
					select {
					case ch <- &resp:
					default:
					}
				}
				t.pendMu.Unlock()
			}
		case proto.TypePong:
			var pong proto.Pong
			_ = env.Decode(&pong)
			t.pendMu.Lock()
			if ch := t.pendingPong[env.Seq]; ch != nil {
				delete(t.pendingPong, env.Seq)
				close(ch)
			}
			t.pendMu.Unlock()
		case proto.TypeAlarm:
			var alarm proto.Alarm
			_ = env.Decode(&alarm)
			t.mgr.log.Warn("agent alarm", "cloud", t.agent.CloudID, "code", alarm.Code, "detail", alarm.Detail)
			detail := fmt.Sprintf("E%d %s", alarm.Code, alarm.Detail)
			_ = t.mgr.st.Log(context.Background(), "agent:"+t.agent.CloudID, "alarm", t.agent.Name, detail)
			t.mgr.notify.Send("agent/"+t.agent.CloudID, detail)
		case proto.TypeStats:
			var st proto.Stats
			if err := env.Decode(&st); err == nil {
				t.mgr.log.Info("agent stats", "cloud", t.agent.CloudID, "streams", st.Streams, "fd", st.FD, "memKB", st.MemKB, "rtt", st.RTTms)
			}
		}
	}
}

// returnPump agent→客户端 数据报回程。
func (t *agentTunnel) returnPump(ctx context.Context) {
	for {
		b, err := t.conn.ReceiveDatagram(ctx)
		if err != nil {
			t.kill()
			return
		}
		agentSid, payload, err := proto.DecodeDatagram(b)
		if err != nil {
			continue
		}
		t.mgr.mu.Lock()
		r := t.mgr.routes[agentSid]
		t.mgr.mu.Unlock()
		if r == nil {
			continue // 会话已关,静默丢弃(UDP 语义)
		}
		if frame := proto.EncodeDatagram(nil, r.clientSid, payload); frame != nil {
			if err := r.sess.conn.SendDatagram(frame); err != nil {
				continue
			}
		}
	}
}

// pingLoop 10s 心跳,连续 3 次无回应判死。
func (t *agentTunnel) pingLoop(ctx context.Context) {
	seq := uint64(0)
	fails := 0
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.closeCh:
			return
		case <-ticker.C:
		}
		seq++
		resp := make(chan struct{}, 1)
		env := proto.NewEnvelope(proto.TypePing, proto.Ping{SentAt: time.Now().UnixMilli()})
		env.Seq = seq
		t.pendMu.Lock()
		t.pendingPong[seq] = resp
		t.pendMu.Unlock()
		t.ctrlMu.Lock()
		_ = t.ctrl.SetWriteDeadline(time.Now().Add(3 * time.Second))
		err := proto.WriteControlFrame(t.ctrl, env)
		_ = t.ctrl.SetWriteDeadline(time.Time{})
		t.ctrlMu.Unlock()
		if err != nil {
			fails++
		} else {
			select {
			case <-resp:
				fails = 0
			case <-time.After(pingTimeout):
				fails++
			case <-t.closeCh:
				return
			}
		}
		t.pendMu.Lock()
		delete(t.pendingPong, seq)
		t.pendMu.Unlock()
		if fails >= pingMaxFail {
			t.mgr.log.Warn("tunnel ping dead", "cloud", t.agent.CloudID, "fails", fails)
			t.kill()
			return
		}
	}
}

// sendUDPOpen 在 agent 控制流上建 UDP 会话并等应答。
func (t *agentTunnel) sendUDPOpen(channelID string, agentSid uint32) error {
	ch := make(chan *proto.UDPOpenResp, 1)
	t.pendMu.Lock()
	t.pendingUDP[agentSid] = ch
	t.pendMu.Unlock()
	t.ctrlMu.Lock()
	_ = t.ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := proto.WriteControlFrame(t.ctrl, proto.NewEnvelope(proto.TypeUDPOpen, proto.UDPOpen{
		SID: agentSid, ChannelID: channelID,
	}))
	_ = t.ctrl.SetWriteDeadline(time.Time{})
	t.ctrlMu.Unlock()
	if err != nil {
		t.pendMu.Lock()
		delete(t.pendingUDP, agentSid)
		t.pendMu.Unlock()
		return &proto.Error{Code: proto.E3001, Msg: err.Error()}
	}
	select {
	case resp := <-ch:
		if resp.OK {
			return nil
		}
		return &proto.Error{Code: resp.Code, Msg: resp.Msg}
	case <-time.After(udpCallWait):
		t.pendMu.Lock()
		delete(t.pendingUDP, agentSid)
		t.pendMu.Unlock()
		return &proto.Error{Code: proto.E3001, Msg: "agent udp_open timeout"}
	case <-t.closeCh:
		return &proto.Error{Code: proto.E3001, Msg: "tunnel down"}
	}
}

// sendUDPClose 尽力关闭 agent 侧 UDP 会话。
func (t *agentTunnel) sendUDPClose(agentSid uint32) {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	select {
	case <-t.closeCh:
		return
	default:
	}
	_ = t.ctrl.SetWriteDeadline(time.Now().Add(3 * time.Second))
	_ = proto.WriteControlFrame(t.ctrl, proto.NewEnvelope(proto.TypeUDPClose, proto.UDPClose{SID: agentSid}))
	_ = t.ctrl.SetWriteDeadline(time.Time{})
}

// allocRoute 分配 agent 侧 sid 并登记回程路由。
func (m *TunnelMgr) allocRoute(sess *clientSession, clientSid uint32, tun *agentTunnel) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextSid++
	sid := m.nextSid
	m.routes[sid] = &route{sess: sess, clientSid: clientSid, tunnel: tun}
	sess.mu.Lock()
	sess.udp[clientSid] = &udpRoute{tunnel: tun, agentSid: sid}
	sess.mu.Unlock()
	return sid
}

func (m *TunnelMgr) unregisterRoute(agentSid uint32) {
	m.mu.Lock()
	delete(m.routes, agentSid)
	m.mu.Unlock()
}

// PushLatest 推送某云最新签名配置并等 ack。
func (m *TunnelMgr) PushLatest(ctx context.Context, cloudID string) error {
	blob, sig, version, _, err := m.st.LatestConfig(ctx, cloudID)
	if err != nil {
		return err
	}
	if version == 0 {
		return nil // 尚无配置
	}
	t := m.Get(cloudID)
	if t == nil {
		return nil // 离线;连上时会推
	}
	// 清空旧 ack 槽
	select {
	case <-t.pendingCfg:
	default:
	}
	t.ctrlMu.Lock()
	_ = t.ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err = proto.WriteControlFrame(t.ctrl, proto.NewEnvelope(proto.TypeConfigPush, proto.ConfigPush{
		Version: version, Blob: blob, Sig: sig,
	}))
	_ = t.ctrl.SetWriteDeadline(time.Time{})
	t.ctrlMu.Unlock()
	if err != nil {
		return err
	}
	select {
	case ack := <-t.pendingCfg:
		if !ack.OK {
			_ = m.st.UpdateAgentStatus(ctx, t.agent.ID, "degraded")
			return fmt.Errorf("agent rejected config v%d: %s", ack.Version, ack.Msg)
		}
		_ = m.st.UpdateAgentConfigState(ctx, t.agent.ID, ack.Version, ack.ConfigSha256)
		m.log.Info("config pushed", "cloud", cloudID, "version", ack.Version, "sha256", ack.ConfigSha256[:16]+"…")
		return nil
	case <-time.After(pushWait):
		return fmt.Errorf("config push timeout (v%d)", version)
	case <-t.closeCh:
		return fmt.Errorf("tunnel down during push")
	}
}
