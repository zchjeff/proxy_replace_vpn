package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"zz/internal/config"
	"zz/internal/policy"
	"zz/internal/proto"
	"zz/internal/transport"
)

// ALPN 是 ZZ↔agent 隧道的应用层协议标识。
const ALPN = "zz-agent/1"

// Agent 是 zz-agent 实例:单活隧道接入 ZZ,验签加载签名配置,按通道
// 转发 TCP/UDP 业务流。
type Agent struct {
	cfg     *Policy
	capSet  *policy.Set
	signPub ed25519.PublicKey
	zzPin   transport.Pin
	cert    tls.Certificate
	store   *config.Store
	logger  *slog.Logger
	startAt time.Time

	mu         sync.RWMutex // 配置状态快照
	cur        *config.Package
	allowed    *policy.Set
	curVersion uint64
	curSum     string
	lastRTTms  int64

	sessMu  sync.Mutex
	slots   map[string]int
	streams map[*streamSess]struct{} // 存活 TCP 通道会话(通道停用断存量用)

	backendAttempts atomic.Int64
	backendFailures atomic.Int64

	tunMu   sync.Mutex
	tunnels map[string]*tunnel
}

// New 从 policy.yaml 构造 Agent(不启动)。
func New(cfg *Policy, logger *slog.Logger) (*Agent, error) {
	signPub, err := cfg.SignPub()
	if err != nil {
		return nil, err
	}
	zzPin, err := cfg.ZZPin()
	if err != nil {
		return nil, err
	}
	capSet, err := cfg.LoadCapSet()
	if err != nil {
		return nil, err
	}
	cert, err := transport.LoadCert(cfg.Tunnel.Cert, cfg.Tunnel.Key)
	if err != nil {
		return nil, fmt.Errorf("agent: load tunnel cert: %w", err)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Agent{
		cfg:     cfg,
		capSet:  capSet,
		signPub: signPub,
		zzPin:   zzPin,
		cert:    cert,
		store:   config.NewStore(cfg.State.Dir),
		logger:  logger,
		startAt: time.Now(),
		slots:   make(map[string]int),
		streams: make(map[*streamSess]struct{}),
		tunnels: make(map[string]*tunnel),
	}, nil
}

// Run 启动 agent:先加载本地已生效配置(自举),再监听双栈端口接受
// ZZ 隧道。阻塞直到 ctx 取消。
func (a *Agent) Run(ctx context.Context) error {
	if err := a.bootstrap(); err != nil {
		return err
	}
	ln, err := transport.Listen(a.cfg.Tunnel.Listen, transport.ServerConfig{
		ALPN:      ALPN,
		Cert:      a.cert,
		ClientPin: a.zzPin,
	})
	if err != nil {
		return fmt.Errorf("agent: listen %s: %w", a.cfg.Tunnel.Listen, err)
	}
	defer ln.Close()
	a.logger.Info("agent listening", "addr", a.cfg.Tunnel.Listen, "transport", "quic+tcp")

	// UDP 会话空闲回收
	go a.udpReaper(ctx)

	for {
		conn, err := ln.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			a.logger.Error("accept tunnel", "err", err)
			continue
		}
		go a.serveTunnel(ctx, conn)
	}
}

// bootstrap 加载磁盘上已生效的配置(验签后才生效)。
func (a *Agent) bootstrap() error {
	blob, sig, version, err := a.store.LoadLatest()
	if err == config.ErrNoConfig {
		a.logger.Warn("no config on disk yet; business flows refused until first verified push (E2010)")
		return nil
	}
	if err != nil {
		return err
	}
	if version == 0 {
		version = 1
	}
	pkg, err := config.VerifyBlob(blob, sig, a.signPub, version-1, a.capSet)
	if err != nil {
		return fmt.Errorf("agent: stored config failed verification: %w", err)
	}
	a.applyConfig(pkg, blob)
	a.logger.Info("bootstrapped from stored config", "version", pkg.Version, "sha256", a.curSum)
	return nil
}

// tunnel 是一条到 ZZ 的逻辑连接(QUIC 单连接或 TCP 会话聚合)。
type tunnel struct {
	key    string // transport|pin
	conn   transport.Conn
	ctrlMu sync.Mutex
	ctrl   transport.Stream // 当前控制流
	udpMu  sync.Mutex
	udp    map[uint32]*udpSess
}

func (t *tunnel) sendAlarm(logger *slog.Logger, code uint16, detail string) {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	if t.ctrl == nil {
		return
	}
	_ = t.ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := proto.WriteControlFrame(t.ctrl, proto.NewEnvelope(proto.TypeAlarm, proto.Alarm{Code: code, Detail: detail})); err != nil {
		logger.Warn("send alarm", "err", err)
	}
	_ = t.ctrl.SetWriteDeadline(time.Time{})
}

