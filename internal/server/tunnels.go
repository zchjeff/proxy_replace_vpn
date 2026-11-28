//go:build !agent && !client

package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"zz/internal/notify"
	"zz/internal/proto"
	"zz/internal/signer"
	"zz/internal/store"
	"zz/internal/transport"
)

// pingEvery / pingTimeout / pingMaxFail:10s 心跳 ×3 判死(PROJECT.md)。
const (
	pingEvery   = 10 * time.Second
	pingTimeout = 5 * time.Second
	pingMaxFail = 3
	udpCallWait = 5 * time.Second
	pushWait    = 8 * time.Second
	testCallWait = 8 * time.Second // 连接测试等 agent 应答
)

// alarmDedupWindow:同一条 agent 告警(同详情)在窗口内只落库一次;
// agent 拒收配置时每轮都会发同一条 alarm,不抑制就会刷爆 change_logs。
const alarmDedupWindow = 10 * time.Minute

// alarmSeenMax:去重表条目上限,超过时清理过期项。
const alarmSeenMax = 64

// configPollEvery / configRetryMax:配置轮询间隔与被拒后的重推退避上限。
// 被拒是确定性失败(多为两端 cap/白名单不一致),3s 一次死循环只会刷日志;
// 但重推不能停——上机改完 cap 后要能自愈,所以退避封顶 30s。
const (
	configPollEvery = 3 * time.Second
	configRetryMax  = 30 * time.Second
)

// nextConfigRetry 返回下一档重推间隔:3s→6s→12s→24s→30s 封顶。
func nextConfigRetry(d time.Duration) time.Duration {
	d *= 2
	if d > configRetryMax {
		return configRetryMax
	}
	return d
}

// backoffs 是已上线过的 agent 断线重拨退避序列,封顶 30s:
// agent 重启/升级是常规运维动作,恢复必须快;30s 下限足够避免打爆对端。
var backoffs = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second}

// route 是 agent 侧 sid → 客户端会话(sid) 的回程路由。
type route struct {
	sess      *clientSession
	clientSid uint32
	tunnel    *agentTunnel
}

// TunnelMgr 管理每云一条出站隧道。
type TunnelMgr struct {
	st       *store.Store
	signer   *signer.Signer
	cert     tls.Certificate
	stateDir string
	log      *slog.Logger
	notify   *notify.Notifier

	mu      sync.Mutex
	tunnels map[string]*agentTunnel
	routes  map[uint32]*route
	nextSid uint32
	stopped map[string]bool // 已清理的云:探测循环退出,不再重拨
	manages map[string]*manageHandle
}

// manageHandle 标识一条 Manage 循环,Restart 时用于取消旧循环。
type manageHandle struct {
	cancel context.CancelFunc
}

// NewTunnelMgr 构造隧道管理器。
func NewTunnelMgr(st *store.Store, sg *signer.Signer, cert tls.Certificate, stateDir string, nf *notify.Notifier, logger *slog.Logger) *TunnelMgr {
	return &TunnelMgr{
		st: st, signer: sg, cert: cert, stateDir: stateDir, log: logger, notify: nf,
		tunnels: make(map[string]*agentTunnel),
		routes:  make(map[uint32]*route),
		stopped: make(map[string]bool),
		manages: make(map[string]*manageHandle),
	}
}

// agentTunnel 是一条到某云 agent 的隧道。
type agentTunnel struct {
	mgr         *TunnelMgr
	agent       store.Agent
	conn        transport.Conn
	ctrl        transport.Stream
	ctrlMu      sync.Mutex // 串行化控制流写(push/udp_open/udp_close/ping)
	pushMu      sync.Mutex // 串行化配置推送(立即推送与轮询补偿可能并发)
	pendMu      sync.Mutex
	pendingUDP  map[uint32]chan *proto.UDPOpenResp
	pendingPong map[uint64]pongWaiter
	pendingTest map[uint64]chan *proto.TestTargetResp
	nextTest    atomic.Uint64 // 连接测试请求 id 分配
	pingSeq     atomic.Uint64 // ping seq 分配(心跳与 pingOnce 共用,避免撞 pendingPong 键)
	pendingCfg  chan *proto.ConfigAck
	closeOnce   sync.Once
	closeCh     chan struct{}
	statMu      sync.Mutex
	lastStats   proto.Stats
	lastRTT     int64
	// alarmSeen:同一条 alarm 细节的最近落库时间,抑制重复刷 change_logs。
	// 只在 readLoop 这一条协程里读写,不需要加锁。
	alarmSeen map[string]time.Time
}

