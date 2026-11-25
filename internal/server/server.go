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
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"zz/internal/authn"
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
}

// ConsoleConfig 是控制台 SSR 配置。
type ConsoleConfig struct {
	Listen     string // 如 127.0.0.1:7001(仅办公室内网)
	PackageDir string // 安装包生成目录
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
}

// New 构造服务端(不启动)。
func New(cfg Config) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Notify == nil {
		cfg.Notify = notify.New("")
	}
	srv := &Server{
		cfg:      cfg,
		st:       cfg.Store,
		log:      cfg.Logger,
		lim:      authn.NewLimiter(),
		sessions: make(map[uint64]*clientSession),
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
	for _, ag := range agents {
		go srv.tunnels.Manage(ctx, ag)
	}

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
		}, srv.cfg.Notify, srv.cfg.Console.PackageDir, srv.log)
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

// BuildAgentPackage 生成某云 agent 安装包(控制台/CLI 共用)。
// cap 网段取自云登记表(ListClouds),预填进包内 cap.yaml。
func (srv *Server) BuildAgentPackage(cloudID, name, listen string) (token, archivePath, manifestSHA string, err error) {
	outDir := filepath.Join(srv.cfg.Console.PackageDir, time.Now().Format("20060102-150405")+"-"+cloudID)
	var capCIDRs []string
	clouds, _ := srv.st.ListClouds(context.Background())
	for i := range clouds {
		if clouds[i].ID == cloudID {
			capCIDRs = clouds[i].CapCIDRs
			break
		}
	}
	pkg, err := srv.cfg.Signer.BuildAgentPackage(outDir, cloudID, name, listen, capCIDRs)
	if err != nil {
		return "", "", "", err
	}
	token, tokenHash, err := authn.NewToken()
	if err != nil {
		return "", "", "", err
	}
	// 登记 agent(已存在则保持 endpoint 不动)
	agents, _ := srv.st.ListAgents(context.Background())
	agentID := int64(0)
	for _, a := range agents {
		if a.CloudID == cloudID {
			agentID = a.ID
		}
	}
	if agentID == 0 {
		agentID, err = srv.st.UpsertAgent(context.Background(), cloudID, name, "0.0.0.0:0", string(pkg.AgentCertFP))
		if err != nil {
			return "", "", "", err
		}
	}
	if err := srv.st.SavePackage(context.Background(), agentID, tokenHash, pkg.ArchivePath, pkg.ManifestSHA, time.Now().Add(24*time.Hour).Unix()); err != nil {
		return "", "", "", err
	}
	_ = srv.st.Log(context.Background(), "server", "agent.package", cloudID, filepath.Base(pkg.ArchivePath))
	srv.cfg.Notify.Info("package", "为云 "+cloudID+" 生成了 agent 安装包")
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
			ChannelID:    ch.ChannelID,
			Proto:        ch.Proto,
			Target:       ch.Target,
			MaxSessions:  ch.MaxSessions,
			IdleTimeoutS: ch.IdleTimeoutS,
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