func (a *Agent) serveTunnel(ctx context.Context, conn transport.Conn) {
	pin := conn.PeerPin()
	key := conn.Transport() + "|" + string(pin)
	tun := &tunnel{key: key, conn: conn, udp: make(map[uint32]*udpSess)}

	// 单活:同指纹的旧隧道(任意载体)整体关闭
	a.tunMu.Lock()
	for k, old := range a.tunnels {
		if old.conn.PeerPin() == pin {
			delete(a.tunnels, k)
			go old.conn.Close()
			a.logger.Info("evicted old tunnel (single-active)", "old", k, "new", key)
		}
	}
	a.tunnels[key] = tun
	a.tunMu.Unlock()

	defer func() {
		a.tunMu.Lock()
		if a.tunnels[key] == tun {
			delete(a.tunnels, key)
		}
		a.tunMu.Unlock()
		tun.closeAllUDP()
		conn.Close()
	}()

	a.logger.Info("tunnel up", "key", key, "remote", conn.RemoteAddr().String())

	go a.pumpDatagrams(ctx, tun)

	for {
		role, s, err := conn.AcceptStream(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			a.logger.Info("tunnel down", "key", key, "err", err)
			return
		}
		switch role {
		case proto.RoleControl:
			go a.serveControl(ctx, tun, s)
		case proto.RoleData:
			go a.serveData(ctx, tun, s)
		default:
			s.Close()
		}
	}
}

func (a *Agent) serveControl(ctx context.Context, tun *tunnel, s transport.Stream) {
	tun.ctrlMu.Lock()
	old := tun.ctrl
	tun.ctrl = s
	tun.ctrlMu.Unlock()
	if old != nil {
		old.Close()
	}
	defer func() {
		tun.ctrlMu.Lock()
		if tun.ctrl == s {
			tun.ctrl = nil
		}
		tun.ctrlMu.Unlock()
	}()
	for {
		env, err := proto.ReadControlFrame(s)
		if err != nil {
			if ctx.Err() == nil {
				a.logger.Info("control stream closed", "key", tun.key, "err", err)
			}
			return
		}
		if done := a.handleControl(ctx, tun, s, env); done {
			return
		}
	}
}

// handleControl 处理一条控制消息。返回 true 表示关闭控制流。
func (a *Agent) handleControl(ctx context.Context, tun *tunnel, s transport.Stream, env *proto.Envelope) bool {
	switch env.Type {
	case proto.TypeConfigPush:
		var push proto.ConfigPush
		if err := env.Decode(&push); err != nil {
			a.reply(s, env, proto.TypeConfigAck, proto.ConfigAck{OK: false, Msg: err.Error()})
			return false
		}
		a.handleConfigPush(tun, s, env, &push)
	case proto.TypePing:
		var ping proto.Ping
		_ = env.Decode(&ping)
		a.mu.Lock()
		if ping.SentAt > 0 {
			a.lastRTTms = time.Since(time.UnixMilli(ping.SentAt)).Milliseconds()
		}
		a.mu.Unlock()
		a.reply(s, env, proto.TypePong, proto.Pong{SentAt: ping.SentAt})
	case proto.TypeStatsReq:
		a.reply(s, env, proto.TypeStats, a.stats())
	case proto.TypeUDPOpen:
		var req proto.UDPOpen
		if err := env.Decode(&req); err != nil {
			a.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: false, Msg: err.Error()})
			return false
		}
		a.handleUDPOpen(tun, s, env, &req)
	case proto.TypeUDPClose:
		var req proto.UDPClose
		_ = env.Decode(&req)
		a.closeUDPSession(tun, req.SID, nil)
	case proto.TypeTestTarget:
		var req proto.TestTargetReq
		if err := env.Decode(&req); err != nil {
			a.reply(s, env, proto.TypeTestTargetResp, proto.TestTargetResp{ID: req.ID, ChannelID: req.ChannelID, Msg: err.Error()})
			return false
		}
		a.handleTestTarget(tun, s, env, &req)
	default:
		a.logger.Warn("unknown control message", "type", env.Type, "key", tun.key)
	}
	return false
}

func (a *Agent) reply(s transport.Stream, env *proto.Envelope, typ string, payload any) {
	_ = s.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := proto.WriteControlFrame(s, env.Reply(typ, payload)); err != nil {
		a.logger.Warn("reply", "type", typ, "err", err)
	}
	_ = s.SetWriteDeadline(time.Time{})
}

