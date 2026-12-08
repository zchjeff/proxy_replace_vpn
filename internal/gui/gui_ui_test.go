//go:build cgo

// GUI 自动化 UI 测试:用 Fyne 自带的 test driver 在内存里真实构建 C1–C8
// 界面(离屏、不需要显示器),用假客户端内核驱动登录、通道卡、通道详情、
// 设置、诊断与强制下线流程。生产实现仍走 clientcore,测试不碰网络。
package gui

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"zz/internal/clientconfig"
	"zz/internal/clientcore"
	"zz/internal/proto"
	"zz/internal/transport"
)

// ---- 假客户端内核 ----

// fakeClient 实现 clientAPI,记录调用并模拟状态变化。
type fakeClient struct {
	mu sync.Mutex

	state clientcore.State
	user  string
	chans map[string]*clientcore.ChannelStatus

	loginErr    error
	loginCalls  int
	loginUser   string
	loginPass   string
	enrollCalls int
	enrollErr   error
	reissued    []string
	changeCalls [][2]string
	changeErr   error
	logoutCalls int
	logoutDone  bool

	retryCalls      int
	refreshCalls    int
	connectCalls    []string
	disconnectCalls []string
	mutateOnConnect bool
	nextPort        int

	portRanges  [][2]int
	serverCalls [][2]string
	certCount   int
	certQuota   int
	rtt         time.Duration

	reconnAttempt int
	reconnNext    time.Time
	reconnReason  string
	logoutReason  string
	closed        int
}

func newFakeClient(chans ...*clientcore.ChannelStatus) *fakeClient {
	f := &fakeClient{
		state:     clientcore.StateDisconnected,
		chans:     map[string]*clientcore.ChannelStatus{},
		certQuota: 2,
		nextPort:  13300,
	}
	for _, ch := range chans {
		f.chans[ch.View.ChannelID] = ch
	}
	return f
}

func newChannel(id, name, cloud, display, protoName string) *clientcore.ChannelStatus {
	return &clientcore.ChannelStatus{View: proto.ChannelView{
		ChannelID: id, Name: name, Cloud: cloud, CloudDisplay: display, Proto: protoName,
	}}
}

func (f *fakeClient) Login(_ context.Context, user, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loginCalls++
	f.loginUser, f.loginPass = user, password
	if f.loginErr != nil {
		return f.loginErr
	}
	f.user = user
	f.state = clientcore.StateConnected
	return nil
}

func (f *fakeClient) EnrollDevice() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enrollCalls++
	return f.enrollErr
}

func (f *fakeClient) ReissueDevice(password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if password == "" {
		return errors.New("fake: 需要密码")
	}
	f.reissued = append(f.reissued, password)
	return nil
}

func (f *fakeClient) ChangePassword(oldPassword, newPassword string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changeCalls = append(f.changeCalls, [2]string{oldPassword, newPassword})
	return f.changeErr
}

func (f *fakeClient) Logout() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logoutCalls++
	f.logoutDone = true
	f.state = clientcore.StateDisconnected
}

func (f *fakeClient) LogoutReason() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logoutReason
}

func (f *fakeClient) RetryNow() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retryCalls++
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

func (f *fakeClient) RTT() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rtt
}

func (f *fakeClient) ReconnectInfo() (int, time.Time, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reconnAttempt, f.reconnNext, f.reconnReason
}

func (f *fakeClient) Channels() []*clientcore.ChannelStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*clientcore.ChannelStatus, 0, len(f.chans))
	for _, ch := range f.chans {
		out = append(out, ch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].View.ChannelID < out[j].View.ChannelID })
	return out
}

func (f *fakeClient) RefreshChannels() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshCalls++
}

func (f *fakeClient) ConnectChannel(id string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connectCalls = append(f.connectCalls, id)
	ch := f.chans[id]
	if ch == nil {
		return 0, fmt.Errorf("fake: 未知通道 %s", id)
	}
	if f.mutateOnConnect {
		ch.LocalPort = f.nextPort
		f.nextPort++
		ch.Listening = true
	}
	return ch.LocalPort, nil
}

func (f *fakeClient) DisconnectChannel(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconnectCalls = append(f.disconnectCalls, id)
	if ch := f.chans[id]; ch != nil {
		ch.Listening = false
	}
}

func (f *fakeClient) SetPortRange(min, max int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.portRanges = append(f.portRanges, [2]int{min, max})
}

func (f *fakeClient) SetServers(primary, alt string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serverCalls = append(f.serverCalls, [2]string{primary, alt})
}

func (f *fakeClient) CertInfo() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.certCount, f.certQuota
}

func (f *fakeClient) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
}

// ---- 测试环境 ----

func newTestGUI(t *testing.T, fc *fakeClient) *gui {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ZZ_STATE_DIR", dir)

	oldAuto := autoStartFn
	autoStartFn = func(bool) error { return nil }
	t.Cleanup(func() { autoStartFn = oldAuto })

	// 自动检查更新会打真实网络;UI 测试统一置空,需要时单独替换。
	oldAutoCheck := autoCheckUpdateFn
	autoCheckUpdateFn = func(*gui) {}
	t.Cleanup(func() { autoCheckUpdateFn = oldAutoCheck })

	a := test.NewApp()
	g := &gui{
		app: a, cfg: clientconfig.DefaultConfig(), diag: newDiagLog(), client: fc,
		cardViews: map[string]*cardView{}, cloudBox: map[string]*fyne.Container{},
		enabled: map[string]bool{}, freq: map[string]int{},
	}
	g.cfg.ServerAddr = "10.0.0.8:8443"
	g.cfg.ServerPin = strings.Repeat("ab", 32)
	g.cfg.User = "alice"
	g.cfg.AutoEnable = false
	t.Cleanup(func() {
		g.mu.Lock()
		g.epoch++
		g.mu.Unlock()
	})
	return g
}