// pongWaiter 记录一次 Ping 的发出时间,收到 Pong 时算 RTT。
type pongWaiter struct {
	ch     chan struct{}
	sentAt time.Time
}

// Manage 运行某云的隧道管理循环(重连退避 5s→30s→2m→5m)。
func (m *TunnelMgr) Manage(ctx context.Context, ag store.Agent) {
	bi := 0
	for {
		if ctx.Err() != nil {
			return
		}
		if m.isStopped(ag.CloudID) {
			m.log.Info("tunnel stopped", "cloud", ag.CloudID)
			return
		}
		// 每轮重拨前从 DB 刷新 endpoint/指纹:出包会更新 agents 行,
		// 重装后旧进程死掉时下一轮就能用新 pin 连上,不必重启 ZZ。
		if fresh, ok := m.latestAgent(ctx, ag.CloudID); ok && fresh.Endpoint != "" {
			ag = fresh
		}
		conn, err := m.dialAgent(ctx, ag)
		if err != nil {
			_ = m.st.UpdateAgentStatus(ctx, ag.ID, "offline")
			m.log.Warn("tunnel dial failed", "cloud", ag.CloudID, "endpoint", ag.Endpoint, "err", err)
			// 刚出包、尚未装机的 agent 拨不通是正常状态(等待上线),
			// 不产生告警;只有曾经上线过的 agent 掉线才提示。
			// 指纹/证书错误无论何时都记一条(可能是装错包或中间人)。
			lower := strings.ToLower(err.Error())
			handshake := strings.Contains(lower, "fingerprint") || strings.Contains(lower, "certificate")
			seen := int64(0)
			if agents, lerr := m.st.ListAgents(ctx); lerr == nil {
				for _, a := range agents {
					if a.CloudID == ag.CloudID {
						seen = a.LastSeen
						break
					}
				}
			}
			if handshake {
				_ = m.st.AddAlert(ctx, ag.CloudID, "handshake", err.Error())
			} else if seen > 0 {
				_ = m.st.AddAlert(ctx, ag.CloudID, "tunnel_dial", err.Error())
			}
			// 尚未上线的新 agent 按 15s 探测(等待装机),不退避;
			// 已上线过的掉线按 5s→15s→30s(封顶)退避,重启/升级后 ≤30s 内重连。
			delay := backoffs[bi]
			if seen == 0 && !handshake {
				delay = 15 * time.Second
			} else {
				bi = min(bi+1, len(backoffs)-1)
			}
			if !sleepCtx(ctx, delay) {
				return
			}
			continue
		}
		bi = 0
		t := m.attach(ag, conn)
		m.log.Info("tunnel up", "cloud", ag.CloudID, "transport", conn.Transport(), "remote", conn.RemoteAddr().String())
		_ = m.st.UpdateAgentStatus(ctx, ag.ID, "online")

		go t.readLoop(ctx)
		go t.returnPump(ctx)
		go t.pingLoop(ctx)
		go t.statsLoop(ctx)
		go m.watchConfig(ctx, t)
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

// Restart 用最新的 agent 配置重开某云的 Manage 循环:先取消旧循环并断开
// 当前隧道,再按新 endpoint/指纹拨号。登记/出包/改 endpoint 后调用,
// 否则运行期新增的 agent 永远没有拨号者。
func (m *TunnelMgr) Restart(ctx context.Context, ag store.Agent) {
	m.mu.Lock()
	if old := m.manages[ag.CloudID]; old != nil {
		old.cancel()
	}
	delete(m.stopped, ag.CloudID)
	hctx, cancel := context.WithCancel(ctx)
	h := &manageHandle{cancel: cancel}
	m.manages[ag.CloudID] = h
	oldTun := m.tunnels[ag.CloudID]
	m.mu.Unlock()

	if oldTun != nil {
		oldTun.kill()
	}
	go func() {
		m.Manage(hctx, ag)
		m.mu.Lock()
		if m.manages[ag.CloudID] == h {
			delete(m.manages, ag.CloudID)
		}
		m.mu.Unlock()
	}()
}

// WatchAgents 周期对齐 agents 表与拨号循环。
// CLI add-agent / package 直接写库、没有进程内通知;没有这个补偿,
// 服务端不重启就永远不会为 CLI 新登记的 agent 起 Manage 循环。
func (m *TunnelMgr) WatchAgents(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			agents, err := m.st.ListAgents(ctx)
			if err != nil {
				continue
			}
			for _, ag := range agents {
				m.Ensure(ctx, ag)
			}
		}
	}
}

