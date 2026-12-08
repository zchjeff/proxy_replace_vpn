//go:build !agent && !client

// Package server:ZZ 服务端。两条腿:
//
//	接入网关(:7000,双栈):zz 客户端接入,密码/token 认证、设备证书
//	注册、通道授权校验、业务流中继。
//	隧道管理器:每云一条出站隧道(QUIC 优先,TCP 回退),连上即推
//	签名配置,10s×3 心跳探测,状态机 pending→online→degraded→offline,
//	退避重连 5s→30s→2m→5m。
package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strconv"
	"sync"
	"time"

	"zz/internal/authn"
	"zz/internal/buildinfo"
	"zz/internal/config"
	"zz/internal/console"
	"zz/internal/notify"
	"zz/internal/proto"
	"zz/internal/signer"
	"zz/internal/store"
	"zz/internal/transport"
)

// GatewayALPN 是客户端腿的应用层协议标识。
const GatewayALPN = "zz-client/1"

// Config 是服务端启动配置。
type Config struct {
	Listen     string // :7000(UDP+TCP 同端口)
	TunnelCert tls.Certificate
	DeviceCA   *x509.Certificate
	Store      *store.Store
	Signer     *signer.Signer
	Logger     *slog.Logger
	StateDir   string // last-good 缓存等运行时状态
	Notify     *notify.Notifier

	// Console 是控制台配置;Listen 为空则不启控制台。
	Console ConsoleConfig

	// AgentImage 是 agent 镜像仓库地址(如 registry.example/zz/zz-agent),
	// 写进物料 compose.yaml 的完整镜像引用;空 = registry.example 占位。
	AgentImage string

	// AgentBuild 为真时出「源码自建」物料:包内带 Dockerfile 与 agent
	// 源码子集,目标机 docker compose up -d --build 现场构建;此时
	// AgentImage 不再使用。AgentSource 是源码归档路径(空 = 内置位置)。
	AgentBuild  bool
	AgentSource string

	// ClientCertQuota 是每账号设备证书上限(server.yaml client_cert_quota;
	// ≤0 归一为默认 3,覆盖 win/mac GUI + Linux headless CLI 各一台)。
	ClientCertQuota int
}

// ConsoleConfig 是控制台 SSR 配置。
type ConsoleConfig struct {
	Listen            string // 如 127.0.0.1:7001(仅办公室内网)
	PackageDir        string // 安装物料生成目录
	ClientAddr        string // 员工端 ZZ 接入地址(接入配置展示用;空 = 由请求主机 + 网关端口推导)
	ClientDownloadURL string // 员工端安装包下载地址(如 GitHub Release 页;空 = 用控制台 /download)
	ClientReleaseDir  string // 员工端安装包发布目录(空 = 不托管)
}

// Server 是 ZZ 服务端实例。
type Server struct {
	cfg     Config
	st      *store.Store
	log     *slog.Logger
	lim     *authn.Limiter
	tunnels *TunnelMgr

	sessMu   sync.Mutex
	sessions map[uint64]*clientSession
	nextSess uint64

	liveMu   sync.Mutex
	live     map[uint64]*liveSession
	nextLive uint64

	startAt   time.Time
	cpuMu     sync.Mutex
	cpuLast   float64
	cpuLastAt time.Time
}

// New 构造服务端(不启动)。
func New(cfg Config) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Notify == nil {
		cfg.Notify = notify.New("")
	}
	if cfg.ClientCertQuota <= 0 {
		cfg.ClientCertQuota = 3 // 默认:win/mac GUI + Linux headless CLI
	}
	srv := &Server{
		cfg:      cfg,
		st:       cfg.Store,
		log:      cfg.Logger,
		lim:      authn.NewLimiter(),
		sessions: make(map[uint64]*clientSession),
		live:     make(map[uint64]*liveSession),
		startAt:  time.Now(),
		tunnels:  NewTunnelMgr(cfg.Store, cfg.Signer, cfg.TunnelCert, cfg.StateDir, cfg.Notify, cfg.Logger),
	}
	return srv, nil
}

