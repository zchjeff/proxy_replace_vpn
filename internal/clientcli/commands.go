//go:build !agent

package clientcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"zz/internal/buildinfo"
	"zz/internal/clientconfig"
	"zz/internal/clientcore"
	"zz/internal/transport"
	"zz/internal/updater"
)

// ---- setup ----

// Setup 实现 zz client setup:合并写入服务器地址/指纹/端口范围等配置。
// 只动传入的非空字段,已有配置(含记忆的启用通道)保留。
func Setup(stateDir string, server, pin, altServer string, portMin, portMax, refreshSecs int) error {
	cfg := loadConfig(stateDir)
	if server != "" {
		cfg.ServerAddr = server
	}
	if pin != "" {
		if _, err := transport.ParsePin(pin); err != nil {
			return fmt.Errorf("指纹格式不对: %w", err)
		}
		cfg.ServerPin = pin
	}
	if altServer != "" {
		cfg.AltServer = altServer
	}
	if portMin > 0 {
		cfg.PortMin = portMin
	}
	if portMax > 0 {
		cfg.PortMax = portMax
	}
	if refreshSecs > 0 {
		cfg.RefreshSecs = refreshSecs
	}
	if cfg.ServerAddr == "" || cfg.ServerPin == "" {
		return errors.New("--server 与 --pin 必填(指纹为 64 位十六进制,可向管理员索取)")
	}
	if cfg.PortMax < cfg.PortMin {
		return fmt.Errorf("端口范围不合法: %d > %d", cfg.PortMin, cfg.PortMax)
	}
	if err := clientconfig.Save(ConfigPath(stateDir), cfg); err != nil {
		return err
	}
	fmt.Printf("配置已写入 %s\n", ConfigPath(stateDir))
	fmt.Printf("  服务器: %s", cfg.ServerAddr)
	if cfg.AltServer != "" {
		fmt.Printf("(备用 %s)", cfg.AltServer)
	}
	fmt.Println()
	fmt.Printf("  本地端口范围: %d-%d,通道刷新: %ds\n", cfg.PortMin, cfg.PortMax, cfg.RefreshSecs)
	fmt.Println("下一步: zz client login")
	return nil
}

// ---- login ----

