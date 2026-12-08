//go:build !agent

package clientcli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"zz/internal/clientconfig"
	"zz/internal/clientcore"
	"zz/internal/transport"
)

// ChannelInfo 是 IPC/JSON 输出里的通道状态。
type ChannelInfo struct {
	ChannelID    string `json:"channel_id"`
	Name         string `json:"name"`
	Cloud        string `json:"cloud"`
	CloudDisplay string `json:"cloud_display,omitempty"`
	Proto        string `json:"proto"`
	HighRisk     bool   `json:"high_risk"`
	Listening    bool   `json:"listening"`
	LocalPort    int    `json:"local_port,omitempty"`
	Sessions     int64  `json:"sessions"`
	BytesIn      int64  `json:"bytes_in"`
	BytesOut     int64  `json:"bytes_out"`
	Error        string `json:"error,omitempty"`
}

// StatusSnapshot 是 status/channels IPC 与 --json 输出的快照。
type StatusSnapshot struct {
	Running          bool          `json:"running"`
	State            string        `json:"state"`
	User             string        `json:"user"`
	Server           string        `json:"server"`
	AltServer        string        `json:"alt_server,omitempty"`
	RTTms            int64         `json:"rtt_ms"`
	ReconnectAttempt int           `json:"reconnect_attempt,omitempty"`
	NextRetrySec     int64         `json:"next_retry_sec,omitempty"`
	LastReason       string        `json:"last_reason,omitempty"`
	UptimeSec        int64         `json:"uptime_sec"`
	Enabled          []string      `json:"enabled"` // 正在监听的通道 ID
	Channels         []ChannelInfo `json:"channels"`
}

// idResult 是 enable/disable 的逐通道结果。
type idResult struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
	HighRisk bool   `json:"high_risk,omitempty"`
	Port     int    `json:"port,omitempty"`
}

// daemon 是 zz client run 的前台守护:持有内核客户端、配置与事件循环,
// 并在状态目录的 unix socket 上应答 IPC(status/channels/enable/disable/logout)。
type daemon struct {
	mu       sync.Mutex
	cfg      clientconfig.ClientConfig
	cli      Client
	stateDir string
	cfgPath  string
	sockPath string
	logger   *slog.Logger
	events   chan clientcore.Event
	started  time.Time
}

// RunDaemon 实现 zz client run:恢复登录态 → 恢复上次启用的通道 → 前台事件循环,
// SIGTERM/SIGINT 优雅退出。退出码见 ExitOK/ExitFail/ExitStop。
func RunDaemon(stateDir string) error {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := loadConfig(stateDir)
	if stateDir == "" {
		stateDir = ResolveStateDir("")
	}
	if addr, pin := trim(cfg.ServerAddr), trim(cfg.ServerPin); addr == "" || pin == "" {
		return exitf(ExitStop, "未配置服务器地址/指纹:请先运行 zz client setup --server <host:port> --pin <64位指纹>")
	}
	pin, err := transport.ParsePin(cfg.ServerPin)
	if err != nil {
		return exitf(ExitStop, "服务器指纹不合法: %v;请重新运行 zz client setup 修正", err)
	}
	if !hasLoginState(stateDir) {
		return exitf(ExitStop, "尚未登录:请先运行 zz client login")
	}
	sockPath := SocketPath(stateDir)
	if err := ensureSocketFree(sockPath); err != nil {
		return exitf(ExitFail, "%v", err)
	}

	events := make(chan clientcore.Event, 64)
	cli, err := clientcore.New(clientcore.Options{
		ServerAddr: trim(cfg.ServerAddr),
		AltServer:  trim(cfg.AltServer),
		ServerPin:  pin,
		StateDir:   stateDir,
		PortMin:    cfg.PortMin,
		PortMax:    cfg.PortMax,
		Logger:     logger,
		OnEvent: func(ev clientcore.Event) {
			select {
			case events <- ev:
			default: // 事件积压时丢弃,绝不阻塞内核 goroutine
			}
		},
	})
	if err != nil {
		return exitf(ExitFail, "初始化客户端失败: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := cli.Resume(ctx); err != nil {
		cli.Close()
		if errors.Is(err, context.Canceled) {
			return exitf(ExitOK, "收到停止信号")
		}
		if isAuthError(err) {
			return exitf(ExitStop, "恢复登录状态失败: %s;请重新运行 zz client login", humanErr(err))
		}
		return exitf(ExitFail, "恢复连接失败: %s;由 systemd 自动重启(退出码 1)", humanErr(err))
	}
	logger.Info("已连接服务器", "server", trim(cfg.ServerAddr), "user", cli.User())

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		cli.Close()
		return exitf(ExitFail, "监听 IPC socket 失败: %v", err)
	}
	_ = os.Chmod(sockPath, 0o600)
	defer os.Remove(sockPath)

	d := &daemon{
		cfg: cfg, cli: cli, stateDir: stateDir,
		cfgPath: ConfigPath(stateDir), sockPath: sockPath,
		logger: logger, events: events, started: time.Now(),
	}
	go d.serve(ln)
	logger.Info("守护进程就绪", "ipc", sockPath)
	return d.run(ctx, ln)
}