// Run 启动:先起隧道管理器(每云一条),再监听接入网关。
func (srv *Server) Run(ctx context.Context) error {
	agents, err := srv.st.ListAgents(ctx)
	if err != nil {
		return err
	}
	// 安装包归档与 90 天日志在启动时先清一次,之后由 maintenance 周期清理。
	srv.purgeOnce(ctx)
	for _, ag := range agents {
		srv.tunnels.Ensure(ctx, ag)
	}
	go srv.tunnels.WatchAgents(ctx)
	go srv.maintenance(ctx)

	caPool := x509.NewCertPool()
	if srv.cfg.DeviceCA != nil {
		caPool.AddCert(srv.cfg.DeviceCA)
	}
	ln, err := transport.Listen(srv.cfg.Listen, transport.ServerConfig{
		ALPN:              GatewayALPN,
		Cert:              srv.cfg.TunnelCert,
		ClientVerify:      authn.VerifyDeviceCert(caPool),
		AllowNoClientCert: true, // 先密码认证;有设备证书则免密
	})
	if err != nil {
		return fmt.Errorf("server: listen %s: %w", srv.cfg.Listen, err)
	}
	defer ln.Close()
	srv.log.Info("gateway listening", "addr", srv.cfg.Listen, "agents", len(agents))

	// 控制台(SSR;Listen 为空则不启)
	if srv.cfg.Console.Listen != "" {
		c, err := console.New(srv.st, srv.cfg.Signer, console.Hooks{
			Rebuild:      srv.RebuildConfig,
			BuildPackage: srv.BuildAgentPackage,
			AgentStatuses: func() map[string]string {
				m := map[string]string{}
				srv.tunnels.mu.Lock()
				for id, t := range srv.tunnels.tunnels {
					m[id] = t.conn.Transport()
				}
				srv.tunnels.mu.Unlock()
				return m
			},
			AgentStop:             srv.tunnels.Stop, // S11 清理云时停该云隧道与探测循环
			LiveSessions:          srv.LiveSessions,
			OnlineUsers:           srv.OnlineUsers,
			KickSession:           srv.KickSession,
			KickChannel:           srv.KickChannel,
			KickUserChannel:       srv.KickUserChannel,
			KickUser:              srv.KickUser,
			NotifyChannelRemoved:  srv.NotifyChannelRemoved,
			NotifyChannelsChanged: srv.NotifyChannelsChanged,
			SystemMetrics:         srv.SystemMetrics,
			TestChannel: func(ctx context.Context, channelID string) (console.TestResult, error) {
				resp, err := srv.tunnels.TestChannel(ctx, channelID)
				if err != nil {
					var pe *proto.Error
					if errors.As(err, &pe) {
						return console.TestResult{OK: false, Code: pe.Code, Msg: fmt.Sprintf("E%d %s:%s", pe.Code, proto.ErrText(pe.Code), pe.Msg)}, nil
					}
					return console.TestResult{OK: false, Code: proto.E3001, Msg: err.Error()}, nil
				}
				if !resp.OK {
					return console.TestResult{OK: false, Code: resp.Code, Msg: fmt.Sprintf("E%d %s", resp.Code, resp.Msg)}, nil
				}
				return console.TestResult{OK: true, Msg: resp.Msg, RTTms: resp.RTTms}, nil
			},
			TestCloud: func(ctx context.Context, cloudID string) (console.TestResult, error) {
				rtt, err := srv.tunnels.TestCloud(ctx, cloudID)
				if err != nil {
					var pe *proto.Error
					if errors.As(err, &pe) {
						return console.TestResult{OK: false, Code: pe.Code, Msg: fmt.Sprintf("E%d %s:%s", pe.Code, proto.ErrText(pe.Code), pe.Msg)}, nil
					}
					return console.TestResult{OK: false, Code: proto.E3001, Msg: err.Error()}, nil
				}
				return console.TestResult{OK: true, RTTms: rtt}, nil
			},
		}, srv.cfg.Notify, srv.cfg.Console.PackageDir, srv.cfg.AgentImage, srv.cfg.AgentBuild, console.ClientConfig{
			Addr:          srv.cfg.Console.ClientAddr,
			GatewayListen: srv.cfg.Listen,
			DownloadURL:   srv.cfg.Console.ClientDownloadURL,
			ReleaseDir:    srv.cfg.Console.ClientReleaseDir,
			CertQuota:     srv.cfg.ClientCertQuota,
		}, srv.log)
		if err != nil {
			return err
		}
		httpSrv := &http.Server{Addr: srv.cfg.Console.Listen, Handler: c.Handler()}
		go func() {
			srv.log.Info("console listening", "addr", srv.cfg.Console.Listen)
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				srv.log.Error("console", "err", err)
			}
		}()
		defer httpSrv.Close()
	}

	for {
		conn, err := ln.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			srv.log.Error("gateway accept", "err", err)
			continue
		}
		go srv.serveClient(ctx, conn)
	}
}