// walkObjects 深度遍历控件树(容器 + 控件渲染器),覆盖对话框弹层。
func walkObjects(root fyne.CanvasObject) []fyne.CanvasObject {
	var out []fyne.CanvasObject
	seen := map[fyne.CanvasObject]bool{}
	var walk func(fyne.CanvasObject)
	walk = func(o fyne.CanvasObject) {
		if o == nil || seen[o] {
			return
		}
		seen[o] = true
		out = append(out, o)
		switch v := o.(type) {
		case *fyne.Container:
			for _, child := range v.Objects {
				walk(child)
			}
		case fyne.Widget:
			for _, child := range test.WidgetRenderer(v).Objects() {
				walk(child)
			}
		}
	}
	walk(root)
	return out
}

// findForms 返回控件树里的全部表单。设置页已改为左导航 + 右侧多个分区表单,
// 因此按标签取输入框时必须遍历所有表单,而不是只看第一个。
func findForms(root fyne.CanvasObject) []*widget.Form {
	var out []*widget.Form
	for _, o := range walkObjects(root) {
		if f, ok := o.(*widget.Form); ok {
			out = append(out, f)
		}
	}
	return out
}

// formEntry 按标签取输入框。登录页用「标签在上」的 fieldRow,
// 设置/改密等页面仍用 widget.Form,两种结构都支持。
func formEntry(t *testing.T, root fyne.CanvasObject, label string) *widget.Entry {
	t.Helper()
	for _, o := range walkObjects(root) {
		if f, ok := o.(*fieldRow); ok && f.Label == label {
			return f.Entry
		}
	}
	forms := findForms(root)
	if len(forms) == 0 {
		t.Fatalf("没有找到表单 (label=%q)", label)
	}
	for _, form := range forms {
		for _, it := range form.Items {
			if it.Text != label {
				continue
			}
			if e, ok := it.Widget.(*widget.Entry); ok {
				return e
			}
			t.Fatalf("表单项 %q 不是输入框: %T", label, it.Widget)
		}
	}
	t.Fatalf("表单项 %q 不存在", label)
	return nil
}

func findButton(root fyne.CanvasObject, text string) *widget.Button {
	for _, o := range walkObjects(root) {
		if b, ok := o.(*widget.Button); ok && b.Text == text {
			return b
		}
	}
	return nil
}

func findCheck(root fyne.CanvasObject, text string) *widget.Check {
	for _, o := range walkObjects(root) {
		if c, ok := o.(*widget.Check); ok && c.Text == text {
			return c
		}
	}
	return nil
}

func allTexts(root fyne.CanvasObject) []string {
	var out []string
	for _, o := range walkObjects(root) {
		switch v := o.(type) {
		case *widget.Label:
			out = append(out, v.Text)
		case *widget.Entry:
			out = append(out, v.Text)
		case *canvas.Text:
			out = append(out, v.Text)
		}
	}
	return out
}

