//go:build !agent

package clientcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"zz/internal/clientconfig"
	"zz/internal/clientcore"
	"zz/internal/proto"
	"zz/internal/transport"
)

// fakeClient 实现 Client 接口,模拟内核行为(不发网络)。
type fakeClient struct {
	mu           sync.Mutex
	state        clientcore.State
	user         string
	views        []proto.ChannelView
	connected    map[string]int // channelID → 本地端口
	connectErr   map[string]error
	logoutReason string
	loggedOut    bool
	closed       bool
	rtt          time.Duration
}

func newFakeClient(views ...proto.ChannelView) *fakeClient {
	return &fakeClient{
		state:      clientcore.StateConnected,
		user:       "alice",
		views:      views,
		connected:  map[string]int{},
		connectErr: map[string]error{},
	}
}

func (f *fakeClient) Login(ctx context.Context, user, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if password == "bad" {
		return &proto.Error{Code: proto.E1001, Msg: "账号或密码错误"}
	}
	f.user = user
	f.state = clientcore.StateConnected
	return nil
}

func (f *fakeClient) Resume(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = clientcore.StateConnected
	return nil
}

func (f *fakeClient) EnrollDevice() error { return nil }

func (f *fakeClient) Logout() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loggedOut = true
	f.state = clientcore.StateDisconnected
	f.connected = map[string]int{}
}

func (f *fakeClient) LogoutReason() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logoutReason
}

func (f *fakeClient) State() clientcore.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *fakeClient) User() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.user
}

func (f *fakeClient) RTT() time.Duration { return 23 * time.Millisecond }

func (f *fakeClient) ReconnectInfo() (int, time.Time, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state == clientcore.StateReconnecting {
		return 2, time.Now().Add(10 * time.Second), f.logoutReason
	}
	return 0, time.Time{}, ""
}

func (f *fakeClient) Channels() []*clientcore.ChannelStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*clientcore.ChannelStatus, 0, len(f.views))
	for i, v := range f.views {
		port := f.connected[v.ChannelID]
		out = append(out, &clientcore.ChannelStatus{
			View:      f.views[i],
			LocalPort: port,
			Listening: port != 0,
		})
	}
	return out
}

func (f *fakeClient) RefreshChannels() {}

func (f *fakeClient) ConnectChannel(id string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.connectErr[id]; ok {
		return 0, err
	}
	port := 13000 + len(f.connected)
	f.connected[id] = port
	return port, nil
}

func (f *fakeClient) DisconnectChannel(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.connected, id)
}

func (f *fakeClient) CertInfo() (int, int) { return 1, 3 }

func (f *fakeClient) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
}

func (f *fakeClient) isListening(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.connected[id]
	return ok
}

// ---- 基础工具 ----

func testViews() []proto.ChannelView {
	return []proto.ChannelView{
		{Name: "订单库", ChannelID: "ch-a-01", Cloud: "a", CloudDisplay: "生产云-a", Proto: "tcp"},
		{Name: "跳板机-jump", ChannelID: "ch-a-02", Cloud: "a", CloudDisplay: "生产云-a", Proto: "tcp"},
		{Name: "缓存", ChannelID: "ch-b-01", Cloud: "b", CloudDisplay: "测试云-b", Proto: "udp"},
	}
}

func testDaemon(t *testing.T, cfg clientconfig.ClientConfig, cli Client) (*daemon, string) {
	t.Helper()
	dir := t.TempDir()
	if cfg.ServerAddr == "" {
		cfg.ServerAddr = "10.0.0.8:7000"
	}
	if cli == nil {
		cli = newFakeClient(testViews()...)
	}
	d := &daemon{
		cfg: cfg, cli: cli, stateDir: dir,
		cfgPath: ConfigPath(dir), sockPath: SocketPath(dir),
		logger: slog.New(slog.NewTextHandler(os.Stderr, nil)),
		events: make(chan clientcore.Event, 8), started: time.Now(),
	}
	return d, dir
}