// maintenance 周期清理一次性安装包归档与超过 90 天的日志。
// 只在启动时清理的话,长期运行的进程会让含私钥的归档和旧日志无限累积。
func (srv *Server) maintenance(ctx context.Context) {
	t := time.NewTicker(6 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			srv.purgeOnce(ctx)
		}
	}
}

func (srv *Server) purgeOnce(ctx context.Context) {
	if paths, err := srv.st.PurgeExpiredPackages(ctx, time.Now().Unix()); err != nil {
		srv.log.Warn("purge packages", "err", err)
	} else {
		for _, p := range paths {
			_ = os.Remove(p)
		}
	}
	if err := srv.st.PurgeLogsBefore(ctx, time.Now().Add(-90*24*time.Hour).Unix()); err != nil {
		srv.log.Warn("purge logs", "err", err)
	}
}

// BuildAgentPackage 生成某云 agent 安装物料(镜像分发,控制台/CLI 共用)。
// cap 网段取自云登记表;endpoint 是 ZZ 拨号用的公网 IP:port(留空则沿用
// 已登记值);tag 是镜像 tag(空 = 当前 agent 版本)。每次出物料都会换新
// agent 证书,因此必须同步更新 agents.cert_fp 并重开隧道,否则新机一装
// 就因指纹不匹配被拒绝。物料不含 allowed:白名单由 ZZ 在 agent 上线后
// 推送签名配置下发,出物料不改 policy(白名单唯一编辑处 = 白名单 tab
// 与向导步3)。物料 policy.yaml 的 tunnel.listen 端口与 endpoint 端口一致。
func (srv *Server) BuildAgentPackage(cloudID, tag, endpoint string) (token, archivePath, manifestSHA string, err error) {
	ctx := context.Background()
	name := "zz-" + cloudID + "-01" // agent_id 由系统派生,一云一个
	clouds, err := srv.st.ListClouds(ctx)
	if err != nil {
		return "", "", "", err
	}
	var cloud *store.Cloud
	for i := range clouds {
		if clouds[i].ID == cloudID {
			cloud = &clouds[i]
			break
		}
	}
	if cloud == nil {
		return "", "", "", fmt.Errorf("云 %s 未登记", cloudID)
	}
	if endpoint == "" {
		agents, _ := srv.st.ListAgents(ctx)
		for _, a := range agents {
			if a.CloudID == cloudID && a.Endpoint != "" && a.Endpoint != "0.0.0.0:0" {
				endpoint = a.Endpoint
				break
			}
		}
	}
	if endpoint == "" {
		return "", "", "", fmt.Errorf("缺少 endpoint:请填写该云 agent 的公网 IP:端口(如 1.2.3.4:443)")
	}
	host, portStr, e := net.SplitHostPort(endpoint)
	if e != nil || host == "" {
		return "", "", "", fmt.Errorf("endpoint 格式应为 公网IP:端口: %q", endpoint)
	}
	listenPort, e := strconv.ParseUint(portStr, 10, 16)
	if e != nil || listenPort == 0 {
		return "", "", "", fmt.Errorf("endpoint 端口应为 1-65535: %q", endpoint)
	}

	// 重新出包前作废旧链接:一次性归档里的私钥不应长期留在磁盘。
	if old, derr := srv.st.DeletePackagesForCloud(ctx, cloudID); derr == nil {
		for _, p := range old {
			_ = os.Remove(p)
		}
	}

	outDir := filepath.Join(srv.cfg.Console.PackageDir, time.Now().Format("20060102-150405")+"-"+cloudID)
	var sourceTar []byte
	if srv.cfg.AgentBuild {
		var srcPath string
		sourceTar, srcPath, err = signer.LoadAgentSource(srv.cfg.AgentSource)
		if err != nil {
			if errors.Is(err, signer.ErrNoAgentSource) {
				return "", "", "", fmt.Errorf("源码自建物料缺少 agent 源码归档: 请把 zz-agent-src.tgz 放到 /usr/share/zz/(make agent-src 生成),或配置 console.agent_source")
			}
			return "", "", "", fmt.Errorf("加载 agent 源码归档(console.agent_source): %w", err)
		}
		srv.log.Info("agent package source", "path", srcPath, "bytes", len(sourceTar))
	}
	pkg, err := srv.cfg.Signer.BuildAgentPackage(outDir, signer.AgentPackageOptions{
		CloudID:    cloudID,
		CapCIDRs:   cloud.CapCIDRs,
		Image:      srv.cfg.AgentImage,
		Tag:        tag,
		SourceTar:  sourceTar,
		ListenPort: uint16(listenPort),
	})
	if err != nil {
		return "", "", "", err
	}
	token, tokenHash, err := authn.NewToken()
	if err != nil {
		return "", "", "", err
	}
	agentID, err := srv.st.UpsertAgent(ctx, cloudID, name, endpoint, string(pkg.AgentCertFP))
	if err != nil {
		return "", "", "", err
	}
	_ = srv.st.SetCloudMeta(ctx, cloudID, cloud.Account, endpoint)
	_ = srv.st.SetAgentCertMeta(ctx, cloudID, pkg.CertNotAfter.Unix())
	if err := srv.st.SavePackage(ctx, agentID, tokenHash, pkg.ArchivePath, pkg.ManifestSHA, time.Now().Add(24*time.Hour).Unix()); err != nil {
		return "", "", "", err
	}
	// 运行期新增/重装的 agent:立即用新 endpoint/指纹拨号(不必重启进程)。
	// 已有健康隧道时不打断,旧进程被替换后循环会自动用新指纹重连。
	if agents, aerr := srv.st.ListAgents(ctx); aerr == nil {
		for _, a := range agents {
			if a.CloudID == cloudID {
				srv.tunnels.Apply(ctx, a)
				break
			}
		}
	} else {
		srv.tunnels.Apply(ctx, store.Agent{ID: agentID, CloudID: cloudID, Name: name, Endpoint: endpoint, CertFP: string(pkg.AgentCertFP)})
	}
	// 审计只由调用方记,这里不重复写。
	modeText := "镜像 " + pkg.ImageRef
	if pkg.Mode == "source" {
		modeText = "源码自建(" + pkg.ImageRef + ")"
	}
	srv.cfg.Notify.Info("package", "为云 "+cloudID+" 生成了 agent 安装物料("+modeText+")")
	return token, pkg.ArchivePath, pkg.ManifestSHA, nil
}

