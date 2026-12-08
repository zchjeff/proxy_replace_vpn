//go:build !agent

// Package clientcore 是 zz 客户端的无 GUI 内核:拨号认证、通道卡状态、
// 本地端口监听、断线自动重连、字节计数。GUI(Fyne)只是它的一层壳,
// 本包可独立集成测试。
package clientcore

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"zz/internal/proto"
	"zz/internal/transport"
)

// State 是客户端连接状态机。
type State int

const (
	StateDisconnected State = iota
	StateConnecting
	StateConnected
	StateReconnecting
)

func (s State) String() string {
	switch s {
	case StateConnecting:
		return "connecting"
	case StateConnected:
		return "connected"
	case StateReconnecting:
		return "reconnecting"
	default:
		return "disconnected"
	}
}

// ChannelStatus 是一张通道卡的实时状态(计数器原子读)。
type ChannelStatus struct {
	View      proto.ChannelView
	LocalPort int
	Listening bool
	Error     string
	BytesIn   atomic.Int64 // 后端→本地
	BytesOut  atomic.Int64 // 本地→后端
	Sessions  atomic.Int64
}

// 事件类型(GUI 据此刷新)。
const (
	EventState    = "state"    // 整体连接状态变化
	EventChannels = "channels" // 通道列表变化
	EventChannel  = "channel"  // 单通道状态/计数变化
	EventLogout   = "logout"   // 服务端强制登出
	EventToast    = "toast"    // 提示(E 码文案等)
)

// Event 是推给 GUI 的事件。
type Event struct {
	Type    string
	Channel string
	Msg     string
	Code    uint16
}

// Options 构造参数。
type Options struct {
	ServerAddr string           // 如 zz.example.com:7000
	AltServer  string           // 可选:主服务器不可达时的备用地址
	ServerPin  transport.Pin    // ZZ 服务端证书指纹(安装时固定)
	Cert       *tls.Certificate // 可选:已注册的设备证书
	StateDir   string           // token 等本地状态
	PortMin    int              // 本地监听端口范围起始(0 = 随机)
	PortMax    int              // 本地监听端口范围结束(0 = 随机)
	Logger     *slog.Logger
	OnEvent    func(Event)
}

// stateFile 是落盘的恢复状态(token)。
type stateFile struct {
	ServerAddr string `json:"server_addr"`
	User       string `json:"user"`
	Access     string `json:"access"`
	Refresh    string `json:"refresh"`
}

// Client 是客户端内核。
type Client struct {
	opts   Options
	logger *slog.Logger

	mu        sync.Mutex
	state     State
	conn      transport.Conn
	ctrl      transport.Stream
	user      string
	access    string
	refresh   string
	certCount int
	certQuota int
	running   bool
	gen       uint64 // 连接代:维护 goroutine 换代退出

	ctrlMu      sync.Mutex // 控制流写串行化
	pendMu      sync.Mutex
	pendingUDP  map[uint32]chan *proto.UDPOpenResp
	pendingCert chan *proto.CertResp

	pendingChangePass chan *proto.ChangePasswordResp

	channelsMu sync.Mutex
	channels   map[string]*ChannelStatus

	listenersMu sync.Mutex
	listeners   map[string]*localTCP // channelID → 本地 TCP 监听
	udps        map[string]*localUDP // channelID → 本地 UDP 监听
	udpRefs     map[uint32]*udpRef   // 本地 sid → 回程路由
	nextSid     uint32

	pingSeq uint64

	retryCh chan struct{}
	stopCh  chan struct{}

	// 网络质量与会话恢复提示(GUI 状态条/断线页用)。
	rttMs atomic.Int64

	recMu            sync.Mutex
	reconnectAttempt int
	nextRetry        time.Time
	lastReason       string

	reconnectDeadline time.Time
	logoutReason      string
}

// udpRef 是本地 UDP 会话的回程路由。
type udpRef struct {
	flow *udpFlow
	lu   *localUDP
	addr string
}