// poll 等待异步动作(恢复启用的 go ConnectChannel)完成。
func poll(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

// ---- 基础行为 ----

func TestExitErrorCarriesCode(t *testing.T) {
	err := exitf(ExitStop, "尚未登录:请先运行 zz client login")
	var ec *ExitError
	if !errors.As(err, &ec) || ec.Code != ExitStop {
		t.Fatalf("ExitError 应携带退出码 78: %v", err)
	}
	if !strings.Contains(err.Error(), "尚未登录") {
		t.Fatalf("错误信息不完整: %v", err)
	}
}

func TestResolveStateDir(t *testing.T) {
	// 显式 flag 优先。
	if got := ResolveStateDir("/tmp/x"); got != "/tmp/x" {
		t.Fatalf("flag 应优先: %s", got)
	}
	// 环境变量次之。
	t.Setenv("ZZ_STATE_DIR", "/tmp/env")
	if got := ResolveStateDir(""); got != "/tmp/env" {
		t.Fatalf("ZZ_STATE_DIR 应生效: %s", got)
	}
	// 默认 ~/.config/zz-cli(与 GUI 的 zz 目录互不干扰)。
	t.Setenv("ZZ_STATE_DIR", "")
	got := ResolveStateDir("")
	if !strings.HasSuffix(filepath.ToSlash(got), "zz-cli") {
		t.Fatalf("默认应为 zz-cli 目录: %s", got)
	}
}

func TestHumanErrAndIsAuthError(t *testing.T) {
	// E1003 → 登录状态已过期提示 + 码。
	got := humanErr(&proto.Error{Code: proto.E1003, Msg: "token 过期"})
	if !strings.Contains(got, "E1003") || !strings.Contains(got, "重新") {
		t.Fatalf("E1003 翻译不符合预期: %s", got)
	}
	// 普通错误原样返回。
	if got := humanErr(errors.New("dial tcp: timeout")); got != "dial tcp: timeout" {
		t.Fatalf("普通错误应原样返回: %s", got)
	}
	// 认证类错误(E1xxx)→ 需人工干预;授权类(E2xxx)→ 可重试。
	if !isAuthError(&proto.Error{Code: proto.E1003, Msg: ""}) {
		t.Fatal("E1003 应判定为认证错误")
	}
	if isAuthError(&proto.Error{Code: proto.E2001, Msg: ""}) {
		t.Fatal("E2001 不应判定为认证错误")
	}
	if !isAuthError(errors.New("clientcore: 无保存的登录状态")) {
		t.Fatal("无登录状态应判定为认证错误")
	}
}

// ---- setup ----

func TestSetupMergeKeepsEnabled(t *testing.T) {
	dir := t.TempDir()
	// 先落一份带记忆通道的旧配置。
	old := clientconfig.DefaultConfig()
	old.ServerAddr = "10.0.0.8:7000"
	old.ServerPin = strings.Repeat("ab", 32)
	old.EnabledChannels = []string{"ch-a-01"}
	if err := clientconfig.Save(ConfigPath(dir), old); err != nil {
		t.Fatal(err)
	}
	// setup 只改传入字段。
	if err := Setup(dir, "10.0.0.9:7000", strings.Repeat("cd", 32), "", 13100, 13200, 30); err != nil {
		t.Fatal(err)
	}
	cfg := clientconfig.Load(ConfigPath(dir))
	if cfg.ServerAddr != "10.0.0.9:7000" || cfg.ServerPin != strings.Repeat("cd", 32) {
		t.Fatalf("setup 未生效: %+v", cfg)
	}
	if cfg.PortMin != 13100 || cfg.PortMax != 13200 || cfg.RefreshSecs != 30 {
		t.Fatalf("端口/刷新未生效: %+v", cfg)
	}
	if len(cfg.EnabledChannels) != 1 || cfg.EnabledChannels[0] != "ch-a-01" {
		t.Fatalf("记忆的启用通道不应被 setup 覆盖: %v", cfg.EnabledChannels)
	}
	// 非法指纹拒绝。
	if err := Setup(dir, "", "not-hex", "", 0, 0, 0); err == nil {
		t.Fatal("非法指纹应报错")
	}
	// 缺必填项拒绝(用干净目录,避免沿用上一段 setup 的落盘值)。
	if err := Setup(t.TempDir(), "", "", "", 0, 0, 0); err == nil {
		t.Fatal("缺 --server/--pin 应报错")
	}
}

// ---- daemon 恢复启用语义(与 GUI 同源) ----

func TestDaemonRestoreEnabled(t *testing.T) {
	cfg := clientconfig.DefaultConfig()
	cfg.EnabledChannels = []string{"ch-a-01", "ch-b-01", "ch-gone"} // ch-gone 已不可见
	d, _ := testDaemon(t, cfg, nil)
	// 先落盘基线:恢复动作之后文件必须保持原样。
	if err := clientconfig.Save(d.cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	d.restoreEnabled()
	// 上次启用 ∩ 当前可见 → ch-a-01 与 ch-b-01;ch-a-02(高危但不在记忆集)不启用。
	poll(t, 2*time.Second, func() bool {
		return d.cli.(*fakeClient).isListening("ch-a-01") && d.cli.(*fakeClient).isListening("ch-b-01")
	})
	if d.cli.(*fakeClient).isListening("ch-a-02") {
		t.Fatal("不在记忆集的通道不应被恢复启用")
	}
	// 恢复不落盘:配置文件保持基线原样。
	if got := clientconfig.Load(d.cfgPath).EnabledChannels; len(got) != 3 {
		t.Fatalf("恢复启用不应写配置: %v", got)
	}
}

func TestDaemonRestoreAutoEnableOff(t *testing.T) {
	cfg := clientconfig.DefaultConfig()
	cfg.AutoEnable = false
	cfg.EnabledChannels = []string{"ch-a-01"}
	d, _ := testDaemon(t, cfg, nil)
	d.restoreEnabled()
	time.Sleep(50 * time.Millisecond)
	if d.cli.(*fakeClient).isListening("ch-a-01") {
		t.Fatal("AutoEnable 关闭时不应恢复任何通道")
	}
}

func TestDaemonRestoreKeepsHighRisk(t *testing.T) {
	// 高危通道(名称含 ssh/jump)在记忆集里就恢复——与 GUI「恢复不过滤高危」同语义。
	cfg := clientconfig.DefaultConfig()
	cfg.EnabledChannels = []string{"ch-a-02"} // 跳板机
	d, _ := testDaemon(t, cfg, nil)
	d.restoreEnabled()
	poll(t, 2*time.Second, func() bool { return d.cli.(*fakeClient).isListening("ch-a-02") })
}

// ---- daemon 事件处理 ----

func TestDaemonEventLogoutExits78(t *testing.T) {
	d, _ := testDaemon(t, clientconfig.DefaultConfig(), nil)
	fc := d.cli.(*fakeClient)
	fc.ConnectChannel("ch-a-01")
	err := d.handleEvent(clientcore.Event{Type: clientcore.EventLogout, Msg: "账号被禁用"})
	var ec *ExitError
	if !errors.As(err, &ec) || ec.Code != ExitStop {
		t.Fatalf("强制登出应返回退出码 78: %v", err)
	}
	if !strings.Contains(err.Error(), "账号被禁用") {
		t.Fatalf("退出原因应保留: %v", err)
	}
	if fc.isListening("ch-a-01") {
		t.Fatal("登出后应断开所有本地监听")
	}
	if !fc.closed {
		t.Fatal("登出后应关闭客户端")
	}
}

func TestDaemonEventChannelLogsListening(t *testing.T) {
	d, _ := testDaemon(t, clientconfig.DefaultConfig(), nil)
	d.handleEvent(clientcore.Event{Type: clientcore.EventChannels}) // 不应panic
	d.handleEvent(clientcore.Event{Type: clientcore.EventState})
	d.handleEvent(clientcore.Event{Type: clientcore.EventToast, Msg: "提示", Code: 2001})
}

// ---- IPC 协议 ----

func TestIPCRoundTrip(t *testing.T) {
	cfg := clientconfig.DefaultConfig()
	cfg.EnabledChannels = []string{"ch-a-01"}
	d, dir := testDaemon(t, cfg, nil)

	ln, err := net.Listen("unix", SocketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go d.serve(ln)

	// status:快照字段完整。
	data, err := ipcCall(dir, ipcRequest{Cmd: "status"})
	if err != nil {
		t.Fatal(err)
	}
	var snap StatusSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatal(err)
	}
	if !snap.Running || snap.User != "alice" || snap.State != "在线" || snap.RTTms != 23 {
		t.Fatalf("status 快照不符合预期: %+v", snap)
	}
	if len(snap.Channels) != 3 {
		t.Fatalf("应有 3 个通道: %d", len(snap.Channels))
	}
	if !snap.Channels[1].HighRisk { // ch-a-02 跳板机
		t.Fatal("ch-a-02 应标记高危")
	}

	// channels:数组。
	data, err = ipcCall(dir, ipcRequest{Cmd: "channels"})
	if err != nil {
		t.Fatal(err)
	}
	var chans []ChannelInfo
	if err := json.Unmarshal(data, &chans); err != nil {
		t.Fatal(err)
	}
	if len(chans) != 3 || chans[0].ChannelID != "ch-a-01" {
		t.Fatalf("channels 应答不符合预期: %+v", chans)
	}

	// enable:成功 + 高危标记 + 失败项 + 落盘。
	data, err = ipcCall(dir, ipcRequest{Cmd: "enable", Args: []string{"ch-a-02", "ch-nope"}})
	if err != nil {
		t.Fatal(err)
	}
	var results []idResult
	if err := json.Unmarshal(data, &results); err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || !results[0].OK || !results[0].HighRisk || results[0].Port == 0 {
		t.Fatalf("enable 应答不符合预期: %+v", results)
	}
	if results[1].OK || results[1].Error == "" {
		t.Fatalf("不存在的通道应失败: %+v", results)
	}
	saved := clientconfig.Load(ConfigPath(dir)).EnabledChannels
	if len(saved) != 2 { // ch-a-01(记忆)+ ch-a-02(新启用)
		t.Fatalf("enable 后记忆集应包含两个通道: %v", saved)
	}

	// disable:实时停用 + 移出记忆集。
	if _, err := ipcCall(dir, ipcRequest{Cmd: "disable", Args: []string{"ch-a-01"}}); err != nil {
		t.Fatal(err)
	}
	if d.cli.(*fakeClient).isListening("ch-a-01") {
		t.Fatal("disable 后应实时停用")
	}
	saved = clientconfig.Load(ConfigPath(dir)).EnabledChannels
	if len(saved) != 1 || saved[0] != "ch-a-02" {
		t.Fatalf("disable 后记忆集不符合预期: %v", saved)
	}

	// logout:先应答、后登出。
	if _, err := ipcCall(dir, ipcRequest{Cmd: "logout"}); err != nil {
		t.Fatal(err)
	}
	poll(t, 2*time.Second, func() bool { return d.cli.(*fakeClient).loggedOut })

	// 未知命令。
	if _, err := ipcCall(dir, ipcRequest{Cmd: "bogus"}); err == nil {
		t.Fatal("未知 IPC 命令应报错")
	}
}

func TestEnsureSocketFree(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "s.sock")
	// 死 socket:连不上但文件存在 → 删除重绑。
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureSocketFree(sock); err != nil {
		t.Fatalf("残留 socket 应被清理: %v", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatal("残留 socket 应已删除")
	}
	// 活 socket:已有实例 → 报错。
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := ensureSocketFree(sock); err == nil {
		t.Fatal("socket 被占用时应报错")
	}
}

// ---- 离线路径(daemon 未运行) ----

func TestSetEnabledOffline(t *testing.T) {
	d, dir := testDaemon(t, clientconfig.DefaultConfig(), nil)
	_ = d
	// 不启动 IPC 服务 → 走离线:只改记忆集。
	if err := setEnabled(dir, []string{"ch-a-01", "ch-b-01"}, true); err != nil {
		t.Fatal(err)
	}
	cfg := clientconfig.Load(ConfigPath(dir))
	if len(cfg.EnabledChannels) != 2 {
		t.Fatalf("离线 enable 应写入记忆集: %v", cfg.EnabledChannels)
	}
	if err := setEnabled(dir, []string{"ch-a-01"}, false); err != nil {
		t.Fatal(err)
	}
	cfg = clientconfig.Load(ConfigPath(dir))
	if len(cfg.EnabledChannels) != 1 || cfg.EnabledChannels[0] != "ch-b-01" {
		t.Fatalf("离线 disable 应移出记忆集: %v", cfg.EnabledChannels)
	}
	if err := setEnabled(dir, nil, true); err == nil {
		t.Fatal("空 ID 列表应报错")
	}
}

func TestLogoutOffline(t *testing.T) {
	_, dir := testDaemon(t, clientconfig.DefaultConfig(), nil)
	// 模拟已登录状态:state.json + 记住的账号。
	if err := clientconfig.Save(ConfigPath(dir), func() clientconfig.ClientConfig {
		c := clientconfig.DefaultConfig()
		c.User = "alice"
		return c
	}()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StatePath(dir), []byte(`{"access":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(dir, "device.crt")
	if err := os.WriteFile(cert, []byte("pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Logout(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(StatePath(dir)); !os.IsNotExist(err) {
		t.Fatal("state.json 应被删除")
	}
	if cfg := clientconfig.Load(ConfigPath(dir)); cfg.User != "" {
		t.Fatal("记住的账号应清空")
	}
	if _, err := os.Stat(cert); err != nil {
		t.Fatal("设备证书应保留")
	}
}

func TestStatusOffline(t *testing.T) {
	dir := t.TempDir()
	cfg := clientconfig.DefaultConfig()
	cfg.ServerAddr = "10.0.0.8:7000"
	cfg.User = "alice"
	if err := clientconfig.Save(ConfigPath(dir), cfg); err != nil {
		t.Fatal(err)
	}
	// 文本与 JSON 两种输出都不应报错(daemon 未运行 → 离线快照)。
	if err := Status(dir, false); err != nil {
		t.Fatal(err)
	}
	if err := Status(dir, true); err != nil {
		t.Fatal(err)
	}
}

// ---- update ----

func TestInstallHint(t *testing.T) {
	cases := map[string]string{
		"deb":      "dpkg -i",
		"rpm":      "rpm -Uvh",
		"appimage": "chmod +x",
		"dmg":      "请按平台手动安装",
	}
	for kind, want := range cases {
		got := installHint("/tmp/x."+kind, kind)
		if !strings.Contains(got, want) {
			t.Fatalf("kind=%s 应包含 %q: %s", kind, want, got)
		}
	}
}

// ---- login(密码与错误路径,不碰网络) ----

func TestLoginValidatesInputs(t *testing.T) {
	dir := t.TempDir()
	// 未配置服务器 → 78。
	err := Login(dir, "alice", "", "")
	var ec *ExitError
	if !errors.As(err, &ec) || ec.Code != ExitStop {
		t.Fatalf("未配置应返回 78: %v", err)
	}
	// 配置了服务器但密码为空 → 报错(从空 stdin 读)。
	if err := Setup(dir, "10.0.0.8:7000", strings.Repeat("ab", 32), "", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := Login(dir, "alice", "", ""); err == nil {
		t.Fatal("空密码应报错")
	}
}

// ---- RunDaemon 前置校验(不碰网络的部分) ----

func TestRunDaemonPreflight(t *testing.T) {
	dir := t.TempDir()
	// 未配置 → 78。
	err := RunDaemon(dir)
	var ec *ExitError
	if !errors.As(err, &ec) || ec.Code != ExitStop {
		t.Fatalf("未配置应返回 78: %v", err)
	}
	// 配置了但未登录 → 78。
	if err := Setup(dir, "10.0.0.8:7000", strings.Repeat("ab", 32), "", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	err = RunDaemon(dir)
	if !errors.As(err, &ec) || ec.Code != ExitStop {
		t.Fatalf("未登录应返回 78: %v", err)
	}
	if !strings.Contains(err.Error(), "login") {
		t.Fatalf("错误应提示 login: %v", err)
	}
	// 指纹不合法 → 78。
	cfg := clientconfig.DefaultConfig()
	cfg.ServerAddr = "10.0.0.8:7000"
	cfg.ServerPin = "zz"
	if err := clientconfig.Save(ConfigPath(dir), cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StatePath(dir), []byte(`{"access":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err = RunDaemon(dir)
	if !errors.As(err, &ec) || ec.Code != ExitStop {
		t.Fatalf("指纹不合法应返回 78: %v", err)
	}
}

// 确认 GUI 与 CLI 共享的更新源解析在 clientconfig 侧可用(防误删)。
func TestUpdateSourceFromConfig(t *testing.T) {
	cfg := clientconfig.DefaultConfig()
	cfg.UpdateGitHubRepo = "o/r"
	cfg.UpdateURL = ""
	src, err := clientconfig.UpdateSourceFromConfig(cfg)
	if err != nil || src.GitHub == nil || src.GitHub.Owner != "o" || src.GitHub.Repo != "r" {
		t.Fatalf("UpdateSourceFromConfig 不符合预期: %+v err=%v", src, err)
	}
	if _, err := transport.ParsePin(strings.Repeat("ab", 32)); err != nil {
		t.Fatal(err)
	}
	_ = fmt.Sprint("")
}