// serveClient 处理一条客户端连接:数据流 + 控制流 + 数据报。
func (srv *Server) serveClient(ctx context.Context, conn transport.Conn) {
	srv.sessMu.Lock()
	srv.nextSess++
	sess := &clientSession{
		srv:  srv,
		id:   srv.nextSess,
		conn: conn,
		udp:  make(map[uint32]*udpRoute),
	}
	srv.sessions[sess.id] = sess
	srv.sessMu.Unlock()

	defer func() {
		srv.sessMu.Lock()
		delete(srv.sessions, sess.id)
		srv.sessMu.Unlock()
		sess.dropUDP()
		conn.Close()
	}()

	go sess.pumpDatagrams(ctx)

	for {
		role, s, err := conn.AcceptStream(ctx)
		if err != nil {
			if ctx.Err() == nil {
				srv.log.Info("client disconnected", "session", sess.id, "err", err)
			}
			return
		}
		switch role {
		case proto.RoleControl:
			go sess.serveControl(ctx, s)
		case proto.RoleData:
			go sess.serveData(ctx, s)
		default:
			s.Close()
		}
	}
}

// BuildConfig 构建并保存某云的签名配置(不推送;CLI/控制台共用)。
func BuildConfig(ctx context.Context, st *store.Store, sg *signer.Signer, cloudID string) (uint64, error) {
	channels, err := st.ListChannelsForCloud(ctx, cloudID)
	if err != nil {
		return 0, err
	}
	pol, err := st.GetCloudPolicy(ctx, cloudID)
	if err != nil {
		return 0, err
	}
	version, err := st.NextVersion(ctx, cloudID)
	if err != nil {
		return 0, err
	}
	pkg := &config.Package{
		Cloud:        cloudID,
		Version:      version,
		IssuedAt:     timeNow(),
		AllowedCIDRs: pol.AllowedCIDRs,
		AllowedPorts: pol.AllowedPorts,
	}
	for _, ch := range channels {
		pkg.Channels = append(pkg.Channels, config.Channel{
			ChannelID:     ch.ChannelID,
			Proto:         ch.Proto,
			Target:        ch.Target,
			MaxSessions:   ch.MaxSessions,
			IdleTimeoutS:  ch.IdleTimeoutS,
			TimeFrom:      ch.TimeFrom,
			TimeTo:        ch.TimeTo,
			BandwidthKBps: ch.BandwidthKBps,
		})
	}
	blob, sig, _, err := sg.SignConfig(pkg)
	if err != nil {
		return 0, err
	}
	if err := st.SaveConfigVersion(ctx, cloudID, version, blob, sig, config.SumHex(blob)); err != nil {
		return 0, err
	}
	return version, nil
}