// New 构造客户端(不连接)。
func New(opts Options) (*Client, error) {
	if opts.ServerAddr == "" {
		return nil, errors.New("clientcore: missing server addr")
	}
	if opts.ServerPin == "" {
		return nil, errors.New("clientcore: missing server pin")
	}
	if opts.StateDir == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, err
		}
		opts.StateDir = filepath.Join(dir, "zz")
	}
	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		return nil, err
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	// 已注册设备证书:存在则直接用,避免每次登录重新登记。
	if opts.Cert == nil {
		crtPath := filepath.Join(opts.StateDir, "device.crt")
		keyPath := filepath.Join(opts.StateDir, "device.key")
		if _, e1 := os.Stat(crtPath); e1 == nil {
			if _, e2 := os.Stat(keyPath); e2 == nil {
				if pair, e := tls.LoadX509KeyPair(crtPath, keyPath); e == nil {
					opts.Cert = &pair
				}
			}
		}
	}
	return &Client{
		opts:              opts,
		logger:            opts.Logger,
		pendingUDP:        make(map[uint32]chan *proto.UDPOpenResp),
		pendingCert:       make(chan *proto.CertResp, 1),
		pendingChangePass: make(chan *proto.ChangePasswordResp, 1),
		channels:          make(map[string]*ChannelStatus),
		listeners:         make(map[string]*localTCP),
		udps:              make(map[string]*localUDP),
		udpRefs:           make(map[uint32]*udpRef),
		retryCh:           make(chan struct{}, 1),
		stopCh:            make(chan struct{}),
	}, nil
}

func (c *Client) emit(t, channel, msg string, code uint16) {
	if c.opts.OnEvent != nil {
		go c.opts.OnEvent(Event{Type: t, Channel: channel, Msg: msg, Code: code})
	}
}

// SetPortRange 更新本地监听端口范围(0/0 表示随机端口)。
func (c *Client) SetPortRange(min, max int) {
	c.mu.Lock()
	c.opts.PortMin, c.opts.PortMax = min, max
	c.mu.Unlock()
}

// RTT 返回最近一次心跳往返时延(0 表示尚未测得)。
// CertInfo 返回服务端记录的本账号设备证书数量与配额(登录/登记后更新)。
func (c *Client) CertInfo() (count, quota int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.certCount, c.certQuota
}

func (c *Client) setCertInfo(count, quota int) {
	if count < 0 {
		count = 0
	}
	if quota <= 0 {
		quota = 2
	}
	c.mu.Lock()
	c.certCount, c.certQuota = count, quota
	c.mu.Unlock()
}

// RetryNow 立即唤醒重连循环(用于断线页面的“立即重试”)。
func (c *Client) RetryNow() {
	c.recMu.Lock()
	c.reconnectDeadline = time.Now().Add(2 * time.Minute)
	c.recMu.Unlock()
	select {
	case c.retryCh <- struct{}{}:
	default:
	}
}

func (c *Client) RTT() time.Duration {
	ms := c.rttMs.Load()
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// ReconnectInfo 返回 (第几次重连, 下次重连时间, 最近失败原因)。
func (c *Client) ReconnectInfo() (int, time.Time, string) {
	c.recMu.Lock()
	defer c.recMu.Unlock()
	return c.reconnectAttempt, c.nextRetry, c.lastReason
}

// EnrollDevice 确保本机有设备私钥并完成一次设备证书登记。
func (c *Client) EnrollDevice() error { return c.enroll("") }

// ReissueDevice 用账号密码重新签发设备证书:服务端校验密码后吊销旧证书,
// 再用本机同一私钥签发新证书(每账号上限由服务端配置,默认 3 张)。
func (c *Client) ReissueDevice(password string) error {
	if password == "" {
		return errors.New("clientcore: 重签需要账号密码")
	}
	return c.enroll(password)
}

func (c *Client) enroll(password string) error {
	crtPath := filepath.Join(c.opts.StateDir, "device.crt")
	keyPath := filepath.Join(c.opts.StateDir, "device.key")
	if password == "" {
		if pair, err := tls.LoadX509KeyPair(crtPath, keyPath); err == nil {
			c.mu.Lock()
			c.opts.Cert = &pair
			c.mu.Unlock()
			return nil
		}
	}
	var priv ed25519.PrivateKey
	if raw, err := os.ReadFile(keyPath); err == nil {
		k, perr := x509.ParsePKCS8PrivateKey(raw)
		if perr != nil {
			return fmt.Errorf("clientcore: parse device key: %w", perr)
		}
		var ok bool
		if priv, ok = k.(ed25519.PrivateKey); !ok {
			return errors.New("clientcore: device key is not ed25519")
		}
	} else {
		var pub ed25519.PublicKey
		var gerr error
		pub, priv, gerr = ed25519.GenerateKey(rand.Reader)
		if gerr != nil {
			return gerr
		}
		der, gerr := x509.MarshalPKCS8PrivateKey(priv)
		if gerr != nil {
			return gerr
		}
		if gerr := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); gerr != nil {
			return gerr
		}
		_ = pub
	}
	pubDER, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		return err
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	if err := c.certEnroll(string(pubPEM), password); err != nil {
		return err
	}
	pair, err := tls.LoadX509KeyPair(crtPath, keyPath)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.opts.Cert = &pair
	c.mu.Unlock()
	return nil
}