// handleConfigPush 验签链:验签 → 版本严格递增 → 严格解码(未知字段
// 即攻击,含 cap_cidrs 注入)→ allowed⊆cap → 逐通道 target⊆allowed →
// 落盘(原子)→ 热加载(换 map)→ ACK。任一步失败整包拒绝,现状不动。
func (a *Agent) handleConfigPush(tun *tunnel, s transport.Stream, env *proto.Envelope, push *proto.ConfigPush) {
	ack := func(p proto.ConfigAck) {
		p.Version = push.Version
		// 回带本机 cap:ZZ 侧据此判断“allowed 超出 agent 本地 cap”并给出
		// 上机修复指引;cap 是只读快照,读 map 无需加锁。
		p.CapCIDRs = a.capSet.CIDRs()
		a.reply(s, env, proto.TypeConfigAck, p)
	}

	a.mu.RLock()
	prev := a.curVersion
	a.mu.RUnlock()

	pkg, err := config.VerifyBlob(push.Blob, push.Sig, a.signPub, prev, a.capSet)
	if err != nil {
		a.logger.Error("config push rejected", "version", push.Version, "err", err)
		ack(proto.ConfigAck{OK: false, Msg: err.Error()})
		tun.sendAlarm(a.logger, 0, "config verify failed: "+err.Error())
		return
	}
	// 同版本重推是幂等的(agent 重启/服务端重连都会发生):校验内容一致后
	// 直接 ACK,不再落盘/热加载,也不上报 alarm。同版本不同内容视为冲突拒绝。
	if prev != 0 && pkg.Version == prev {
		sum := config.SumHex(push.Blob)
		if sum != a.currentSum() {
			msg := fmt.Sprintf("config version %d reused with different content", pkg.Version)
			a.logger.Error("config push rejected", "version", push.Version, "err", msg)
			ack(proto.ConfigAck{OK: false, Msg: msg})
			tun.sendAlarm(a.logger, 0, msg)
			return
		}
		a.logger.Info("config already applied", "version", pkg.Version)
		ack(proto.ConfigAck{OK: true, Version: pkg.Version, ConfigSha256: sum})
		return
	}
	if err := a.store.Store(pkg.Version, push.Blob, push.Sig); err != nil {
		a.logger.Error("config store failed", "version", pkg.Version, "err", err)
		ack(proto.ConfigAck{OK: false, Msg: "store: " + err.Error()})
		return
	}
	removed := a.applyConfig(pkg, push.Blob)
	a.closeChannelSessions(removed)
	a.logger.Info("config applied", "version", pkg.Version, "channels", len(pkg.Channels), "removed", removed)
	ack(proto.ConfigAck{OK: true, Version: pkg.Version, ConfigSha256: a.currentSum()})
}

// applyConfig 原子换配置快照,返回被移除的通道名(需断存量)。
func (a *Agent) applyConfig(pkg *config.Package, blob []byte) (removed []string) {
	allowed, err := policy.New(pkg.AllowedCIDRs, pkg.AllowedPorts)
	if err != nil {
		// VerifyBlob 已保证可解析;这里只是防御
		return nil
	}
	a.mu.Lock()
	var old map[string]bool
	if a.cur != nil {
		old = make(map[string]bool, len(a.cur.Channels))
		for _, ch := range a.cur.Channels {
			old[ch.ChannelID] = true
		}
	}
	a.cur = pkg
	a.allowed = allowed
	a.curVersion = pkg.Version
	a.curSum = config.SumHex(blob)
	newSet := make(map[string]bool, len(pkg.Channels))
	for _, ch := range pkg.Channels {
		newSet[ch.ChannelID] = true
		delete(old, ch.ChannelID)
	}
	a.mu.Unlock()
	for id := range old {
		removed = append(removed, id)
	}
	return removed
}

// closeChannelSessions 关闭被移除通道的存量会话(停用默认断存量)。
func (a *Agent) closeChannelSessions(removed []string) {
	if len(removed) == 0 {
		return
	}
	rm := make(map[string]bool, len(removed))
	for _, id := range removed {
		rm[id] = true
	}
	a.sessMu.Lock()
	for ss := range a.streams {
		if rm[ss.channelID] {
			go ss.close("channel removed")
		}
	}
	a.sessMu.Unlock()
	a.tunMu.Lock()
	for _, tun := range a.tunnels {
		tun.udpMu.Lock()
		for sid, u := range tun.udp {
			if rm[u.channel] {
				go u.close()
				delete(tun.udp, sid)
			}
		}
		tun.udpMu.Unlock()
	}
	a.tunMu.Unlock()
}

// 配置快照读取(供数据流/UDP 使用)。
func (a *Agent) snapshot() (pkg *config.Package, allowed *policy.Set, version uint64) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cur, a.allowed, a.curVersion
}

func (a *Agent) currentSum() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.curSum
}

// stats 汇总 PROJECT.md「进程与运维」要求的状态。
func (a *Agent) stats() proto.Stats {
	pkg, allowed, version := a.snapshot()
	_ = allowed
	st := proto.Stats{
		ConfigVersion: version,
		UptimeS:       int64(time.Since(a.startAt).Seconds()),
		CapCIDRs:      a.capSet.CIDRs(),
	}
	if pkg != nil {
		st.ConfigSha256 = a.currentSum()
	}
	a.mu.RLock()
	st.RTTms = a.lastRTTms
	a.mu.RUnlock()

	a.sessMu.Lock()
	streams := len(a.streams)
	a.sessMu.Unlock()
	udp := 0
	a.tunMu.Lock()
	for _, tun := range a.tunnels {
		tun.udpMu.Lock()
		udp += len(tun.udp)
		tun.udpMu.Unlock()
	}
	a.tunMu.Unlock()
	st.Streams = streams
	st.Backends = streams + udp
	st.BackendAttempts = a.backendAttempts.Load()
	st.BackendFailures = a.backendFailures.Load()

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	st.MemKB = int64(ms.Sys / 1024)
	st.FD = countFD()
	return st
}

func countFD() int {
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0
	}
	return len(ents)
}