// RebuildConfig 重建某云的签名配置并推送(控制台/CLI 调用)。
func (srv *Server) RebuildConfig(ctx context.Context, cloudID, actor string) (uint64, error) {
	version, err := BuildConfig(ctx, srv.st, srv.cfg.Signer, cloudID)
	if err != nil {
		return 0, err
	}
	_ = srv.st.Log(ctx, actor, "config.rebuild", cloudID, fmt.Sprintf("version=%d", version))
	if err := srv.tunnels.PushLatest(ctx, cloudID); err != nil {
		srv.log.Warn("config push after rebuild", "cloud", cloudID, "err", err)
	}
	return version, nil
}

// Tunnels 暴露隧道管理器(测试/控制台用)。
func (srv *Server) Tunnels() *TunnelMgr { return srv.tunnels }

// OnlineUsers 返回当前已认证在线的客户端连接:用户名 → 连接数。
// 与 LiveSessions(正在中继数据流的会话)不同,这里统计"长连接在线"的客户端,
// 客户端登录后即便没有通道流量也计入。用于 S7 用户页在线列与 S2 在线客户端 KPI。
func (srv *Server) OnlineUsers() map[string]int {
	srv.sessMu.Lock()
	sessions := make([]*clientSession, 0, len(srv.sessions))
	for _, s := range srv.sessions {
		sessions = append(sessions, s)
	}
	srv.sessMu.Unlock()
	out := map[string]int{}
	for _, sess := range sessions {
		if u := sess.currentUser(); u != nil {
			out[u.Name]++
		}
	}
	return out
}

// LiveSessions 返回当前正在中继的会话快照(控制台 S5/S8 实时会话)。
func (srv *Server) LiveSessions() []console.LiveSession {
	srv.liveMu.Lock()
	defer srv.liveMu.Unlock()
	out := make([]console.LiveSession, 0, len(srv.live))
	for _, ls := range srv.live {
		rx, tx := ls.snapshot()
		out = append(out, console.LiveSession{
			ID: ls.id, User: ls.userName, ChannelID: ls.channelID,
			CloudID: ls.cloudID, Source: ls.source, StartedAt: ls.startedAt, Rx: rx, Tx: tx,
		})
	}
	return out
}

// KickSession 断开一条实时会话。
func (srv *Server) KickSession(id uint64) bool {
	srv.liveMu.Lock()
	ls := srv.live[id]
	srv.liveMu.Unlock()
	if ls == nil {
		return false
	}
	ls.kick("被管理员断开")
	return true
}

// KickChannel 断开某通道的全部会话(停用/删除通道)。
func (srv *Server) KickChannel(channelID, reason string) int {
	return srv.kickWhere(reason, func(ls *liveSession) bool { return ls.channelID == channelID })
}

// KickUserChannel 断开某用户在指定通道上的会话(撤授权)。
func (srv *Server) KickUserChannel(userID int64, channelID, reason string) int {
	return srv.kickWhere(reason, func(ls *liveSession) bool {
		return ls.userID == userID && ls.channelID == channelID
	})
}

// KickUser 断开某用户的全部会话(禁用账号/吊销设备)。
func (srv *Server) KickUser(userID int64, reason string) int {
	return srv.kickWhere(reason, func(ls *liveSession) bool { return ls.userID == userID })
}