func (c *Client) setState(s State) {
	c.mu.Lock()
	c.state = s
	c.mu.Unlock()
	c.emit(EventState, "", s.String(), 0)
}

// State 读当前状态。
func (c *Client) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// User 读当前登录用户(未登录为空)。
func (c *Client) User() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.user
}

// Channels 返回通道卡快照(按通道 ID 排序)。
func (c *Client) Channels() []*ChannelStatus {
	c.channelsMu.Lock()
	defer c.channelsMu.Unlock()
	out := make([]*ChannelStatus, 0, len(c.channels))
	for _, ch := range c.channels {
		out = append(out, ch)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].View.ChannelID < out[j-1].View.ChannelID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (c *Client) channel(id string) *ChannelStatus {
	c.channelsMu.Lock()
	defer c.channelsMu.Unlock()
	return c.channels[id]
}

// setChannels 用登录/刷新结果更新通道卡(保留计数)。
func (c *Client) setChannels(views []proto.ChannelView) {
	c.channelsMu.Lock()
	next := make(map[string]*ChannelStatus, len(views))
	removed := make([]string, 0)
	for _, v := range views {
		if old := c.channels[v.ChannelID]; old != nil {
			old.View = v
			next[v.ChannelID] = old
			continue
		}
		next[v.ChannelID] = &ChannelStatus{View: v}
	}
	for id := range c.channels {
		if next[id] == nil {
			removed = append(removed, id)
		}
	}
	c.channels = next
	c.channelsMu.Unlock()
	// 授权被撤销/通道删除:立刻停本地监听并回 listen_ack,
	// 让服务端删除向导能统计“已确认停监听”的客户端数。
	for _, id := range removed {
		c.DisconnectChannel(id)
	}
	c.emit(EventChannels, "", "", 0)
}

// ---- 连接与认证 ----

// Login 密码登录:拨号 → auth_password → 通道列表 → 维持循环。
func (c *Client) Login(ctx context.Context, user, password string) error {
	_ = c.disconnect()
	c.setState(StateConnecting)
	views, access, refresh, err := c.dialAuth(ctx, user, password)
	if err != nil {
		c.setState(StateDisconnected)
		return err
	}
	c.afterConnect(user, access, refresh, views)
	return nil
}

// Resume 用落盘 token 自动重登(启动时)。
func (c *Client) Resume(ctx context.Context) error {
	st, err := c.loadState()
	if err != nil {
		return fmt.Errorf("clientcore: %w", err)
	}
	if st == nil || st.Access == "" {
		return errors.New("clientcore: 无保存的登录状态")
	}
	c.setState(StateConnecting)
	views, err := c.dialToken(ctx, st.Access)
	if err != nil {
		c.setState(StateDisconnected)
		return err
	}
	c.afterConnect(st.User, st.Access, st.Refresh, views)
	return nil
}

func (c *Client) afterConnect(user, access, refresh string, views []proto.ChannelView) {
	c.mu.Lock()
	c.user, c.access, c.refresh = user, access, refresh
	c.running = true
	c.gen++
	gen := c.gen
	c.mu.Unlock()
	c.setChannels(views)
	c.saveState()
	c.setState(StateConnected)
	go c.readLoop(gen)
	go c.pingLoop(gen)
	go c.datagramPump(gen)
}

// Logout 主动登出:关连接、清 token。
func (c *Client) LogoutReason() string {
	c.recMu.Lock()
	defer c.recMu.Unlock()
	return c.logoutReason
}

func (c *Client) Logout() {
	c.mu.Lock()
	c.running = false
	c.access, c.refresh = "", ""
	c.mu.Unlock()
	c.disconnect()
	c.clearState()
	c.setState(StateDisconnected)
	c.emit(EventLogout, "", c.LogoutReason(), 0)
}

// disconnect 关闭当前隧道(不动本地监听)。
func (c *Client) disconnect() error {
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.ctrl = nil
	c.mu.Unlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// dial 拨号 + 开控制流。
func (c *Client) dial(ctx context.Context) (transport.Conn, transport.Stream, error) {
	d := &transport.Dialer{
		ALPN:         "zz-client/1",
		ServerPin:    c.opts.ServerPin,
		Cert:         c.opts.Cert,
		LastGoodPath: filepath.Join(c.opts.StateDir, "lastgood.json"),
	}
	endpoints := []string{c.opts.ServerAddr}
	if c.opts.AltServer != "" && c.opts.AltServer != c.opts.ServerAddr {
		endpoints = append(endpoints, c.opts.AltServer)
	}
	var lastErr error
	for _, ep := range endpoints {
		ectx, cancel := context.WithTimeout(ctx, 8*time.Second)
		conn, err := d.Dial(ectx, ep)
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		ctrl, err := conn.OpenStream(ctx, proto.RoleControl)
		if err != nil {
			conn.Close()
			lastErr = err
			continue
		}
		return conn, ctrl, nil
	}
	if lastErr == nil {
		lastErr = errors.New("clientcore: no server address")
	}
	return nil, nil, lastErr
}

// SetServers 更新主/备服务器(设置页保存后立即生效,下次拨号使用)。
func (c *Client) SetServers(primary, alt string) {
	c.mu.Lock()
	c.opts.ServerAddr, c.opts.AltServer = primary, alt
	c.mu.Unlock()
}

// ctrlWrite 串行写控制帧。
func (c *Client) ctrlWrite(env *proto.Envelope) error {
	c.mu.Lock()
	ctrl := c.ctrl
	c.mu.Unlock()
	if ctrl == nil {
		return errors.New("clientcore: not connected")
	}
	c.ctrlMu.Lock()
	defer c.ctrlMu.Unlock()
	_ = ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := proto.WriteControlFrame(ctrl, env)
	_ = ctrl.SetWriteDeadline(time.Time{})
	return err
}

// dialAuth 密码认证。
func (c *Client) dialAuth(ctx context.Context, user, password string) (views []proto.ChannelView, access, refresh string, err error) {
	conn, ctrl, err := c.dial(ctx)
	if err != nil {
		return nil, "", "", err
	}
	c.mu.Lock()
	c.conn, c.ctrl = conn, ctrl
	c.mu.Unlock()

	env := proto.NewEnvelope(proto.TypeAuthPassword, proto.AuthPasswordReq{User: user, Password: password})
	if err := c.ctrlWrite(env); err != nil {
		c.disconnect()
		return nil, "", "", err
	}
	// 认证应答(此时 readLoop 未启动,直接读)
	resp, err := proto.ReadControlFrame(ctrl)
	if err != nil {
		c.disconnect()
		return nil, "", "", err
	}
	if resp.Type == proto.TypeAlarm { // 旁路告警帧,跳过
		resp, err = proto.ReadControlFrame(ctrl)
		if err != nil {
			c.disconnect()
			return nil, "", "", err
		}
	}
	var ack proto.AuthResp
	if resp.Type != proto.TypeAuthResp {
		c.disconnect()
		return nil, "", "", fmt.Errorf("clientcore: want auth_resp, got %s", resp.Type)
	}
	if err := resp.Decode(&ack); err != nil {
		c.disconnect()
		return nil, "", "", err
	}
	if !ack.OK {
		c.disconnect()
		return nil, "", "", &proto.Error{Code: ack.Code, Msg: ack.Msg}
	}
	c.setCertInfo(ack.CertCount, ack.CertQuota)
	return ack.Channels, ack.AccessToken, ack.RefreshToken, nil
}

// dialToken token 重认证。
func (c *Client) dialToken(ctx context.Context, token string) (views []proto.ChannelView, err error) {
	conn, ctrl, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.conn, c.ctrl = conn, ctrl
	c.mu.Unlock()

	env := proto.NewEnvelope(proto.TypeAuthToken, struct {
		Token string `json:"token"`
	}{Token: token})
	if err := c.ctrlWrite(env); err != nil {
		c.disconnect()
		return nil, err
	}
	resp, err := proto.ReadControlFrame(ctrl)
	if err != nil {
		c.disconnect()
		return nil, err
	}
	var ack proto.AuthResp
	if resp.Type != proto.TypeAuthResp {
		c.disconnect()
		return nil, fmt.Errorf("clientcore: want auth_resp, got %s", resp.Type)
	}
	if err := resp.Decode(&ack); err != nil {
		c.disconnect()
		return nil, err
	}
	if !ack.OK {
		c.disconnect()
		return nil, &proto.Error{Code: ack.Code, Msg: ack.Msg}
	}
	c.setCertInfo(ack.CertCount, ack.CertQuota)
	return ack.Channels, nil
}

// CertEnroll 注册设备证书(登录后):pubPEM 为 Ed25519 公钥(PEM)。
// 控制流由 readLoop 唯一读取,这里只等应答通道,避免两个读者抢帧。
func (c *Client) CertEnroll(pubPEM string) error { return c.certEnroll(pubPEM, "") }

// CertEnrollWithPassword 带密码重签:服务端会先吊销该账号旧证书。
func (c *Client) CertEnrollWithPassword(pubPEM, password string) error {
	return c.certEnroll(pubPEM, password)
}

func (c *Client) certEnroll(pubPEM, password string) error {
	select {
	case <-c.pendingCert:
	default:
	}
	req := proto.CertEnrollReq{PublicKeyPEM: pubPEM, Password: password}
	if err := c.ctrlWrite(proto.NewEnvelope(proto.TypeCertEnroll, req)); err != nil {
		return err
	}
	var resp *proto.CertResp
	select {
	case resp = <-c.pendingCert:
	case <-time.After(10 * time.Second):
		return errors.New("clientcore: cert enroll timeout")
	case <-c.stopCh:
		return errors.New("clientcore: closed")
	}
	if !resp.OK {
		return &proto.Error{Code: resp.Code, Msg: resp.Msg}
	}
	c.setCertInfo(resp.Count, resp.Quota)
	certPath := filepath.Join(c.opts.StateDir, "device.crt")
	if err := os.WriteFile(certPath, []byte(resp.CertPEM), 0o600); err != nil {
		return err
	}
	return nil
}

// ChangePassword 自助修改登录密码:旧密码校验通过后服务端更新哈希并吊销本账号
// 全部登录 token。当前连接继续可用,断线/重连需用新密码重新登录。
func (c *Client) ChangePassword(oldPassword, newPassword string) error {
	select {
	case <-c.pendingChangePass:
	default:
	}
	req := proto.ChangePasswordReq{OldPassword: oldPassword, NewPassword: newPassword}
	if err := c.ctrlWrite(proto.NewEnvelope(proto.TypeChangePassword, req)); err != nil {
		return err
	}
	var resp *proto.ChangePasswordResp
	select {
	case resp = <-c.pendingChangePass:
	case <-time.After(10 * time.Second):
		return errors.New("clientcore: change password timeout")
	case <-c.stopCh:
		return errors.New("clientcore: closed")
	}
	if !resp.OK {
		return &proto.Error{Code: resp.Code, Msg: resp.Msg}
	}
	return nil
}

// ---- 维持循环 ----

// readLoop 是控制流唯一读方:分发事件 + 应答配对。
func (c *Client) readLoop(gen uint64) {
	for {
		c.mu.Lock()
		ctrl := c.ctrl
		g := c.gen
		running := c.running
		c.mu.Unlock()
		if ctrl == nil || !running || g != gen {
			return
		}
		env, err := proto.ReadControlFrame(ctrl)
		if err != nil {
			if g == c.currentGen() && c.State() == StateConnected {
				c.onTunnelDown(err)
			}
			return
		}
		switch env.Type {
		case proto.TypeChannelsChanged:
			c.RefreshChannels()
		case proto.TypeChannelsResp:
			var views []proto.ChannelView
			if err := env.Decode(&views); err == nil {
				c.setChannels(views)
			}
		case proto.TypeForceLogout:
			var fl proto.ForceLogout
			_ = env.Decode(&fl)
			// Logout 自身会 emit EventLogout;这里不再重复发,否则 GUI 会弹两次登录窗。
			_ = fl
			c.Logout()
			return
		case proto.TypeUDPOpenResp:
			var resp proto.UDPOpenResp
			if err := env.Decode(&resp); err == nil {
				c.pendMu.Lock()
				if ch := c.pendingUDP[resp.SID]; ch != nil {
					delete(c.pendingUDP, resp.SID)
					select {
					case ch <- &resp:
					default:
					}
				}
				c.pendMu.Unlock()
			}
		case proto.TypePong:
			var pong proto.Pong
			if err := env.Decode(&pong); err == nil && pong.SentAt > 0 {
				c.rttMs.Store(time.Since(time.UnixMilli(pong.SentAt)).Milliseconds())
			}
		case proto.TypeCertResp:
			var resp proto.CertResp
			if err := env.Decode(&resp); err == nil {
				select {
				case c.pendingCert <- &resp:
				default:
				}
			}
		case proto.TypeChangePasswordResp:
			var resp proto.ChangePasswordResp
			if err := env.Decode(&resp); err == nil {
				select {
				case c.pendingChangePass <- &resp:
				default:
				}
			}
		default:
		}
	}
}

func (c *Client) currentGen() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

// pingLoop 10s 心跳;写失败触发断链恢复。
func (c *Client) pingLoop(gen uint64) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
		}
		if c.State() != StateConnected || c.currentGen() != gen {
			return
		}
		c.pingSeq++
		env := proto.NewEnvelope(proto.TypePing, proto.Ping{SentAt: time.Now().UnixMilli()})
		env.Seq = c.pingSeq
		if err := c.ctrlWrite(env); err != nil {
			if c.currentGen() == gen && c.State() == StateConnected {
				c.onTunnelDown(err)
			}
			return
		}
	}
}