// run 是主循环:事件 → 恢复/日志;定时刷新通道;信号 → 优雅退出。
func (d *daemon) run(ctx context.Context, ln net.Listener) error {
	secs := d.cfg.RefreshSecs
	if secs < 1 {
		secs = 1
	}
	ticker := time.NewTicker(time.Duration(secs) * time.Second)
	defer ticker.Stop()
	d.restoreEnabled()
	for {
		select {
		case ev := <-d.events:
			if err := d.handleEvent(ev); err != nil {
				return err
			}
		case <-ticker.C:
			d.cli.RefreshChannels()
		case <-ctx.Done():
			d.disconnectAll()
			d.cli.Close()
			d.logger.Info("收到停止信号,已优雅退出")
			return nil
		}
	}
}

// handleEvent 处理一条内核事件;返回非 nil 表示守护进程应当退出(带退出码)。
func (d *daemon) handleEvent(ev clientcore.Event) error {
	switch ev.Type {
	case clientcore.EventState:
		d.logger.Info("连接状态变化", "state", d.cli.State().String())
	case clientcore.EventChannels:
		// 通道列表变化(含重连后服务端重发):按记忆集补齐本地监听。
		d.restoreEnabled()
	case clientcore.EventChannel:
		d.logChannelChange(ev.Channel)
	case clientcore.EventToast:
		if ev.Code != 0 {
			d.logger.Warn("服务端提示", "msg", ev.Msg, "code", fmt.Sprintf("E%d", ev.Code))
		} else {
			d.logger.Warn("服务端提示", "msg", ev.Msg)
		}
	case clientcore.EventLogout:
		reason := ev.Msg
		if reason == "" {
			reason = d.cli.LogoutReason()
		}
		if reason == "" {
			reason = "原因未知"
		}
		d.disconnectAll()
		d.cli.Close()
		return exitf(ExitStop, "已退出登录: %s;请重新运行 zz client login", reason)
	}
	return nil
}

// logChannelChange 打印单通道状态变化(启用→本地地址,停用→提示)。
func (d *daemon) logChannelChange(id string) {
	for _, ch := range d.cli.Channels() {
		if ch.View.ChannelID != id {
			continue
		}
		switch {
		case ch.Listening:
			d.logger.Info("通道已启用", "name", ch.View.Name,
				"addr", fmt.Sprintf("127.0.0.1:%d", ch.LocalPort))
		case ch.Error != "":
			d.logger.Warn("通道不可用", "name", ch.View.Name, "err", ch.Error)
		default:
			d.logger.Info("通道已停用", "name", ch.View.Name)
		}
		return
	}
}

// restoreEnabled 恢复上次启用的通道:上次启用 ∩ 当前可见,AutoEnable 关闭时不恢复;
// 高危通道不特殊过滤(与 GUI 同语义)。不落盘——只有手动 enable/disable 才写配置。
func (d *daemon) restoreEnabled() {
	d.mu.Lock()
	auto := d.cfg.AutoEnable
	saved := append([]string(nil), d.cfg.EnabledChannels...)
	d.mu.Unlock()
	chans := d.cli.Channels()
	visible := make([]string, 0, len(chans))
	for _, ch := range chans {
		visible = append(visible, ch.View.ChannelID)
	}
	restored := clientconfig.RestoreSet(saved, visible, auto)
	for _, ch := range chans {
		if !restored[ch.View.ChannelID] || ch.Listening {
			continue
		}
		go func(id string) {
			if _, err := d.cli.ConnectChannel(id); err != nil {
				d.logger.Error("恢复启用失败", "channel", id, "err", humanErr(err))
			}
		}(ch.View.ChannelID)
	}
}

// markEnabled/markDisabled 更新记忆集并落盘(与 GUI persistEnabled 同语义)。
func (d *daemon) markEnabled(id string) { d.persistEnabled(id, true) }

func (d *daemon) markDisabled(id string) { d.persistEnabled(id, false) }

func (d *daemon) persistEnabled(id string, on bool) {
	d.mu.Lock()
	set := map[string]bool{}
	for _, x := range d.cfg.EnabledChannels {
		set[x] = true
	}
	if on {
		set[id] = true
	} else {
		delete(set, id)
	}
	d.cfg.EnabledChannels = clientconfig.SortedIDs(set)
	cfg := d.cfg
	d.mu.Unlock()
	if err := clientconfig.Save(d.cfgPath, cfg); err != nil {
		d.logger.Error("保存启用配置失败", "err", err)
	}
}

// disconnectAll 断开所有本地监听(尽力向服务端发 listen_ack=false),不动隧道。
func (d *daemon) disconnectAll() {
	for _, ch := range d.cli.Channels() {
		if ch.Listening {
			d.cli.DisconnectChannel(ch.View.ChannelID)
		}
	}
}