func containsText(root fyne.CanvasObject, sub string) bool {
	for _, s := range allTexts(root) {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func countCards(root fyne.CanvasObject) int {
	// 通道卡片已改为自绘容器(白底+描边+投影),每张卡必带一个 switchToggle,
	// 用开关数量代表卡片数量;widget.Card 已不再使用。
	n := 0
	for _, o := range walkObjects(root) {
		if _, ok := o.(*switchToggle); ok {
			n++
		}
	}
	return n
}

// topOverlay 返回当前最上层对话框弹层。
func topOverlay(g *gui) fyne.CanvasObject {
	if g.win == nil {
		return nil
	}
	return g.win.Canvas().Overlays().Top()
}

// clearOverlays 关闭全部对话框,回到主界面。
func clearOverlays(g *gui) {
	ov := g.win.Canvas().Overlays()
	for ov.Top() != nil {
		ov.Remove(ov.Top())
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("条件在 %s 内未满足", timeout)
}

// ---- 修改密码 ----

func TestUIChangePasswordDialog(t *testing.T) {
	fc := newFakeClient()
	g := newTestGUI(t, fc)
	g.newClient = func(clientcore.Options) (clientAPI, error) { return fc, nil }
	g.showLogin()

	// 两次新密码不一致 → 提示
	g.showChangePassword()
	top := topOverlay(g)
	if top == nil {
		t.Fatal("未弹出改密对话框")
	}
	formEntry(t, top, "当前密码").SetText("old-pass1")
	formEntry(t, top, "新密码").SetText("new-pass1")
	formEntry(t, top, "确认新密码").SetText("new-pass2")
	test.Tap(findButton(top, "确定"))
	if !containsText(topOverlay(g), "不一致") {
		t.Fatalf("两次密码不一致未提示: %v", allTexts(topOverlay(g)))
	}
	clearOverlays(g)

	// 弱密码 → 提示
	g.showChangePassword()
	top = topOverlay(g)
	formEntry(t, top, "当前密码").SetText("old-pass1")
	formEntry(t, top, "新密码").SetText("short")
	formEntry(t, top, "确认新密码").SetText("short")
	test.Tap(findButton(top, "确定"))
	if !containsText(topOverlay(g), "8 个字符") {
		t.Fatalf("弱密码未提示: %v", allTexts(topOverlay(g)))
	}
	clearOverlays(g)

	// 正常 → 调内核
	g.showChangePassword()
	top = topOverlay(g)
	formEntry(t, top, "当前密码").SetText("old-pass1")
	formEntry(t, top, "新密码").SetText("new-pass1")
	formEntry(t, top, "确认新密码").SetText("new-pass1")
	test.Tap(findButton(top, "确定"))
	if len(fc.changeCalls) != 1 || fc.changeCalls[0] != ([2]string{"old-pass1", "new-pass1"}) {
		t.Fatalf("改密调用 = %v", fc.changeCalls)
	}
}

// ---- C1 登录 ----

func TestUILoginValidateAndEnterMain(t *testing.T) {
	fc := newFakeClient()
	g := newTestGUI(t, fc)

	var gotOpts clientcore.Options
	g.newClient = func(o clientcore.Options) (clientAPI, error) {
		gotOpts = o
		return fc, nil
	}
	mainShown := make(chan struct{}, 1)
	g.onMainShown = func() {
		select {
		case mainShown <- struct{}{}:
		default:
		}
	}

	g.showLogin()
	content := g.win.Content()

	// 配置回填
	if got := formEntry(t, content, "服务器").Text; got != "10.0.0.8:8443" {
		t.Fatalf("服务器回填 = %q", got)
	}
	if got := formEntry(t, content, "账号").Text; got != "alice" {
		t.Fatalf("账号回填 = %q", got)
	}
	// 无预置但本机已配置 → 折叠为「已配置」摘要
	if !containsText(content, "指纹已配置") {
		t.Fatalf("已配置指纹应折叠: %v", allTexts(content))
	}
	test.Tap(findButton(content, "更换"))
	if formEntry(t, content, "指纹").Disabled() {
		t.Fatal("用户自己配置的指纹展开后应可编辑")
	}

	// 缺密码 → 内联横幅(不弹模态框)
	test.Tap(findButton(content, "登录"))
	if top := topOverlay(g); top != nil {
		t.Fatalf("缺信息不应弹模态框: %v", allTexts(top))
	}
	if !containsText(content, "服务器、指纹、账号、密码都要填") {
		t.Fatalf("缺信息提示文案不符: %v", allTexts(content))
	}

	// 指纹格式错 → 指纹框红边 + 内联错误
	formEntry(t, content, "密码").SetText("alice-pw")
	formEntry(t, content, "指纹").SetText("not-a-pin")
	test.Tap(findButton(content, "登录"))
	if !containsText(content, "指纹格式不对") {
		t.Fatalf("坏指纹没有报错: %v", allTexts(content))
	}

	// 正常登录 → 主窗口
	formEntry(t, content, "指纹").SetText(strings.Repeat("ab", 32))
	test.Tap(findButton(content, "登录"))
	select {
	case <-mainShown:
	case <-time.After(3 * time.Second):
		t.Fatal("登录成功后未进入主窗口")
	}

	if fc.loginCalls != 1 || fc.loginUser != "alice" || fc.loginPass != "alice-pw" {
		t.Fatalf("登录参数 = calls %d user %q pass %q", fc.loginCalls, fc.loginUser, fc.loginPass)
	}
	if gotOpts.ServerAddr != "10.0.0.8:8443" || gotOpts.StateDir != stateDir() {
		t.Fatalf("clientcore 参数 = %+v", gotOpts)
	}
	if got := g.statusLabel.Text; got != "在线" {
		t.Fatalf("状态条 = %q", got)
	}
	if got := g.userLabel.Text; !strings.Contains(got, "alice") {
		t.Fatalf("用户标签 = %q", got)
	}
	if got := g.countLabel.Text; !strings.Contains(got, "可用 0 条") {
		t.Fatalf("通道计数 = %q", got)
	}
	waitFor(t, time.Second, func() bool { return fc.enrollCalls == 1 })

	// 勾选记住账号后配置落盘(密码不落盘)
	b, err := os.ReadFile(filepath.Join(os.Getenv("ZZ_STATE_DIR"), "client.yaml"))
	if err != nil {
		t.Fatalf("配置未保存: %v", err)
	}
	if !strings.Contains(string(b), "server_addr: 10.0.0.8:8443") {
		t.Fatalf("配置内容 = %s", b)
	}
	if strings.Contains(string(b), "alice-pw") {
		t.Fatal("配置里不应保存密码")
	}
}

func TestUILoginFailureKeepsLoginScreen(t *testing.T) {
	fc := newFakeClient()
	fc.loginErr = errors.New("E1003 认证失败/被限速")
	g := newTestGUI(t, fc)
	g.newClient = func(clientcore.Options) (clientAPI, error) { return fc, nil }

	g.showLogin()
	formEntry(t, g.win.Content(), "密码").SetText("wrong")
	test.Tap(findButton(g.win.Content(), "登录"))

	waitFor(t, 2*time.Second, func() bool {
		return strings.Contains(g.diag.text(), "登录失败: E1003")
	})
	if top := topOverlay(g); top != nil {
		t.Fatalf("登录失败应内联提示,不弹模态框: %v", allTexts(top))
	}
	if !containsText(g.win.Content(), "E1003") {
		t.Fatalf("登录失败没有内联错误: %v", allTexts(g.win.Content()))
	}
	if g.statusLabel != nil {
		t.Fatal("登录失败不应进入主窗口")
	}
}

// TestUILoginPresetCollapsesFingerprint 验证预置指纹默认折叠:
// 只显示「指纹已预置」摘要,指纹框只读;点「更换」后才展开可编辑。
func TestUILoginPresetCollapsesFingerprint(t *testing.T) {
	oldPin := clientconfig.DefaultServerPin
	clientconfig.DefaultServerPin = strings.Repeat("cd", 32)
	t.Cleanup(func() { clientconfig.DefaultServerPin = oldPin })

	fc := newFakeClient()
	g := newTestGUI(t, fc)
	g.cfg.ServerPin = clientconfig.DefaultServerPin

	g.showLogin()
	content := g.win.Content()
	if !containsText(content, "指纹已预置") {
		t.Fatalf("预置指纹未显示摘要: %v", allTexts(content))
	}
	pin := formEntry(t, content, "指纹")
	if !pin.Disabled() {
		t.Fatal("预置指纹在折叠态应为只读")
	}
	test.Tap(findButton(content, "更换"))
	if pin.Disabled() {
		t.Fatal("点「更换」后指纹应可编辑")
	}
}

// TestUILoginPresetMismatchCanAdopt 验证预置与本机保存值不一致时:
// 默认展开提示,并提供「使用安装包预置」一键切换(老配置的升级路径)。
func TestUILoginPresetMismatchCanAdopt(t *testing.T) {
	oldPin := clientconfig.DefaultServerPin
	clientconfig.DefaultServerPin = strings.Repeat("cd", 32)
	t.Cleanup(func() { clientconfig.DefaultServerPin = oldPin })

	fc := newFakeClient()
	g := newTestGUI(t, fc)
	g.cfg.ServerPin = strings.Repeat("ab", 32)

	g.showLogin()
	content := g.win.Content()
	if !containsText(content, "内置指纹与上次保存的不同") {
		t.Fatalf("预置不一致时应提示: %v", allTexts(content))
	}
	adopt := findButton(content, "使用安装包预置")
	if adopt == nil {
		t.Fatal("预置不一致时应提供一键采用按钮")
	}
	test.Tap(adopt)
	if !samePin(formEntry(t, content, "指纹").Text, clientconfig.DefaultServerPin) {
		t.Fatal("一键采用后指纹应为预置值")
	}
	if !containsText(content, "已切换为安装包预置") {
		t.Fatal("采用后应更新提示")
	}
}

// TestUILoginSetupWithoutPreset 验证无预置且本机未配置时先走「配置服务器」页:
// 登录表单不出现;地址/指纹校验通过后写盘并回到登录页(折叠为「已配置」)。
func TestUILoginSetupWithoutPreset(t *testing.T) {
	fc := newFakeClient()
	g := newTestGUI(t, fc)
	g.cfg.ServerAddr = ""
	g.cfg.ServerPin = ""

	g.showLogin()
	content := g.win.Content()
	if !containsText(content, "配置服务器") {
		t.Fatalf("未配置时应显示配置页: %v", allTexts(content))
	}
	if findButton(content, "登录") != nil {
		t.Fatal("未配置时不应出现登录按钮")
	}

	test.Tap(findButton(content, "保存并继续"))
	if !containsText(content, "服务器地址和证书指纹都要填") {
		t.Fatalf("缺配置没有提示: %v", allTexts(content))
	}

	formEntry(t, content, "服务器").SetText("not-an-addr")
	formEntry(t, content, "指纹").SetText(strings.Repeat("ab", 32))
	test.Tap(findButton(content, "保存并继续"))
	if !containsText(content, "服务器地址格式不对") {
		t.Fatalf("坏地址没有提示: %v", allTexts(content))
	}

	formEntry(t, content, "服务器").SetText("10.0.0.8:8443")
	formEntry(t, content, "指纹").SetText("not-a-pin")
	test.Tap(findButton(content, "保存并继续"))
	if !containsText(content, "指纹格式不对") {
		t.Fatalf("坏指纹没有提示: %v", allTexts(content))
	}

	formEntry(t, content, "指纹").SetText(strings.Repeat("ab", 32))
	test.Tap(findButton(content, "保存并继续"))
	content = g.win.Content()
	if findButton(content, "登录") == nil {
		t.Fatalf("配置完成后应进入登录页: %v", allTexts(content))
	}
	if !containsText(content, "指纹已配置") {
		t.Fatalf("配置后应折叠为已配置摘要: %v", allTexts(content))
	}

	b, err := os.ReadFile(filepath.Join(os.Getenv("ZZ_STATE_DIR"), "client.yaml"))
	if err != nil {
		t.Fatalf("配置未落盘: %v", err)
	}
	if !strings.Contains(string(b), "server_addr: 10.0.0.8:8443") ||
		!strings.Contains(string(b), "server_pin: "+strings.Repeat("ab", 32)) {
		t.Fatalf("配置内容 = %s", b)
	}
}

// ---- C2 主窗口 ----

func testChannels() (tcp, udp, ssh *clientcore.ChannelStatus) {
	tcp = newChannel("ch-a-01", "a-测试RDS", "a", "测试云A", "tcp")
	tcp.LocalPort = 13306
	tcp.Listening = true
	tcp.Sessions.Store(2)
	tcp.BytesIn.Store(2048)
	tcp.BytesOut.Store(1024)
	udp = newChannel("ch-b-01", "b-测试DNS", "b", "测试云B", "udp")
	ssh = newChannel("ch-a-02", "a-ssh跳板", "a", "测试云A", "tcp")
	return
}

func TestUIMainCardsSearchAndToggle(t *testing.T) {
	tcp, udp, ssh := testChannels()
	fc := newFakeClient(tcp, udp, ssh)
	fc.state = clientcore.StateConnected
	fc.user = "alice"
	fc.rtt = 42 * time.Millisecond
	g := newTestGUI(t, fc)
	g.cfg.AutoEnable = false
	g.showMain()

	// 状态条 + 可用/监听计数
	if got := g.statusLabel.Text; !strings.Contains(got, "在线") || !strings.Contains(got, "RTT 42ms") {
		t.Fatalf("状态条 = %q", got)
	}
	if got := g.countLabel.Text; !strings.Contains(got, "可用 3 条") || !strings.Contains(got, "监听 1 条") {
		t.Fatalf("计数 = %q", got)
	}

	// 按云分组排序:A 在前,B 在后
	var clouds []string
	for _, o := range walkObjects(g.cardsBox) {
		if l, ok := o.(*widget.Label); ok {
			if l.Text == "测试云A" || l.Text == "测试云B" {
				clouds = append(clouds, l.Text)
			}
		}
	}
	if len(clouds) < 2 || clouds[0] != "测试云A" || clouds[1] != "测试云B" {
		t.Fatalf("云分组顺序 = %v", clouds)
	}

	// 卡片文案:本地端口/协议/会话数
	tcpView := g.cardViews["ch-a-01"]
	if tcpView == nil {
		t.Fatal("缺少 TCP 通道卡")
	}
	if got := tcpView.addr.Text; !strings.Contains(got, "127.0.0.1:13306") {
		t.Fatalf("TCP 地址行 = %q", got)
	}
	if got := tcpView.meta.Text; !strings.Contains(got, "TCP") ||
		!strings.Contains(got, "监听中") || !strings.Contains(got, "2 会话") {
		t.Fatalf("TCP 说明行 = %q", got)
	}
	if got := tcpView.status.Text; got != "监听中" || !tcpView.toggle.On {
		t.Fatalf("TCP 卡片状态 = %q / 开关 = %v", got, tcpView.toggle.On)
	}
	if got := g.cardViews["ch-b-01"].meta.Text; !strings.Contains(got, "UDP") || !strings.Contains(got, "已停止") {
		t.Fatalf("UDP 卡片 = %q", got)
	}

	// 搜索:按通道名过滤
	g.searchEntry.SetText("dns")
	if n := countCards(g.cardsBox); n != 1 {
		t.Fatalf("搜索 dns 后卡片数 = %d", n)
	}
	if g.cloudBox["测试云A"] != nil {
		t.Fatal("搜索 dns 后不应保留云 A 分组")
	}
	g.searchEntry.SetText("测试云A")
	if n := countCards(g.cardsBox); n != 2 {
		t.Fatalf("按云搜索后卡片数 = %d", n)
	}
	g.searchEntry.SetText("")

	// 点「连接」→ 开本地监听,按钮变「断开」,计数更新
	fc.mu.Lock()
	fc.mutateOnConnect = true
	fc.mu.Unlock()
	test.Tap(g.cardViews["ch-b-01"].toggle)
	if len(fc.connectCalls) != 1 || fc.connectCalls[0] != "ch-b-01" {
		t.Fatalf("连接调用 = %v", fc.connectCalls)
	}
	if got := g.cardViews["ch-b-01"].status.Text; got != "监听中" {
		t.Fatalf("连接后状态 = %q", got)
	}
	if !g.cardViews["ch-b-01"].toggle.On {
		t.Fatal("连接后开关应为开")
	}
	if got := g.countLabel.Text; !strings.Contains(got, "监听 2 条") {
		t.Fatalf("连接后计数 = %q", got)
	}

	// 再点「断开」→ 停止监听
	test.Tap(g.cardViews["ch-b-01"].toggle)
	if len(fc.disconnectCalls) != 1 || fc.disconnectCalls[0] != "ch-b-01" {
		t.Fatalf("断开调用 = %v", fc.disconnectCalls)
	}
	if got := g.cardViews["ch-b-01"].status.Text; got != "已停止" {
		t.Fatalf("断开后状态 = %q", got)
	}
}

func TestUIMainReconnectingAndOfflineStatus(t *testing.T) {
	fc := newFakeClient()
	fc.state = clientcore.StateReconnecting
	fc.reconnAttempt = 3
	fc.reconnNext = time.Now().Add(45 * time.Second)
	fc.reconnReason = "dial timeout to zz:8443"
	g := newTestGUI(t, fc)
	g.showMain()

	if got := g.statusLabel.Text; !strings.Contains(got, "重连中 第3次") ||
		!strings.Contains(got, "后") || !strings.Contains(got, "dial timeout") {
		t.Fatalf("重连状态条 = %q", got)
	}

	fc.state = clientcore.StateDisconnected
	g.refresh(true)
	if got := g.statusLabel.Text; got != "未连接" {
		t.Fatalf("离线状态条 = %q", got)
	}
}

func TestUIRestoreEnabledChannels(t *testing.T) {
	_, udp, ssh := testChannels()
	fc := newFakeClient(udp, ssh)
	fc.state = clientcore.StateConnected
	g := newTestGUI(t, fc)
	g.cfg.AutoEnable = true
	// 上次启用了 udp(ch-b-01) 与一个高危 ssh 通道(ch-a-02);ch-a-01(未在记忆中)不应被恢复。
	g.cfg.EnabledChannels = []string{"ch-b-01", "ch-a-02"}

	g.restoreEnabled()

	g.mu.Lock()
	udpOn := g.enabled["ch-b-01"]
	sshOn := g.enabled["ch-a-02"]
	tcpOn := g.enabled["ch-a-01"]
	g.mu.Unlock()
	if !udpOn || !sshOn {
		t.Fatalf("应恢复上次启用的通道: udp=%v ssh(高危)=%v", udpOn, sshOn)
	}
	if tcpOn {
		t.Fatal("未在记忆集合内的通道不应被自动启用")
	}
}

func TestUIEnabledChannelsPersisted(t *testing.T) {
	_, udp, _ := testChannels()
	fc := newFakeClient(udp)
	fc.state = clientcore.StateConnected
	g := newTestGUI(t, fc)

	g.markEnabled("ch-b-01")

	b, err := os.ReadFile(filepath.Join(os.Getenv("ZZ_STATE_DIR"), "client.yaml"))
	if err != nil {
		t.Fatalf("启用配置未落盘: %v", err)
	}
	if !strings.Contains(string(b), "enabled_channels:") || !strings.Contains(string(b), "ch-b-01") {
		t.Fatalf("配置缺少启用集合: %s", b)
	}
	if g.cfg.EnabledChannels == nil || len(g.cfg.EnabledChannels) != 1 || g.cfg.EnabledChannels[0] != "ch-b-01" {
		t.Fatalf("内存 cfg.EnabledChannels = %v", g.cfg.EnabledChannels)
	}
}

func TestUIEnableAllStopsEverything(t *testing.T) {
	tcp, udp, ssh := testChannels()
	fc := newFakeClient(tcp, udp, ssh)
	fc.state = clientcore.StateConnected
	g := newTestGUI(t, fc)
	g.showMain()

	g.enableAll()
	waitFor(t, time.Second, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.enabled["ch-b-01"] && !g.enabled["ch-a-02"]
	})

	g.stopAll()
	fc.mu.Lock()
	disconnected := append([]string(nil), fc.disconnectCalls...)
	fc.mu.Unlock()
	if len(disconnected) != 1 || disconnected[0] != "ch-a-01" {
		t.Fatalf("全部停止只应断开正在监听的通道: %v", disconnected)
	}
}

// ---- C3 通道详情 ----

func TestUIConnStringDialog(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	ch := newChannel("ch-a-01", "a-测试RDS", "a", "测试云A", "tcp")
	ch.LocalPort = port
	ch.Listening = true
	fc := newFakeClient(ch)
	fc.state = clientcore.StateConnected
	g := newTestGUI(t, fc)
	g.showMain()

	g.showConnString("ch-a-01")
	top := topOverlay(g)
	if top == nil {
		t.Fatal("通道详情对话框未打开")
	}
	local := fmt.Sprintf("127.0.0.1:%d", port)
	if !containsText(top, local) {
		t.Fatalf("通道详情缺少本地地址 %s: %v", local, allTexts(top))
	}
	// 不再猜测后端服务:详情里不生成 MySQL/JDBC 等连接串模板。
	if containsText(top, "jdbc:mysql://") || containsText(top, "mysql -h") {
		t.Fatalf("通道详情不应再生成 MySQL/JDBC 连接串: %v", allTexts(top))
	}
	if containsText(top, "3306") {
		t.Fatal("通道详情不得暴露真实后端端口")
	}

	// 「测试本地端口」真连一次本机监听 → 通过
	test.Tap(findButton(top, "测试本地端口"))
	waitFor(t, 2*time.Second, func() bool {
		o := topOverlay(g)
		return o != nil && containsText(o, "测试通过")
	})
}

// ---- C6 设置 ----

func TestUISettingsValidateAndSave(t *testing.T) {
	fc := newFakeClient()
	fc.state = clientcore.StateConnected
	g := newTestGUI(t, fc)
	var autoStartCalls []bool
	autoStartFn = func(v bool) error {
		autoStartCalls = append(autoStartCalls, v)
		return nil
	}
	g.showMain()

	g.showSettings()
	top := topOverlay(g)
	if top == nil {
		t.Fatal("设置对话框未打开")
	}
	if got := formEntry(t, top, "主服务器").Text; got != "10.0.0.8:8443" {
		t.Fatalf("主服务器回填 = %q", got)
	}

	// 非法端口范围 → 拦截
	formEntry(t, top, "本地端口起").SetText("70000")
	formEntry(t, top, "本地端口止").SetText("1")
	test.Tap(findButton(top, "保存"))
	top = topOverlay(g)
	if top == nil || !containsText(top, "端口范围不合法") {
		t.Fatalf("非法端口未拦截: %v", allTexts(top))
	}
	clearOverlays(g)

	// 合法保存 → 内核收到新范围/服务器,配置落盘
	g.showSettings()
	top = topOverlay(g)
	formEntry(t, top, "本地端口起").SetText("14000")
	formEntry(t, top, "本地端口止").SetText("14050")
	formEntry(t, top, "账号").SetText("bob")
	chk := findCheck(top, "开机自启(写入登录项)")
	if chk == nil {
		t.Fatal("设置里缺少开机自启开关")
	}
	test.Tap(chk)
	test.Tap(findButton(top, "保存"))

	fc.mu.Lock()
	ranges := append([][2]int(nil), fc.portRanges...)
	servers := append([][2]string(nil), fc.serverCalls...)
	fc.mu.Unlock()
	if len(ranges) != 1 || ranges[0] != [2]int{14000, 14050} {
		t.Fatalf("SetPortRange = %v", ranges)
	}
	if len(servers) != 1 || servers[0][0] != "10.0.0.8:8443" {
		t.Fatalf("SetServers = %v", servers)
	}
	if g.cfg.PortMin != 14000 || g.cfg.PortMax != 14050 || g.cfg.User != "bob" {
		t.Fatalf("配置未更新: %+v", g.cfg)
	}
	if !g.cfg.AutoStart || len(autoStartCalls) != 1 || !autoStartCalls[0] {
		t.Fatalf("开机自启未生效: cfg=%v calls=%v", g.cfg.AutoStart, autoStartCalls)
	}
	b, err := os.ReadFile(filepath.Join(os.Getenv("ZZ_STATE_DIR"), "client.yaml"))
	if err != nil {
		t.Fatalf("配置未落盘: %v", err)
	}
	if !strings.Contains(string(b), "port_min: 14000") || !strings.Contains(string(b), "auto_start: true") {
		t.Fatalf("配置内容 = %s", b)
	}

	// 改了账号 → 提示重新登录
	top = topOverlay(g)
	if top == nil || !containsText(top, "请退出登录后重新登录生效") {
		t.Fatalf("改账号未提示重登: %v", allTexts(top))
	}
}

func TestUISettingsReissueDevice(t *testing.T) {
	fc := newFakeClient()
	g := newTestGUI(t, fc)
	g.showMain()
	g.showSettings()
	top := topOverlay(g)
	if top == nil {
		t.Fatal("设置对话框未打开")
	}

	test.Tap(findButton(top, "重新签发"))
	top = topOverlay(g)
	if top == nil {
		t.Fatal("重签对话框未打开")
	}
	formEntry(t, top, "登录密码").SetText("alice-pw")
	test.Tap(findButton(top, "签发"))
	waitFor(t, time.Second, func() bool {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return len(fc.reissued) == 1 && fc.reissued[0] == "alice-pw"
	})
}

// ---- C7 诊断 ----

func TestUIDiagnosticsExport(t *testing.T) {
	fc := newFakeClient()
	fc.state = clientcore.StateConnected
	ch := newChannel("ch-a-01", "a-测试RDS", "a", "测试云A", "tcp")
	ch.LocalPort = 13306
	fc.chans["ch-a-01"] = ch
	g := newTestGUI(t, fc)
	g.showMain()
	g.diag.add("测试时间线事件")

	g.showDiagnostics()
	top := topOverlay(g)
	if top == nil {
		t.Fatal("诊断对话框未打开")
	}
	if !containsText(top, "测试时间线事件") {
		t.Fatalf("诊断内容缺事件: %v", allTexts(top))
	}
	if !containsText(top, "E3001") {
		t.Fatal("诊断对话框缺少错误码对照表")
	}

	test.Tap(findButton(top, "导出诊断包"))
	var exported []string
	waitFor(t, 2*time.Second, func() bool {
		matches, _ := filepath.Glob(filepath.Join(os.Getenv("ZZ_STATE_DIR"), "diag-*.txt"))
		exported = matches
		return len(matches) == 1
	})
	b, err := os.ReadFile(exported[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "测试时间线事件") || !strings.Contains(string(b), "ch-a-01") {
		t.Fatalf("导出内容 = %s", b)
	}
}

// ---- C8 强制下线 ----

func TestUIForcedLogoutBacksToLogin(t *testing.T) {
	tcp, udp, _ := testChannels()
	fc := newFakeClient(tcp, udp)
	fc.state = clientcore.StateConnected
	fc.user = "alice"
	g := newTestGUI(t, fc)
	g.showMain()

	g.showConnString("ch-a-01")
	clearOverlays(g)

	g.onEvent(clientcore.Event{Type: clientcore.EventLogout, Msg: "账号被禁用"})

	fc.mu.Lock()
	disconnected := append([]string(nil), fc.disconnectCalls...)
	fc.mu.Unlock()
	if len(disconnected) != 1 || disconnected[0] != "ch-a-01" {
		t.Fatalf("强制下线应停掉全部监听, 实际 %v", disconnected)
	}
	if g.statusLabel != nil || g.cardsBox != nil {
		t.Fatal("强制下线后主界面状态未清空")
	}
	if g.win == nil || !containsText(g.win.Content(), "已退出登录: 账号被禁用") {
		t.Fatalf("未回到登录页并显示原因: %v", allTexts(g.win.Content()))
	}
}

func TestUIUserLogoutNoForcedReason(t *testing.T) {
	fc := newFakeClient()
	fc.state = clientcore.StateConnected
	g := newTestGUI(t, fc)
	g.showMain()

	g.doLogout()
	if !fc.logoutDone {
		t.Fatal("退出登录没有调用内核 Logout")
	}
	g.onEvent(clientcore.Event{Type: clientcore.EventLogout})
	if g.forceMsg != "" {
		t.Fatalf("主动退出登录不应带强制下线原因: %q", g.forceMsg)
	}
	if containsText(g.win.Content(), "已退出登录") {
		t.Fatal("主动退出登录不应显示强制下线提示")
	}
	if !containsText(g.win.Content(), "登录") {
		t.Fatal("主动退出登录后应回到登录页")
	}
}

// TestUIUserLogoutReusesWindow 退出登录必须原地换回登录页:
// 旧实现隐藏主窗口再新建登录窗口,macOS 上员工会看到「整个应用退出了」。
func TestUIUserLogoutReusesWindow(t *testing.T) {
	fc := newFakeClient()
	fc.state = clientcore.StateConnected
	g := newTestGUI(t, fc)
	g.showMain()

	before := g.win
	g.doLogout()
	g.onEvent(clientcore.Event{Type: clientcore.EventLogout})

	if g.win != before {
		t.Fatal("退出登录应复用同一个窗口,不应新建窗口")
	}
	if g.cardsBox != nil || g.statusLabel != nil {
		t.Fatal("退出登录后主界面状态未清空")
	}
	if !containsText(g.win.Content(), "登录内网通道") {
		t.Fatalf("未回到登录页: %v", allTexts(g.win.Content()))
	}
}

// ---- 托盘与纯函数 ----

func TestUITrayIconFollowsState(t *testing.T) {
	fc := newFakeClient()
	g := newTestGUI(t, fc)

	g.client = nil
	if got := g.trayIcon(); got != trayOff {
		t.Fatal("未登录应使用离线图标")
	}
	g.client = fc

	for _, tc := range []struct {
		state clientcore.State
		want  fyne.Resource
	}{
		{clientcore.StateConnected, trayOnline},
		{clientcore.StateConnecting, trayRetry},
		{clientcore.StateReconnecting, trayRetry},
		{clientcore.StateDisconnected, trayOff},
	} {
		fc.mu.Lock()
		fc.state = tc.state
		fc.mu.Unlock()
		if got := g.trayIcon(); got != tc.want {
			t.Fatalf("state %v 图标不符", tc.state)
		}
	}
}

// fakeDesktopApp 只用于验证托盘安装路径:嵌入 fyne.App 占位(其余方法不会被调用),
// 覆盖 desktop.App 的三个方法并记录写入,避免依赖真实操作系统的状态栏。
type fakeDesktopApp struct {
	fyne.App
	menu         *fyne.Menu
	icon         fyne.Resource
	setMenuCalls int
}

func (f *fakeDesktopApp) SetSystemTrayMenu(m *fyne.Menu)    { f.menu = m; f.setMenuCalls++ }
func (f *fakeDesktopApp) SetSystemTrayIcon(r fyne.Resource) { f.icon = r }
func (f *fakeDesktopApp) SetSystemTrayWindow(fyne.Window)   {}

// TestUIApplyLoggedOutTrayInstallsTray 覆盖启动时在 app.Run() 之前安装未登录托盘这一修复:
// must 在首次调用时同步写入菜单与灰色图标,否则 Fyne 错过 trayStart,状态栏永远无图标。
func TestUIApplyLoggedOutTrayInstallsTray(t *testing.T) {
	fa := &fakeDesktopApp{}
	g := &gui{app: fa}
	g.applyLoggedOutTray()

	if fa.setMenuCalls != 1 {
		t.Fatalf("启动应同步安装 1 次托盘菜单,实际 %d", fa.setMenuCalls)
	}
	if fa.icon != trayOff {
		t.Fatal("未登录态应使用灰色离线图标")
	}
	if fa.menu == nil {
		t.Fatal("未写入托盘菜单")
	}
	labels := map[string]bool{}
	for _, it := range fa.menu.Items {
		labels[it.Label] = true
	}
	for _, want := range []string{"打开登录窗口", "退出 ZZ"} {
		if !labels[want] {
			t.Fatalf("未登录托盘缺少菜单项 %q,实际 %v", want, labels)
		}
	}
}

func TestUIHelpers(t *testing.T) {
	g := &gui{}
	cases := map[clientcore.State]string{
		clientcore.StateConnected:    "在线",
		clientcore.StateConnecting:   "连接中…",
		clientcore.StateReconnecting: "断线重连中(本地端口保持监听)",
		clientcore.StateDisconnected: "未连接",
	}
	for st, want := range cases {
		if got := g.stateText(st); got != want {
			t.Fatalf("stateText(%v) = %q", st, got)
		}
	}
	if got := short("abcdef", 3); got != "abc…" {
		t.Fatalf("short = %q", got)
	}
	if got := fmtBytes(1536); got != "1.5KB" {
		t.Fatalf("fmtBytes = %q", got)
	}
	if got := maxInt(2, 5); got != 5 {
		t.Fatalf("maxInt = %d", got)
	}
	if !g.isHighRisk(proto.ChannelView{Name: "生产 SSH"}) ||
		!g.isHighRisk(proto.ChannelView{ChannelID: "ch-jump-1"}) ||
		g.isHighRisk(proto.ChannelView{Name: "RDS 只读"}) {
		t.Fatal("高危通道判定不符")
	}
	ch := newChannel("ch-a-01", "n", "a", "A", "tcp")
	if findChannel([]*clientcore.ChannelStatus{ch}, "ch-a-01") != ch {
		t.Fatal("findChannel 未命中")
	}
	if findChannel([]*clientcore.ChannelStatus{ch}, "nope") != nil {
		t.Fatal("findChannel 不应命中未知通道")
	}
	udp := newChannel("ch-a-02", "n", "a", "A", "udp")
	if protoLabel(udp) != "UDP" || protoLabel(ch) != "TCP" {
		t.Fatal("protoLabel 不符")
	}
}

func TestUIConfigStateDirOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ZZ_STATE_DIR", dir)

	cfg := clientconfig.DefaultConfig()
	cfg.ServerAddr = "zz.internal:8443"
	cfg.PortMin, cfg.PortMax = 15000, 15010
	if err := saveClientConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "client.yaml")); err != nil {
		t.Fatalf("配置未写入覆盖目录: %v", err)
	}
	got := loadClientConfig()
	if got.ServerAddr != "zz.internal:8443" || got.PortMin != 15000 || got.PortMax != 15010 {
		t.Fatalf("读回配置 = %+v", got)
	}

	// 指纹解析:规范形态可被接受
	if _, err := transport.ParsePin(strings.Repeat("ab", 32)); err != nil {
		t.Fatal(err)
	}
}