func (srv *Server) kickWhere(reason string, match func(*liveSession) bool) int {
	srv.liveMu.Lock()
	var targets []*liveSession
	for _, ls := range srv.live {
		if match(ls) {
			targets = append(targets, ls)
		}
	}
	srv.liveMu.Unlock()
	for _, ls := range targets {
		ls.kick(reason)
	}
	return len(targets)
}

// NotifyChannelRemoved 是 S6 第二步:向受影响的已登录客户端推送
// channels_changed,客户端刷新后停止本地监听并回 listen_ack。
// total 为受影响账号数(含离线),confirmed 为已确认停止监听的账号数。
// 超时未确认不阻塞删除流程。
func (s *Server) NotifyChannelRemoved(channelID string, affected []string, wait time.Duration) (total, confirmed int) {
	set := map[string]bool{}
	for _, name := range affected {
		if name != "" {
			set[name] = true
		}
	}
	total = len(set)
	type snap struct {
		sess *clientSession
		name string
	}
	s.sessMu.Lock()
	var list []snap
	for _, sess := range s.sessions {
		sess.mu.Lock()
		u := sess.user
		sess.mu.Unlock()
		if u == nil || !set[u.Name] {
			continue
		}
		list = append(list, snap{sess: sess, name: u.Name})
	}
	s.sessMu.Unlock()
	for _, x := range list {
		x.sess.pushControl(proto.TypeChannelsChanged, nil)
	}
	deadline := time.Now().Add(wait)
	confirmedUsers := map[string]bool{}
	for {
		for _, x := range list {
			known, listening := x.sess.isListening(channelID)
			// 已明确回 OK=false,或从未监听(known=false)都视为已停监听。
			if (known && !listening) || !known {
				confirmedUsers[x.name] = true
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return total, len(confirmedUsers)
}

// NotifyChannelsChanged 向所有在线客户端推送 channels_changed,
// 触发它们重新拉取通道视图。用于通道新增/启停/授权变更后即时刷新员工端。
func (srv *Server) NotifyChannelsChanged() {
	srv.sessMu.Lock()
	sessions := make([]*clientSession, 0, len(srv.sessions))
	for _, s := range srv.sessions {
		sessions = append(sessions, s)
	}
	srv.sessMu.Unlock()
	for _, sess := range sessions {
		sess.pushControl(proto.TypeChannelsChanged, nil)
	}
}

// SystemMetrics 汇总 S9 顶部「ZZ 本体」卡片所需指标。
func (srv *Server) SystemMetrics() console.SystemMetrics {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	online := 0
	srv.sessMu.Lock()
	for _, sess := range srv.sessions {
		sess.mu.Lock()
		u := sess.user
		sess.mu.Unlock()
		if u != nil {
			online++
		}
	}
	srv.sessMu.Unlock()
	srv.liveMu.Lock()
	active := len(srv.live)
	srv.liveMu.Unlock()

	m := console.SystemMetrics{
		Version:       buildinfo.Version,
		UptimeS:       int64(time.Since(srv.startAt).Seconds()),
		ActiveStreams: active,
		OnlineClients: online,
		MemKB:         int64(ms.Sys / 1024),
		HA:            "未启用(单实例)",
		ControlTone:   "success",
	}
	// 进程 CPU:用 runtime/metrics 的累计 CPU 秒数做差分。
	var samples = []metrics.Sample{{Name: "/cpu/classes/total:cpu-seconds"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() == metrics.KindFloat64 {
		v := samples[0].Value.Float64()
		srv.cpuMu.Lock()
		if !srv.cpuLastAt.IsZero() {
			dt := time.Since(srv.cpuLastAt).Seconds()
			if dt > 0 {
				m.CPUPercent = (v - srv.cpuLast) / dt * 100
			}
		}
		srv.cpuLast, srv.cpuLastAt = v, time.Now()
		srv.cpuMu.Unlock()
	}
	if len(srv.cfg.TunnelCert.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(srv.cfg.TunnelCert.Certificate[0]); err == nil {
			m.CertFP = transport.Fingerprint(srv.cfg.TunnelCert.Certificate[0]).Colons()
			m.CertNotAfter = leaf.NotAfter.Local().Format("2006-01-02")
			m.ControlExpires = leaf.NotAfter.Local().Format("2006-01-02 15:04")
			if time.Until(leaf.NotAfter) < 30*24*time.Hour {
				m.ControlTone = "warning"
			}
		}
	}
	return m
}