// datagramPump 回程数据报:agent→本地端口。
func (c *Client) datagramPump(gen uint64) {
	for {
		c.mu.Lock()
		conn := c.conn
		g := c.gen
		running := c.running
		c.mu.Unlock()
		if conn == nil || !running || g != gen {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
		b, err := conn.ReceiveDatagram(ctx)
		cancel()
		if err != nil {
			return
		}
		sid, payload, err := proto.DecodeDatagram(b)
		if err != nil {
			continue
		}
		c.listenersMu.Lock()
		ref := c.udpRefs[sid]
		c.listenersMu.Unlock()
		if ref == nil {
			continue
		}
		ref.lu.deliver(payload, ref.addr)
	}
}

// onTunnelDown 断链:本地监听保持(新连接立即断开),退避自动重连。
func (c *Client) onTunnelDown(cause error) {
	c.disconnect()
	c.recMu.Lock()
	if c.reconnectDeadline.IsZero() {
		c.reconnectDeadline = time.Now().Add(2 * time.Minute)
	}
	c.recMu.Unlock()
	c.setState(StateReconnecting)
	c.emit(EventToast, "", "连接断开,自动重连中("+cause.Error()+")", proto.E3001)
	go c.reconnectLoop()
}

// reconnectLoop 退避重连:3s→10s→30s→60s(上限);成功恢复后换代重启维持循环。
func (c *Client) reconnectLoop() {
	backoffs := []time.Duration{3 * time.Second, 10 * time.Second, 30 * time.Second, 60 * time.Second}
	for i := 0; ; i++ {
		delay := backoffs[minI(i, len(backoffs)-1)]
		c.recMu.Lock()
		c.reconnectAttempt = i + 1
		c.nextRetry = time.Now().Add(delay)
		c.recMu.Unlock()
		select {
		case <-c.stopCh:
			return
		case <-c.retryCh:
			// 用户点了“立即重试”:跳过本次退避等待。
		case <-time.After(delay):
		}
		if c.State() != StateReconnecting {
			return
		}
		c.recMu.Lock()
		expired := !c.reconnectDeadline.IsZero() && time.Now().After(c.reconnectDeadline)
		if expired {
			c.logoutReason = "连续 2 分钟无法重连,请重新登录"
			c.lastReason = c.logoutReason
		}
		c.recMu.Unlock()
		if expired {
			c.Logout()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		views, err := c.dialToken(ctx, c.currentAccess())
		cancel()
		if err == nil {
			c.recMu.Lock()
			c.reconnectAttempt = 0
			c.nextRetry = time.Time{}
			c.lastReason = ""
			c.reconnectDeadline = time.Time{}
			c.logoutReason = ""
			c.recMu.Unlock()
			c.mu.Lock()
			c.gen++
			gen := c.gen
			c.mu.Unlock()
			c.setChannels(views)
			c.setState(StateConnected)
			c.emit(EventToast, "", "已恢复连接", 0)
			go c.readLoop(gen)
			go c.pingLoop(gen)
			go c.datagramPump(gen)
			return
		}
		c.recMu.Lock()
		c.lastReason = err.Error()
		c.recMu.Unlock()
		c.logger.Warn("reconnect failed", "err", err)
	}
}

func (c *Client) currentAccess() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.access
}

// RefreshChannels 请求最新通道列表:只发 list_channels 即可,应答由 readLoop
// 统一收走(TypeChannelsResp 分支)并 setChannels。任何线程都可安全调用;
// 不再在调用方内联读控制流,避免与 readLoop 争抢导致帧错位/卡死。
func (c *Client) RefreshChannels() {
	_ = c.ctrlWrite(proto.NewEnvelope(proto.TypeListChannels, nil))
}

// openDataStream 在隧道上开一条数据流(带 5s 超时)。
func (c *Client) openDataStream(channelID string) (transport.Stream, error) {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return nil, &proto.Error{Code: proto.E3001, Msg: proto.ErrText(proto.E3001)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := conn.OpenStream(ctx, proto.RoleData)
	if err != nil {
		return nil, &proto.Error{Code: proto.E3001, Msg: err.Error()}
	}
	if err := proto.WriteDataOpen(s, channelID); err != nil {
		s.Close()
		return nil, &proto.Error{Code: proto.E3001, Msg: err.Error()}
	}
	if res := proto.ReadDataResult(s); res != nil {
		s.Close()
		if pe, ok := res.(*proto.Error); ok {
			return nil, pe
		}
		return nil, &proto.Error{Code: proto.E3001, Msg: res.Error()}
	}
	return s, nil
}

// ---- 状态持久化 ----

func (c *Client) statePath() string { return filepath.Join(c.opts.StateDir, "state.json") }

func (c *Client) saveState() {
	c.mu.Lock()
	st := stateFile{ServerAddr: c.opts.ServerAddr, User: c.user, Access: c.access, Refresh: c.refresh}
	c.mu.Unlock()
	b, err := jsonMarshal(st)
	if err != nil {
		return
	}
	tmp := c.statePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		c.logger.Warn("save state", "err", err)
		return
	}
	_ = os.Rename(tmp, c.statePath())
}

func (c *Client) loadState() (*stateFile, error) {
	b, err := os.ReadFile(c.statePath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var st stateFile
	if err := jsonUnmarshal(b, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (c *Client) clearState() { _ = os.Remove(c.statePath()) }

// Close 停止一切。
func (c *Client) Close() {
	c.mu.Lock()
	c.running = false
	c.mu.Unlock()
	select {
	case <-c.stopCh:
	default:
		close(c.stopCh)
	}
	c.disconnect()
}