// TestUpdateSourceResolution 覆盖更新源解析:仓库优先、地址回退、内置兜底与格式校验,以及下载加速源透传。
// 解析逻辑已迁到 clientconfig 共享层(GUI 与 CLI 同一语义)。
func TestUpdateSourceResolution(t *testing.T) {
	src, err := clientconfig.UpdateSourceFromValues("https://console.example.com", "o/r", "")
	if err != nil || src.GitHub == nil || src.GitHub.Owner != "o" || src.GitHub.Repo != "r" {
		t.Fatalf("仓库优先解析失败: src=%+v err=%v", src, err)
	}
	src, err = clientconfig.UpdateSourceFromValues("https://console.example.com/", "", "")
	if err != nil || src.GitHub != nil || src.BaseURL != "https://console.example.com" {
		t.Fatalf("地址解析失败: src=%+v err=%v", src, err)
	}
	if _, err := clientconfig.UpdateSourceFromValues("", "bad", ""); err == nil {
		t.Fatal("非法仓库格式应报错")
	}
	if _, err := clientconfig.UpdateSourceFromValues("ftp://x", "", ""); err == nil {
		t.Fatal("非 http(s) 地址应报错")
	}
	if _, err := clientconfig.UpdateSourceFromValues("", "o/r", "ftp://mirror"); err == nil {
		t.Fatal("非 http(s) 下载加速源应报错")
	}
	src, err = clientconfig.UpdateSourceFromValues("", "", "")
	if err != nil || src.GitHub == nil {
		t.Fatalf("空配置应回落到内置仓库: src=%+v err=%v", src, err)
	}
	src, err = clientconfig.UpdateSourceFromValues("", "o/r", "https://ghfast.top/")
	if err != nil || src.GitHub == nil || src.GitHub.Mirror != "https://ghfast.top" {
		t.Fatalf("下载加速源应透传并去尾斜杠: src=%+v err=%v", src, err)
	}
}