// Ensure 在尚无 Manage 循环时启动一个(幂等)。
func (m *TunnelMgr) Ensure(ctx context.Context, ag store.Agent) {
	m.mu.Lock()
	_, ok := m.manages[ag.CloudID]
	m.mu.Unlock()
	if !ok {
		m.Restart(ctx, ag)
	}
}

// Apply 让新的 endpoint/指纹尽快生效:正在重拨或未运行时立即重启循环;
// 已有健康隧道时不动它(避免出包即断线),循环下一轮会从 DB 取到新值。
func (m *TunnelMgr) Apply(ctx context.Context, ag store.Agent) {
	m.mu.Lock()
	running := m.manages[ag.CloudID] != nil
	online := m.tunnels[ag.CloudID] != nil
	m.mu.Unlock()
	if !running || !online {
		m.Restart(ctx, ag)
	}
}

// latestAgent 从 DB 读取某云当前的 agent 行(端点/指纹可能刚被出包更新)。
func (m *TunnelMgr) latestAgent(ctx context.Context, cloudID string) (store.Agent, bool) {
	agents, err := m.st.ListAgents(ctx)
	if err != nil {
		return store.Agent{}, false
	}
	for _, a := range agents {
		if a.CloudID == cloudID {
			return a, true
		}
	}
	return store.Agent{}, false
}

