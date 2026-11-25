//go:build !agent

// Package clientcore 是 zz 客户端的无 GUI 内核:拨号认证、通道卡状态、
// 本地端口监听、断线自动重连、字节计数。GUI(Fyne)只是它的一层壳,
// 本包可独立集成测试。
package clientcore

import (
	"context"
	"crypto/tls"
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
	ServerAddr    string           // 如 zz.example.com:7000
	ServerPin     transport.Pin    // ZZ 服务端证书指纹(安装时固定)
	Cert          *tls.Certificate // 可选:已注册的设备证书
	StateDir      string           // token 等本地状态
	Logger        *slog.Logger
	OnEvent       func(Event)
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

	mu     sync.Mutex
	state  State
	conn   transport.Conn
	ctrl   transport.Stream
	user   string
	access string
	refresh string
	running bool
	gen     uint64 // 连接代:维护 goroutine 换代退出

	ctrlMu sync.Mutex // 控制流写串行化
	pendMu  sync.Mutex
	pendingUDP map[uint32]chan *proto.UDPOpenResp

	channelsMu sync.Mutex
	channels   map[string]*ChannelStatus

	listenersMu sync.Mutex
	listeners   map[string]*localTCP // channelID → 本地 TCP 监听
	udps        map[string]*localUDP // channelID → 本地 UDP 监听
	udpRefs     map[uint32]*udpRef   // 本地 sid → 回程路由
	nextSid     uint32

	pingSeq uint64
	stopCh  chan struct{}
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
	return &Client{
		opts:       opts,
		logger:     opts.Logger,
		pendingUDP: make(map[uint32]chan *proto.UDPOpenResp),
		channels:   make(map[string]*ChannelStatus),
		listeners:  make(map[string]*localTCP),
		udps:       make(map[string]*localUDP),
		udpRefs:    make(map[uint32]*udpRef),
		stopCh:     make(chan struct{}),
	}, nil
}

func (c *Client) emit(t, channel, msg string, code uint16) {
	if c.opts.OnEvent != nil {
		go c.opts.OnEvent(Event{Type: t, Channel: channel, Msg: msg, Code: code})
	}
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
	for _, v := range views {
		if old := c.channels[v.ChannelID]; old != nil {
			old.View = v
			next[v.ChannelID] = old
			continue
		}
		next[v.ChannelID] = &ChannelStatus{View: v}
	}
	c.channels = next
	c.channelsMu.Unlock()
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
func (c *Client) Logout() {
	c.mu.Lock()
	c.running = false
	c.access, c.refresh = "", ""
	c.mu.Unlock()
	c.disconnect()
	c.clearState()
	c.setState(StateDisconnected)
	c.emit(EventLogout, "", "", 0)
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
	conn, err := d.Dial(ctx, c.opts.ServerAddr)
	if err != nil {
		return nil, nil, err
	}
	ctrl, err := conn.OpenStream(ctx, proto.RoleControl)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, ctrl, nil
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
	return ack.Channels, nil
}

// CertEnroll 注册设备证书(登录后):pubPEM 为 Ed25519 公钥(PEM)。
func (c *Client) CertEnroll(pubPEM string) error {
	if err := c.ctrlWrite(proto.NewEnvelope(proto.TypeCertEnroll, proto.CertEnrollReq{PublicKeyPEM: pubPEM})); err != nil {
		return err
	}
	c.mu.Lock()
	ctrl := c.ctrl
	c.mu.Unlock()
	if ctrl == nil {
		return errors.New("clientcore: 未登录")
	}
	resp, err := proto.ReadControlFrame(ctrl)
	if err != nil {
		return err
	}
	var ack proto.CertResp
	if resp.Type != proto.TypeCertResp || resp.Decode(&ack) != nil {
		return errors.New("clientcore: bad cert_resp")
	}
	if !ack.OK {
		return &proto.Error{Code: ack.Code, Msg: ack.Msg}
	}
	certPath := filepath.Join(c.opts.StateDir, "device.crt")
	if err := os.WriteFile(certPath, []byte(ack.CertPEM), 0o600); err != nil {
		return err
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
		case proto.TypeForceLogout:
			var fl proto.ForceLogout
			_ = env.Decode(&fl)
			c.emit(EventLogout, "", proto.ErrText(fl.Code), fl.Code)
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
			// 心跳回应:readLoop 保持活性即可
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
	c.setState(StateReconnecting)
	c.emit(EventToast, "", "连接断开,自动重连中("+cause.Error()+")", proto.E3001)
	go c.reconnectLoop()
}

// reconnectLoop 退避重连:3s→10s→30s→60s(上限);成功恢复后换代重启维持循环。
func (c *Client) reconnectLoop() {
	backoffs := []time.Duration{3 * time.Second, 10 * time.Second, 30 * time.Second, 60 * time.Second}
	for i := 0; ; i++ {
		select {
		case <-c.stopCh:
			return
		case <-time.After(backoffs[minI(i, len(backoffs)-1)]):
		}
		if c.State() != StateReconnecting {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		views, err := c.dialToken(ctx, c.currentAccess())
		cancel()
		if err == nil {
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
		c.logger.Warn("reconnect failed", "err", err)
	}
}

func (c *Client) currentAccess() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.access
}

// RefreshChannels 拉取最新通道列表(经 readLoop 之外的同步调用方使用)。
func (c *Client) RefreshChannels() {
	if err := c.ctrlWrite(proto.NewEnvelope(proto.TypeListChannels, nil)); err != nil {
		return
	}
	c.mu.Lock()
	ctrl := c.ctrl
	c.mu.Unlock()
	if ctrl == nil {
		return
	}
	// list_channels 的应答在 readLoop 读走前有小竞态窗口;这里直接读一次:
	// readLoop 只处理事件类帧,channels_resp 由本次调用读走。
	env, err := proto.ReadControlFrame(ctrl)
	if err != nil {
		return
	}
	var views []proto.ChannelView
	if env.Type != proto.TypeChannelsResp || env.Decode(&views) != nil {
		return
	}
	c.setChannels(views)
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