// TestUISettingsUpdateSourceEditable 验证设置里可编辑并保存更新源。
func TestUISettingsUpdateSourceEditable(t *testing.T) {
	g := newTestGUI(t, newFakeClient())
	g.cfg.UpdateURL = ""
	g.cfg.UpdateGitHubRepo = ""
	g.showMain()
	g.showSettings()
	top := topOverlay(g)
	if top == nil {
		t.Fatal("设置对话框未打开")
	}
	formEntry(t, top, "GitHub 仓库").SetText("zchjeff/proxy_replace_vpn")
	formEntry(t, top, "更新地址").SetText("")
	test.Tap(findButton(top, "保存"))

	if g.cfg.UpdateGitHubRepo != "zchjeff/proxy_replace_vpn" {
		t.Fatalf("内存配置未更新: %+v", g.cfg)
	}
	b, err := os.ReadFile(filepath.Join(os.Getenv("ZZ_STATE_DIR"), "client.yaml"))
	if err != nil {
		t.Fatalf("配置未落盘: %v", err)
	}
	if !strings.Contains(string(b), "update_github_repo: zchjeff/proxy_replace_vpn") {
		t.Fatalf("更新源未写入 client.yaml: %s", b)
	}
}

// TestUISettingsUpdateNoSourceDisablesCheck 验证无更新源时按钮置灰且不再弹模态。
func TestUISettingsUpdateNoSourceDisablesCheck(t *testing.T) {
	old := clientconfig.BuiltinUpdateGitHubRepo
	clientconfig.BuiltinUpdateGitHubRepo = ""
	t.Cleanup(func() { clientconfig.BuiltinUpdateGitHubRepo = old })

	g := newTestGUI(t, newFakeClient())
	g.cfg.UpdateURL = ""
	g.cfg.UpdateGitHubRepo = ""
	g.showMain()
	g.showSettings()
	top := topOverlay(g)
	if top == nil {
		t.Fatal("设置对话框未打开")
	}
	btn := findButton(top, "检查更新")
	if btn == nil {
		t.Fatal("缺少检查更新按钮")
	}
	if !btn.Disabled() {
		t.Fatal("无更新源时检查更新应置灰")
	}
	if !containsText(top, "未配置更新源") {
		t.Fatalf("缺少未配置提示: %v", allTexts(top))
	}
}