// Login 实现 zz client login:交互读取密码(免回显),登录成功后登记设备证书并落盘账号。
// server/pin 非空时覆盖并持久化(与 GUI 登录前写回配置同语义)。
func Login(stateDir, user, server, pin string) error {
	cfg := loadConfig(stateDir)
	if server != "" {
		cfg.ServerAddr = server
	}
	if pin != "" {
		if _, err := transport.ParsePin(pin); err != nil {
			return fmt.Errorf("指纹格式不对: %w", err)
		}
		cfg.ServerPin = pin
	}
	if cfg.ServerAddr == "" || cfg.ServerPin == "" {
		return exitf(ExitStop, "未配置服务器地址/指纹:请先运行 zz client setup --server <host:port> --pin <64位指纹>")
	}
	user = strings.TrimSpace(user)
	if user == "" {
		user = cfg.User
	}
	if user == "" {
		return errors.New("未指定账号:请用 -u <账号> 指定(或先 setup 时写入)")
	}
	password, err := readPassword("密码: ")
	if err != nil {
		return err
	}
	if password == "" {
		return errors.New("密码不能为空")
	}
	parsed, err := transport.ParsePin(cfg.ServerPin)
	if err != nil {
		return exitf(ExitStop, "服务器指纹不合法: %v;请重新运行 zz client setup 修正", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cli, err := clientcore.New(clientcore.Options{
		ServerAddr: cfg.ServerAddr,
		AltServer:  cfg.AltServer,
		ServerPin:  parsed,
		StateDir:   stateDir,
		PortMin:    cfg.PortMin,
		PortMax:    cfg.PortMax,
		Logger:     logger,
	})
	if err != nil {
		return err
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := cli.Login(ctx, user, password); err != nil {
		return fmt.Errorf("登录失败: %s", humanErr(err))
	}
	// 登录成功:记住账号(GUI 语义:RememberUser 默认开),供下次 -u 省略。
	cfg.User = user
	if err := clientconfig.Save(ConfigPath(stateDir), cfg); err != nil {
		return fmt.Errorf("登录成功但保存配置失败: %w", err)
	}
	fmt.Printf("登录成功: %s @ %s\n", user, cfg.ServerAddr)
	// 设备证书:best-effort(与 GUI 同语义——失败不影响登录,仅提示)。
	if err := cli.EnrollDevice(); err != nil {
		fmt.Printf("设备证书: 登记未完成(%s);不影响本次登录,下次 login 会重试\n", humanErr(err))
	} else {
		n, q := cli.CertInfo()
		fmt.Printf("设备证书: 已签发/已加载(账号已用 %d/%d)\n", n, q)
	}
	fmt.Println("下一步: zz client run(前台守护,建议用 systemd 常驻)")
	return nil
}

// ---- status ----

// Status 实现 zz client status:守护进程在跑走 IPC;否则输出离线快照(不发网络请求)。
func Status(stateDir string, asJSON bool) error {
	if data, err := ipcCall(stateDir, ipcRequest{Cmd: "status"}); err == nil {
		return renderStatus(data, asJSON)
	} else if !errors.Is(err, errDaemonNotRunning) {
		return err
	}
	// 离线快照:守护进程未运行。
	cfg := loadConfig(stateDir)
	snap := StatusSnapshot{
		Running:   false,
		State:     "未运行",
		User:      cfg.User,
		Server:    cfg.ServerAddr,
		AltServer: cfg.AltServer,
		Enabled:   []string{},
		Channels:  []ChannelInfo{},
	}
	if !hasLoginState(stateDir) {
		snap.User = ""
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return renderStatus(json.RawMessage(b), asJSON)
}

// renderStatus 渲染 status 输出:--json 原样,否则友好文本。
func renderStatus(data json.RawMessage, asJSON bool) error {
	if asJSON {
		fmt.Println(string(data))
		return nil
	}
	var snap StatusSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("解析状态快照失败: %w", err)
	}
	fmt.Printf("运行:     %s\n", boolText(snap.Running))
	fmt.Printf("状态:     %s\n", snap.State)
	if snap.User != "" {
		fmt.Printf("账号:     %s\n", snap.User)
	}
	if snap.Server != "" {
		fmt.Printf("服务器:   %s", snap.Server)
		if snap.AltServer != "" {
			fmt.Printf("(备用 %s)", snap.AltServer)
		}
		fmt.Println()
	}
	if snap.Running {
		fmt.Printf("时延:     %dms\n", snap.RTTms)
		fmt.Printf("运行时长: %s\n", fmtDuration(snap.UptimeSec))
		if snap.ReconnectAttempt > 0 {
			fmt.Printf("重连:     第 %d 次尝试", snap.ReconnectAttempt)
			if snap.NextRetrySec > 0 {
				fmt.Printf(",%ds 后重试", snap.NextRetrySec)
			}
			if snap.LastReason != "" {
				fmt.Printf("(%s)", snap.LastReason)
			}
			fmt.Println()
		}
		listening := 0
		for _, ch := range snap.Channels {
			if ch.Listening {
				listening++
			}
		}
		fmt.Printf("通道:     %d/%d 个启用(%s)\n", listening, len(snap.Channels), strings.Join(snap.Enabled, ", "))
	} else {
		fmt.Println("提示:     运行 zz client run 启动守护进程")
	}
	return nil
}

func boolText(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

func fmtDuration(sec int64) string {
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%dm%ds", sec/60, sec%60)
	}
	return fmt.Sprintf("%dh%dm", sec/3600, sec%3600/60)
}

// ---- channels ----

// ListChannels 实现 zz client channels:守护进程在跑走 IPC;否则一次性
// Resume → 拉通道列表 → 关闭(临时查询,不留常驻连接)。
func ListChannels(stateDir string, asJSON bool) error {
	if data, err := ipcCall(stateDir, ipcRequest{Cmd: "channels"}); err == nil {
		return renderChannels(data, asJSON)
	} else if !errors.Is(err, errDaemonNotRunning) {
		return err
	}
	cfg := loadConfig(stateDir)
	if cfg.ServerAddr == "" || cfg.ServerPin == "" {
		return exitf(ExitStop, "未配置服务器地址/指纹:请先运行 zz client setup")
	}
	if !hasLoginState(stateDir) {
		return exitf(ExitStop, "尚未登录:请先运行 zz client login")
	}
	pin, err := transport.ParsePin(cfg.ServerPin)
	if err != nil {
		return exitf(ExitStop, "服务器指纹不合法: %v;请重新运行 zz client setup 修正", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cli, err := clientcore.New(clientcore.Options{
		ServerAddr: cfg.ServerAddr,
		AltServer:  cfg.AltServer,
		ServerPin:  pin,
		StateDir:   stateDir,
		PortMin:    cfg.PortMin,
		PortMax:    cfg.PortMax,
		Logger:     logger,
	})
	if err != nil {
		return err
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := cli.Resume(ctx); err != nil {
		return exitf(ExitStop, "拉取通道列表失败: %s;请重新运行 zz client login", humanErr(err))
	}
	d := &daemon{cfg: cfg, cli: cli, stateDir: stateDir, cfgPath: ConfigPath(stateDir), logger: logger, started: time.Now(), events: make(chan clientcore.Event, 8)}
	snap := d.snapshot()
	snap.Running = false // 一次性查询,不是常驻守护
	b, err := json.Marshal(snap.Channels)
	if err != nil {
		return err
	}
	if err := renderChannels(json.RawMessage(b), asJSON); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "(守护进程未运行,以上为一次性查询;zz client run 可常驻并自动恢复启用)")
	return nil
}

// renderChannels 渲染通道列表:--json 原样,否则表格(名称/云/协议/高危/状态/本地地址/会话/流量)。
func renderChannels(data json.RawMessage, asJSON bool) error {
	if asJSON {
		fmt.Println(string(data))
		return nil
	}
	var chans []ChannelInfo
	if err := json.Unmarshal(data, &chans); err != nil {
		return fmt.Errorf("解析通道列表失败: %w", err)
	}
	if len(chans) == 0 {
		fmt.Println("暂无可用通道(请联系管理员分配)")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "通道ID\t名称\t云\t协议\t高危\t状态\t本地地址\t会话\t流量↓/↑")
	for _, ch := range chans {
		risk := "否"
		if ch.HighRisk {
			risk = "是(SSH/跳板)"
		}
		state := "已启用"
		addr := fmt.Sprintf("127.0.0.1:%d", ch.LocalPort)
		if !ch.Listening {
			state, addr = "未启用", "-"
		}
		if ch.Error != "" {
			state = "异常: " + ch.Error
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s/%s\n",
			ch.ChannelID, ch.Name, cloudName(ch), ch.Proto, risk, state, addr,
			ch.Sessions, humanBytes(ch.BytesIn), humanBytes(ch.BytesOut))
	}
	return w.Flush()
}

func cloudName(ch ChannelInfo) string {
	if ch.CloudDisplay != "" {
		return ch.CloudDisplay
	}
	return ch.Cloud
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fG", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fK", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

// ---- enable / disable ----

// Enable 实现 zz client enable:守护进程在跑走 IPC 实时生效;否则只更新记忆集,
// 下次 run 时恢复。高危通道照常启用但打印警告(与 GUI 手动启用同语义)。
func Enable(stateDir string, ids []string) error {
	return setEnabled(stateDir, ids, true)
}

// Disable 实现 zz client disable:守护进程在跑走 IPC 实时停用;否则只更新记忆集。
func Disable(stateDir string, ids []string) error {
	return setEnabled(stateDir, ids, false)
}

func setEnabled(stateDir string, ids []string, enable bool) error {
	if len(ids) == 0 {
		return errors.New("请指定通道 ID(见 zz client channels)")
	}
	cmd := "enable"
	if !enable {
		cmd = "disable"
	}
	if data, err := ipcCall(stateDir, ipcRequest{Cmd: cmd, Args: ids}); err == nil {
		var results []idResult
		if err := json.Unmarshal(data, &results); err != nil {
			return fmt.Errorf("解析应答失败: %w", err)
		}
		failed := 0
		for _, r := range results {
			switch {
			case !r.OK:
				failed++
				fmt.Printf("✗ %s(%s): %s\n", r.ID, r.Name, r.Error)
			case r.HighRisk:
				fmt.Printf("⚠ %s(%s)已启用: 127.0.0.1:%d —— 高危通道(SSH/跳板),请确认是本人操作\n", r.ID, r.Name, r.Port)
			case r.Port > 0:
				fmt.Printf("✓ %s(%s)已启用: 127.0.0.1:%d\n", r.ID, r.Name, r.Port)
			default:
				fmt.Printf("✓ %s(%s)已停用\n", r.ID, r.Name)
			}
		}
		if failed > 0 {
			return fmt.Errorf("%d 个通道操作失败", failed)
		}
		return nil
	} else if !errors.Is(err, errDaemonNotRunning) {
		return err
	}
	// 守护进程未运行:只改记忆集(无法实时生效,也无法校验通道是否存在)。
	cfg := loadConfig(stateDir)
	set := map[string]bool{}
	for _, x := range cfg.EnabledChannels {
		set[x] = true
	}
	for _, id := range ids {
		if enable {
			set[id] = true
		} else {
			delete(set, id)
		}
	}
	cfg.EnabledChannels = clientconfig.SortedIDs(set)
	if err := clientconfig.Save(ConfigPath(stateDir), cfg); err != nil {
		return err
	}
	word := "启用"
	if !enable {
		word = "停用"
	}
	fmt.Printf("守护进程未运行:已记住 %s %s,下次 zz client run 时生效(未校验通道是否存在)\n", strings.Join(ids, ", "), word)
	return nil
}

// ---- logout ----

// Logout 实现 zz client logout:守护进程在跑走 IPC(断开全部通道并登出,进程自行退出);
// 否则离线清理——删 state.json 令牌、清空记住的账号;设备证书保留,重新登录可复用。
func Logout(stateDir string) error {
	if daemonRunning(stateDir) {
		if _, err := ipcCall(stateDir, ipcRequest{Cmd: "logout"}); err != nil {
			return err
		}
		fmt.Println("已通知运行中的客户端退出登录(本地监听全部断开)")
		return nil
	}
	cfg := loadConfig(stateDir)
	if err := os.Remove(StatePath(stateDir)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除登录状态失败: %w", err)
	}
	cfg.User = ""
	if err := clientconfig.Save(ConfigPath(stateDir), cfg); err != nil {
		return err
	}
	fmt.Println("已退出登录(令牌已清除;设备证书保留,重新 login 无需重新登记)")
	return nil
}

// ---- update ----

// Update 实现 zz client update check|download:只检查与下载(sha256 校验),
// 不自动执行安装命令——下载完成后打印对应平台的手动安装命令。
func Update(stateDir, action, outDir string) error {
	cfg := loadConfig(stateDir)
	src, err := clientconfig.UpdateSourceFromConfig(cfg)
	if err != nil {
		return err
	}
	hc := &http.Client{Timeout: 20 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	switch action {
	case "check":
		res, err := updater.CheckSource(ctx, hc, src, "stable", buildinfo.Version, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return fmt.Errorf("检查更新失败: %w", err)
		}
		if !res.Available {
			fmt.Printf("已是最新版本(%s)\n", res.Current)
			return nil
		}
		fmt.Printf("当前版本: %s\n", res.Current)
		fmt.Printf("最新版本: %s\n", res.Latest)
		if res.Notes != "" {
			fmt.Printf("更新说明: %s\n", res.Notes)
		}
		fmt.Println("下载安装: zz client update download")
		return nil
	case "download":
		res, err := updater.CheckSource(ctx, hc, src, "stable", buildinfo.Version, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return fmt.Errorf("检查更新失败: %w", err)
		}
		if !res.Available {
			fmt.Printf("已是最新版本(%s),无需下载\n", res.Current)
			return nil
		}
		if res.File.Name == "" {
			return fmt.Errorf("更新清单未提供本平台(%s/%s)安装包", runtime.GOOS, runtime.GOARCH)
		}
		dest := outDir
		if dest == "" {
			dest = stateDir
		}
		fmt.Printf("下载 %s(%s)…\n", res.File.Name, humanBytes(res.File.Size))
		path, err := updater.DownloadSource(ctx, hc, src, res.File, dest)
		if err != nil {
			return fmt.Errorf("下载失败: %w", err)
		}
		fmt.Printf("下载完成: %s(sha256 已校验)\n", path)
		fmt.Println("请手动执行以下命令完成安装:")
		fmt.Println("  " + installHint(path, res.File.Kind))
		return nil
	default:
		return fmt.Errorf("未知动作 %q:应为 check 或 download", action)
	}
}

// installHint 按安装包类型给出手动安装命令。
func installHint(path, kind string) string {
	switch kind {
	case "deb":
		return "sudo dpkg -i " + path + "   # 或: sudo apt install " + path
	case "rpm":
		return "sudo rpm -Uvh " + path
	case "appimage":
		return "chmod +x " + path + " && " + path
	default:
		return "请按平台手动安装: " + path
	}
}