// Running 报告某云是否已有 Manage 循环(控制台“等待上线”用)。
func (m *TunnelMgr) Running(cloudID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.manages[cloudID] != nil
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
	var pins []transport.Pin
	if ag.PrevCertFP != "" && time.Now().Unix() < ag.PrevCertUntil {
		if p, err := transport.ParsePin(ag.PrevCertFP); err == nil {
			pins = append(pins, p)
		}
	}
	d := &transport.Dialer{
		ALPN:         agentALPN,
		ServerPin:    pin,
		ServerPins:   append(pins, pin),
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
		pendingUDP:  make(map[uint32]chan *proto.UDPOpenResp),
		pendingPong: make(map[uint64]pongWaiter),
		pendingTest: make(map[uint64]chan *proto.TestTargetResp),
		pendingCfg:  make(chan *proto.ConfigAck, 1),
		alarmSeen:   make(map[string]time.Time),
		closeCh:     make(chan struct{}),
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

// isStopped 某云是否已被清理(Stop 置位)。
func (m *TunnelMgr) isStopped(cloudID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopped[cloudID]
}

// Stop 停止某云的隧道与探测循环(S11 清理云时调用):当前隧道立即断开,
// 探测循环退出——否则已清理的云每个退避周期仍被空探、agent 状态反复写 offline。
// 标识永久占用,不会再用同标识重拨,置位无需撤销。
func (m *TunnelMgr) Stop(cloudID string) {
	m.mu.Lock()
	m.stopped[cloudID] = true
	t := m.tunnels[cloudID]
	if h := m.manages[cloudID]; h != nil {
		h.cancel()
		delete(m.manages, cloudID)
	}
	m.mu.Unlock()
	if t != nil {
		t.kill()
	}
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

// closed 报告隧道是否已断开(会话结束原因判定用)。
func (t *agentTunnel) closed() bool {
	select {
	case <-t.closeCh:
		return true
	default:
		return false
	}
}

// unregisterRoute 删除 agent 侧 sid 的回程路由。
func (t *agentTunnel) unregisterRoute(agentSid uint32) {
	t.mgr.mu.Lock()
	delete(t.mgr.routes, agentSid)
	t.mgr.mu.Unlock()
}

// pruneAlarmSeen 清理过期告警条目(长活隧道不攒历史)。
func (t *agentTunnel) pruneAlarmSeen() {
	if len(t.alarmSeen) <= alarmSeenMax {
		return
	}
	for k, at := range t.alarmSeen {
		if time.Since(at) >= alarmDedupWindow {
			delete(t.alarmSeen, k)
		}
	}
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
				if len(ack.CapCIDRs) > 0 {
					// agent 回带本机 cap:控制台据此提示“allowed 超出本地 cap”。
					_ = t.mgr.st.SetAgentCap(context.Background(), t.agent.ID, ack.CapCIDRs)
				}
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
			w, ok := t.pendingPong[env.Seq]
			if ok {
				delete(t.pendingPong, env.Seq)
			}
			t.pendMu.Unlock()
			if ok {
				t.statMu.Lock()
				t.lastRTT = time.Since(w.sentAt).Milliseconds()
				t.statMu.Unlock()
				close(w.ch)
			}
		case proto.TypeTestTargetResp:
			var resp proto.TestTargetResp
			if err := env.Decode(&resp); err == nil {
				t.pendMu.Lock()
				if ch := t.pendingTest[resp.ID]; ch != nil {
					delete(t.pendingTest, resp.ID)
					select {
					case ch <- &resp:
					default:
					}
				}
				t.pendMu.Unlock()
			}
		case proto.TypeAlarm:
			var alarm proto.Alarm
			_ = env.Decode(&alarm)
			detail := fmt.Sprintf("E%d %s", alarm.Code, alarm.Detail)
			// 同一条告警在窗口内只落一次库/发一次通知:agent 拒收配置时会
			// 每轮都发同一条 alarm,不抑制会把 change_logs 刷成流水账。
			if last, ok := t.alarmSeen[detail]; ok && time.Since(last) < alarmDedupWindow {
				t.mgr.log.Debug("agent alarm 重复,已抑制", "cloud", t.agent.CloudID, "detail", detail)
				break
			}
			t.alarmSeen[detail] = time.Now()
			t.pruneAlarmSeen()
			t.mgr.log.Warn("agent alarm", "cloud", t.agent.CloudID, "code", alarm.Code, "detail", alarm.Detail)
			_ = t.mgr.st.Log(context.Background(), "agent:"+t.agent.CloudID, "alarm", t.agent.Name, detail)
			_ = t.mgr.st.AddAlert(context.Background(), t.agent.CloudID, "agent_alarm", detail)
			t.mgr.notify.Send("agent/"+t.agent.CloudID, detail)
		case proto.TypeStats:
			var st proto.Stats
			if err := env.Decode(&st); err == nil {
				t.statMu.Lock()
				t.lastStats = st
				t.statMu.Unlock()
				t.saveStats()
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

// pingLoop 10s 心跳,连续 3 次无回应判死。seq 与 pingOnce 共用
// t.pingSeq,避免与手动 ping 撞 pendingPong 键。
func (t *agentTunnel) pingLoop(ctx context.Context) {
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
		seq := t.pingSeq.Add(1)
		resp := make(chan struct{}, 1)
		env := proto.NewEnvelope(proto.TypePing, proto.Ping{SentAt: time.Now().UnixMilli()})
		env.Seq = seq
		t.pendMu.Lock()
		t.pendingPong[seq] = pongWaiter{ch: resp, sentAt: time.Now()}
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
			_ = t.mgr.st.AddAlert(context.Background(), t.agent.CloudID, "heartbeat", fmt.Sprintf("心跳超时连续 %d 次无响应", fails))
			t.kill()
			return
		}
	}
}

// statsLoop 每 30s 拉一次 agent 状态并落库(控制台 S2/S9 的数据源)。
func (t *agentTunnel) statsLoop(ctx context.Context) {
	t.requestStats()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.closeCh:
			return
		case <-ticker.C:
			t.requestStats()
		}
	}
}

func (t *agentTunnel) requestStats() {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	select {
	case <-t.closeCh:
		return
	default:
	}
	_ = t.ctrl.SetWriteDeadline(time.Now().Add(3 * time.Second))
	err := proto.WriteControlFrame(t.ctrl, proto.NewEnvelope(proto.TypeStatsReq, proto.StatsReq{}))
	_ = t.ctrl.SetWriteDeadline(time.Time{})
	if err != nil {
		t.mgr.log.Warn("request stats", "cloud", t.agent.CloudID, "err", err)
	}
}

// saveStats 把 agent 上报的状态与 ZZ 侧测得的 RTT 落库。
func (t *agentTunnel) saveStats() {
	t.statMu.Lock()
	st := t.lastStats
	rtt := t.lastRTT
	t.statMu.Unlock()
	if rtt > 0 {
		st.RTTms = rtt
	}
	as := store.AgentStats{
		ConfigVersion: st.ConfigVersion, ConfigSha256: st.ConfigSha256,
		UptimeS: st.UptimeS, Streams: st.Streams, Backends: st.Backends,
		RTTms: st.RTTms, FD: st.FD, MemKB: st.MemKB,
		BackendAttempts: st.BackendAttempts, BackendFailures: st.BackendFailures,
		CapCIDRs: st.CapCIDRs,
	}
	b, err := json.Marshal(as)
	if err != nil {
		return
	}
	if err := t.mgr.st.UpdateAgentStats(context.Background(), t.agent.ID, string(b)); err != nil {
		t.mgr.log.Warn("save agent stats", "cloud", t.agent.CloudID, "err", err)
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

// sendTestTarget 让 agent 对某通道目标做一次连接测试并等应答。
func (t *agentTunnel) sendTestTarget(channelID string) (proto.TestTargetResp, error) {
	id := t.nextTest.Add(1)
	ch := make(chan *proto.TestTargetResp, 1)
	t.pendMu.Lock()
	t.pendingTest[id] = ch
	t.pendMu.Unlock()
	t.ctrlMu.Lock()
	_ = t.ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := proto.WriteControlFrame(t.ctrl, proto.NewEnvelope(proto.TypeTestTarget, proto.TestTargetReq{
		ID: id, ChannelID: channelID,
	}))
	_ = t.ctrl.SetWriteDeadline(time.Time{})
	t.ctrlMu.Unlock()
	if err != nil {
		t.pendMu.Lock()
		delete(t.pendingTest, id)
		t.pendMu.Unlock()
		return proto.TestTargetResp{}, &proto.Error{Code: proto.E3001, Msg: err.Error()}
	}
	select {
	case resp := <-ch:
		return *resp, nil
	case <-time.After(testCallWait):
		t.pendMu.Lock()
		delete(t.pendingTest, id)
		t.pendMu.Unlock()
		return proto.TestTargetResp{}, &proto.Error{Code: proto.E3001, Msg: "agent 连接测试应答超时"}
	case <-t.closeCh:
		return proto.TestTargetResp{}, &proto.Error{Code: proto.E3001, Msg: "隧道已断开"}
	}
}

// pingOnce 手动 ping 一次并返回 RTT(控制台云级连接测试)。
func (t *agentTunnel) pingOnce() (int64, error) {
	seq := t.pingSeq.Add(1)
	resp := make(chan struct{}, 1)
	sentAt := time.Now()
	env := proto.NewEnvelope(proto.TypePing, proto.Ping{SentAt: sentAt.UnixMilli()})
	env.Seq = seq
	t.pendMu.Lock()
	t.pendingPong[seq] = pongWaiter{ch: resp, sentAt: sentAt}
	t.pendMu.Unlock()
	t.ctrlMu.Lock()
	_ = t.ctrl.SetWriteDeadline(time.Now().Add(3 * time.Second))
	err := proto.WriteControlFrame(t.ctrl, env)
	_ = t.ctrl.SetWriteDeadline(time.Time{})
	t.ctrlMu.Unlock()
	if err != nil {
		t.pendMu.Lock()
		delete(t.pendingPong, seq)
		t.pendMu.Unlock()
		return 0, &proto.Error{Code: proto.E3001, Msg: err.Error()}
	}
	defer func() {
		t.pendMu.Lock()
		delete(t.pendingPong, seq)
		t.pendMu.Unlock()
	}()
	select {
	case <-resp:
		return time.Since(sentAt).Milliseconds(), nil
	case <-time.After(pingTimeout):
		return 0, &proto.Error{Code: proto.E3001, Msg: "心跳无响应"}
	case <-t.closeCh:
		return 0, &proto.Error{Code: proto.E3001, Msg: "隧道已断开"}
	}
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

// watchConfig 对齐“DB 最新配置版本”和“agent 已应用版本”,不一致就重推。
// 控制台变更走 Rebuild→PushLatest 立即下发;CLI 直接写库、没有进程内通知,
// 由这里补偿,避免 CLI 改完通道后 agent 一直用旧配置直到重连。
// 被拒后按 3s→…→30s 退避重推(agent 拒收是确定性失败,死循环没有意义);
// 新版本出现时立即回到首档,上机改完 cap 后最多 30s 自愈。
func (m *TunnelMgr) watchConfig(ctx context.Context, t *agentTunnel) {
	cloudID := t.agent.CloudID
	delay := configPollEvery
	var failedVersion uint64 // 上一轮被拒的版本:版本一变说明人改过配置,立即重试
	var fails int
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-t.closeCh:
			timer.Stop()
			return
		case <-timer.C:
		}
		if m.Get(cloudID) != t {
			return
		}
		_, _, version, _, err := m.st.LatestConfig(ctx, cloudID)
		if err != nil || version == 0 {
			continue
		}
		if ag, ok := m.latestAgent(ctx, cloudID); !ok || ag.AppliedVersion >= version {
			fails, failedVersion, delay = 0, 0, configPollEvery
			continue
		}
		if version != failedVersion {
			// 新版本:上一轮被拒的结论作废。
			fails, delay = 0, configPollEvery
		}
		if pushErr := m.PushLatest(ctx, cloudID); pushErr != nil {
			fails++
			failedVersion = version
			if fails == 1 {
				m.log.Warn("config poll push", "cloud", cloudID, "version", version, "err", pushErr)
				m.log.Warn("config 被 agent 拒绝,按退避重推(改完 agent 本地 cap 后最多 30s 自愈)",
					"cloud", cloudID, "version", version, "next", nextConfigRetry(delay))
			} else {
				m.log.Debug("config poll push retry", "cloud", cloudID, "version", version,
					"fails", fails, "err", pushErr)
			}
			delay = nextConfigRetry(delay)
			continue
		}
		if fails > 0 {
			m.log.Info("config pushed after retries", "cloud", cloudID, "version", version, "fails", fails)
		}
		fails, failedVersion, delay = 0, 0, configPollEvery
	}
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
	t.pushMu.Lock()
	defer t.pushMu.Unlock()
	if m.Get(cloudID) != t {
		return nil // 等待期间隧道已重建,新隧道会自行推
	}
	// agent 已持有该版本(或更高)时不再重推:agent 侧要求版本严格递增,
	// 同版本重推会被当成回滚拒绝并上报 alarm——agent 重启后重连就会踩到。
	if ag, ok := m.latestAgent(ctx, cloudID); ok && ag.AppliedVersion >= version {
		m.log.Debug("config push skipped (already applied)", "cloud", cloudID, "version", version)
		return nil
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

// TestChannel 通道级连接测试:ZZ 经隧道让 agent 对通道目标做一次
// 与业务链路一致的校验/拨号(TCP 真实拨号测 RTT;UDP 只校验白名单)。
// 给控制台 /channels/test 用。
func (m *TunnelMgr) TestChannel(ctx context.Context, channelID string) (proto.TestTargetResp, error) {
	ch, err := m.st.GetChannel(ctx, channelID)
	if err != nil {
		return proto.TestTargetResp{}, err
	}
	if ch == nil {
		return proto.TestTargetResp{}, &proto.Error{Code: proto.E2002, Msg: "通道不存在"}
	}
	t := m.Get(ch.CloudID)
	if t == nil {
		return proto.TestTargetResp{ChannelID: channelID, OK: false, Code: proto.E3001,
			Msg: "云 " + ch.CloudID + " 隧道离线或尚未上线"}, nil
	}
	resp, err := t.sendTestTarget(channelID)
	if err != nil {
		return proto.TestTargetResp{}, err
	}
	resp.ChannelID = channelID
	return resp, nil
}

// TestCloud 云级连接测试:对某云隧道 ping 一次,返回 RTT 毫秒。
// 给控制台 /clouds/test 用。
func (m *TunnelMgr) TestCloud(ctx context.Context, cloudID string) (int64, error) {
	t := m.Get(cloudID)
	if t == nil {
		return 0, &proto.Error{Code: proto.E3001, Msg: "隧道离线或尚未上线"}
	}
	return t.pingOnce()
}