// snapshot 组装当前完整状态(IPC status 应答与 --json 输出共用)。
func (d *daemon) snapshot() StatusSnapshot {
	d.mu.Lock()
	cfg := d.cfg
	d.mu.Unlock()
	chans := d.cli.Channels()
	infos := make([]ChannelInfo, 0, len(chans))
	enabled := []string{}
	for _, ch := range chans {
		infos = append(infos, ChannelInfo{
			ChannelID:    ch.View.ChannelID,
			Name:         ch.View.Name,
			Cloud:        ch.View.Cloud,
			CloudDisplay: ch.View.CloudDisplay,
			Proto:        ch.View.Proto,
			HighRisk:     clientconfig.IsHighRisk(ch.View),
			Listening:    ch.Listening,
			LocalPort:    ch.LocalPort,
			Sessions:     ch.Sessions.Load(),
			BytesIn:      ch.BytesIn.Load(),
			BytesOut:     ch.BytesOut.Load(),
			Error:        ch.Error,
		})
		if ch.Listening {
			enabled = append(enabled, ch.View.ChannelID)
		}
	}
	attempt, next, reason := d.cli.ReconnectInfo()
	snap := StatusSnapshot{
		Running:          true,
		State:            stateText(d.cli.State()),
		User:             d.cli.User(),
		Server:           cfg.ServerAddr,
		AltServer:        cfg.AltServer,
		RTTms:            d.cli.RTT().Milliseconds(),
		ReconnectAttempt: attempt,
		LastReason:       reason,
		UptimeSec:        int64(time.Since(d.started).Seconds()),
		Enabled:          enabled,
		Channels:         infos,
	}
	if attempt > 0 && !next.IsZero() {
		if sec := int64(time.Until(next).Seconds()); sec > 0 {
			snap.NextRetrySec = sec
		}
	}
	return snap
}

func stateText(s clientcore.State) string {
	switch s {
	case clientcore.StateConnected:
		return "在线"
	case clientcore.StateConnecting:
		return "连接中"
	case clientcore.StateReconnecting:
		return "断线重连中(本地端口保持监听)"
	default:
		return "未连接"
	}
}

// ---- IPC 服务端 ----

// serve 接受 IPC 连接,一连接一请求。
func (d *daemon) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go d.handleConn(conn)
	}
}

func (d *daemon) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	var req ipcRequest
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&req); err != nil {
		_ = writeIPCResponse(conn, ipcResponse{Error: "IPC 请求格式错误: " + err.Error()})
		return
	}
	resp, logout := d.handleIPC(req)
	if err := writeIPCResponse(conn, resp); err != nil {
		return
	}
	// logout 先应答再执行:内核 Logout 会触发 EventLogout,主循环随之退出(78)。
	if logout {
		d.cli.Logout()
	}
}

// handleIPC 处理一条 IPC 请求;logout=true 表示应答写出后要执行登出。
func (d *daemon) handleIPC(req ipcRequest) (resp ipcResponse, logout bool) {
	switch req.Cmd {
	case "status":
		return okData(d.snapshot()), false
	case "channels":
		return okData(d.snapshot().Channels), false
	case "enable":
		return okData(d.ipcSetEnabled(req.Args, true)), false
	case "disable":
		return okData(d.ipcSetEnabled(req.Args, false)), false
	case "logout":
		return ipcResponse{OK: true}, true
	default:
		return ipcResponse{Error: fmt.Sprintf("未知 IPC 命令 %q", req.Cmd)}, false
	}
}

func okData(v any) ipcResponse {
	b, err := json.Marshal(v)
	if err != nil {
		return ipcResponse{Error: "序列化应答失败: " + err.Error()}
	}
	return ipcResponse{OK: true, Data: b}
}

// ipcSetEnabled 逐通道启用/停用并落盘;高危通道照常执行(结果里带 high_risk 标记,
// 由调用方打印警告——与 GUI「高危允许手动启用」同语义)。
func (d *daemon) ipcSetEnabled(ids []string, enable bool) []idResult {
	results := make([]idResult, 0, len(ids))
	for _, id := range ids {
		var view *clientcore.ChannelStatus
		for _, ch := range d.cli.Channels() {
			if ch.View.ChannelID == id {
				view = ch
				break
			}
		}
		if view == nil {
			results = append(results, idResult{ID: id, OK: false, Error: "无此通道或无授权"})
			continue
		}
		if enable {
			port, err := d.cli.ConnectChannel(id)
			if err != nil {
				results = append(results, idResult{ID: id, Name: view.View.Name, OK: false, Error: humanErr(err)})
				continue
			}
			d.markEnabled(id)
			results = append(results, idResult{
				ID: id, Name: view.View.Name, OK: true,
				HighRisk: clientconfig.IsHighRisk(view.View), Port: port,
			})
		} else {
			d.cli.DisconnectChannel(id)
			d.markDisabled(id)
			results = append(results, idResult{ID: id, Name: view.View.Name, OK: true})
		}
	}
	return results
}

func trim(s string) string { return strings.TrimSpace(s) }
