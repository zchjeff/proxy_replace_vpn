//go:build cgo

// Package gui 是员工客户端桌面端(Fyne)。C1–C8:登录、主窗口、连接串、
// 断线重连、托盘、设置、本地诊断、权限吊销。
package gui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/widget"

	"zz/internal/clientcore"
	"zz/internal/proto"
	"zz/internal/transport"
)

// clientAPI 是 GUI 依赖的客户端内核能力。生产实现是 *clientcore.Client;
// 自动化 UI 测试用假实现替换,不需要真实网络即可驱动 C1–C8 全部界面。
type clientAPI interface {
	Login(ctx context.Context, user, password string) error
	EnrollDevice() error
	ReissueDevice(password string) error
	Logout()
	LogoutReason() string
	RetryNow()
	State() clientcore.State
	User() string
	RTT() time.Duration
	ReconnectInfo() (attempt int, next time.Time, reason string)
	Channels() []*clientcore.ChannelStatus
	ConnectChannel(channelID string) (int, error)
	DisconnectChannel(channelID string)
	SetPortRange(min, max int)
	SetServers(primary, alt string)
	CertInfo() (count, quota int)
	Close()
}

// 保证生产内核始终满足 GUI 依赖。
var _ clientAPI = (*clientcore.Client)(nil)

type gui struct {
	app  fyne.App
	win  fyne.Window
	cfg  ClientConfig
	diag *diagLog

	client clientAPI

	statusLabel *widget.Label
	userLabel   *widget.Label
	countLabel  *widget.Label
	searchEntry *widget.Entry
	cardsBox    *fyne.Container

	mu          sync.Mutex
	cardViews   map[string]*cardView
	cloudBox    map[string]*fyne.Container
	orderKey    string
	enabled     map[string]bool
	freq        map[string]int
	forceMsg    string
	loggingOut  bool
	lastRefresh time.Time
	epoch       int

	// newClient 构造客户端内核;自动化 UI 测试替换成离线假实现。
	newClient func(clientcore.Options) (clientAPI, error)
	// onMainShown 在主窗口就绪后回调(测试用来等待登录流程完成)。
	onMainShown func()
}

type cardView struct {
	card            *widget.Card
	title           *widget.Label
	sub             *widget.Label
	status          *widget.Label
	btn             *widget.Button
	lastIn, lastOut int64
	lastAt          time.Time
}

// Run 启动 GUI。
func Run() error {
	release, ok, err := acquireInstance()
	if err != nil {
		return err
	}
	if !ok {
		return ErrAlreadyRunning
	}
	defer release()

	a := app.NewWithID("io.zz.desktop")
	g := &gui{
		app: a, cfg: loadClientConfig(), diag: newDiagLog(),
		cardViews: map[string]*cardView{}, cloudBox: map[string]*fyne.Container{},
		enabled: map[string]bool{}, freq: map[string]int{},
	}
	g.showLogin()
	g.app.Run()
	if g.client != nil {
		g.client.Close()
	}
	return nil
}

// buildClient 构造客户端内核:生产走 clientcore,测试可注入假实现。
func (g *gui) buildClient(opts clientcore.Options) (clientAPI, error) {
	if g.newClient != nil {
		return g.newClient(opts)
	}
	return clientcore.New(opts)
}

func (g *gui) showLogin() {
	g.win = g.app.NewWindow("ZZ 客户端")
	g.win.Resize(fyne.NewSize(420, 400))
	g.win.CenterOnScreen()

	server := widget.NewEntry()
	server.SetText(g.cfg.ServerAddr)
	server.SetPlaceHolder("ZZ 服务器内网地址,如 10.0.0.8:8443")
	pin := widget.NewEntry()
	pin.SetText(g.cfg.ServerPin)
	pin.SetPlaceHolder("服务器证书指纹(SHA-256)")
	user := widget.NewEntry()
	if g.cfg.RememberUser {
		user.SetText(g.cfg.User)
	}
	pass := widget.NewPasswordEntry()
	remember := widget.NewCheck("记住账号", func(b bool) { g.cfg.RememberUser = b })
	remember.SetChecked(g.cfg.RememberUser)

	msg := widget.NewLabel(g.forceMsg)
	msg.Wrapping = fyne.TextWrapWord
	if g.forceMsg != "" {
		msg.Importance = widget.DangerImportance
	}

	login := func() {
		addr := strings.TrimSpace(server.Text)
		pinText := strings.TrimSpace(pin.Text)
		name := strings.TrimSpace(user.Text)
		if addr == "" || pinText == "" || name == "" || pass.Text == "" {
			dialog.ShowInformation("缺少信息", "服务器、指纹、账号、密码都要填。", g.win)
			return
		}
		p, err := transport.ParsePin(pinText)
		if err != nil {
			dialog.ShowError(fmt.Errorf("指纹格式不对: %w", err), g.win)
			return
		}
		g.cfg.ServerAddr, g.cfg.ServerPin = addr, pinText
		if g.cfg.RememberUser {
			g.cfg.User = name
		} else {
			g.cfg.User = ""
		}
		_ = saveClientConfig(g.cfg)
		if g.client != nil {
			g.client.Close()
		}
		g.client = nil
		cl, err := g.buildClient(clientcore.Options{
			ServerAddr: addr, AltServer: g.cfg.AltServer, ServerPin: p, StateDir: stateDir(),
			PortMin: g.cfg.PortMin, PortMax: g.cfg.PortMax,
			OnEvent: g.onEvent,
		})
		if err != nil {
			dialog.ShowError(err, g.win)
			return
		}
		g.client = cl
		dialog.ShowInformation("登录中", "正在连接 ZZ 服务器…", g.win)
		go func() {
			if err := g.client.Login(nil, name, pass.Text); err != nil {
				dialog.ShowError(err, g.win)
				g.diag.add("登录失败: " + err.Error())
				return
			}
			g.diag.add("登录成功: " + name)
			go func() {
				if err := g.client.EnrollDevice(); err != nil {
					g.diag.add("设备证书: " + err.Error())
				} else {
					g.diag.add("设备证书已签发/已加载")
				}
			}()
			g.onLoginDone()
		}()
	}
	pass.OnSubmitted = func(string) { login() }

	form := container.NewVBox(
		widget.NewLabelWithStyle("ZZ 客户端", fyne.TextAlignCenter, fyne.TextStyle{Bold: true}),
		widget.NewLabel("账号密码登录;首次登录自动签发设备证书(每账号最多 2 台)。"),
		widget.NewForm(
			widget.NewFormItem("服务器", server),
			widget.NewFormItem("指纹", pin),
			widget.NewFormItem("账号", user),
			widget.NewFormItem("密码", pass),
		),
		remember,
		msg,
		widget.NewButton("登录", login),
		widget.NewLabel("登录失败 5 次锁定 10 分钟;忘记密码请联系管理员。"),
	)
	g.win.SetContent(container.NewPadded(form))
	g.win.Show()
}

func (g *gui) onLoginDone() {
	g.forceMsg = ""
	g.showMain()
}

func (g *gui) showMain() {
	if g.win != nil {
		g.win.Hide()
	}
	g.win = g.app.NewWindow("ZZ 客户端")
	g.win.Resize(fyne.NewSize(560, 720))
	g.win.CenterOnScreen()

	status := widget.NewLabel("连接中…")
	status.Importance = widget.LowImportance
	count := widget.NewLabel("")
	search := widget.NewEntry()
	search.SetPlaceHolder("搜索通道 / 云 / channel_id")
	search.OnChanged = func(string) { g.rebuildCards() }

	userLabel := widget.NewLabel("")
	header := container.NewVBox(
		container.NewBorder(nil, nil, status, container.NewHBox(count, userLabel), nil),
		search,
	)
	toolbar := container.NewVBox(
		container.NewHBox(
			widget.NewButton("刷新", func() { g.refresh(true) }),
			widget.NewButton("设置", g.showSettings),
			widget.NewButton("诊断", g.showDiagnostics),
			widget.NewButton("退出登录", func() {
				g.loggingOut = true
				g.client.Logout()
			}),
		),
		container.NewHBox(
			widget.NewButton("全部启用", func() { g.enableAll() }),
			widget.NewButton("全部停止", func() { g.stopAll() }),
			widget.NewButton("立即重试", func() { g.client.RetryNow() }),
		),
	)

	g.mu.Lock()
	g.cardViews = map[string]*cardView{}
	g.cloudBox = map[string]*fyne.Container{}
	g.orderKey = ""
	g.mu.Unlock()
	cards := container.NewVBox()
	scroll := container.NewScroll(cards)
	g.statusLabel = status
	g.userLabel = userLabel
	g.countLabel = count
	g.searchEntry = search
	g.cardsBox = cards
	g.win.SetContent(container.NewBorder(container.NewVBox(header, toolbar), nil, nil, nil, scroll))

	// 关闭窗口 = 隐藏到托盘,不退出。
	g.win.SetCloseIntercept(func() { g.win.Hide() })

	// 首次进入:按配置自动启用通道(高危默认不启用)。
	g.autoEnable()
	g.refresh(true)
	g.mu.Lock()
	g.epoch++
	epoch := g.epoch
	g.mu.Unlock()
	go func() {
		for {
			time.Sleep(time.Second)
			g.mu.Lock()
			cur := g.epoch
			secs := maxInt(g.cfg.RefreshSecs, 1)
			g.mu.Unlock()
			if g.win == nil || cur != epoch {
				return
			}
			if time.Since(g.lastRefresh) >= time.Duration(secs)*time.Second {
				g.refresh(false)
			}
		}
	}()
	g.win.Show()
	if g.onMainShown != nil {
		g.onMainShown()
	}
}

func (g *gui) autoEnable() {
	c := g.client
	if c == nil || !g.cfg.AutoEnable {
		return
	}
	for _, ch := range c.Channels() {
		if ch.Listening {
			continue
		}
		if g.isHighRisk(ch.View) {
			g.diag.add("高危通道默认不启用: " + ch.View.Name)
			continue
		}
		if !g.enabled[ch.View.ChannelID] {
			g.enabled[ch.View.ChannelID] = true
			go func(id string) {
				if _, err := c.ConnectChannel(id); err != nil {
					g.diag.add("自动启用失败 " + id + ": " + err.Error())
				}
			}(ch.View.ChannelID)
		}
	}
}

func (g *gui) enableAll() {
	c := g.client
	if c == nil {
		return
	}
	for _, ch := range c.Channels() {
		if ch.Listening || g.isHighRisk(ch.View) {
			continue
		}
		g.enabled[ch.View.ChannelID] = true
		go func(id string) {
			if _, err := c.ConnectChannel(id); err != nil {
				g.diag.add("启用失败 " + id + ": " + err.Error())
			}
		}(ch.View.ChannelID)
	}
	g.diag.add("全部启用:已跳过高危通道")
	g.refresh(true)
}

func (g *gui) stopAll() {
	c := g.client
	if c == nil {
		return
	}
	for _, ch := range c.Channels() {
		if ch.Listening {
			c.DisconnectChannel(ch.View.ChannelID)
		}
	}
	g.diag.add("全部停止:已关闭全部本地监听")
	g.refresh(true)
}

func (g *gui) isHighRisk(v proto.ChannelView) bool {
	s := strings.ToLower(v.Name + " " + v.ChannelID)
	return strings.Contains(s, "ssh") || strings.Contains(s, "jump")
}

func (g *gui) refresh(force bool) {
	c := g.client
	if c == nil || g.win == nil || g.statusLabel == nil || g.cardsBox == nil {
		return
	}
	g.lastRefresh = time.Now()
	state := c.State()
	chans := c.Channels()
	listening := 0
	for _, ch := range chans {
		if ch.Listening {
			listening++
		}
	}
	text := g.stateText(state)
	if state == clientcore.StateReconnecting {
		att, next, reason := c.ReconnectInfo()
		wait := int(time.Until(next).Seconds())
		if wait < 0 {
			wait = 0
		}
		text = fmt.Sprintf("重连中 第%d次 · %ds后", att, wait)
		if reason != "" {
			text += " · " + short(reason, 48)
		}
	}
	if rtt := c.RTT(); rtt > 0 {
		text += fmt.Sprintf(" · RTT %dms", rtt.Milliseconds())
	}
	if warn := certExpiryWarning(); warn != "" {
		text = "⚠ " + warn + " · " + text
	}
	if g.statusLabel != nil {
		g.statusLabel.SetText(text)
	}
	g.userLabel.SetText(" · " + c.User())
	g.countLabel.SetText(fmt.Sprintf("可用 %d 条(监听 %d 条)", len(chans), listening))
	g.rebuildCards()
	for _, ch := range chans {
		if v := g.cardViews[ch.View.ChannelID]; v != nil {
			g.updateCard(v, ch)
		}
	}
	g.installTray(chans)
}

func (g *gui) rebuildCards() {
	c := g.client
	if c == nil || g.cardsBox == nil {
		return
	}
	chans := c.Channels()
	q := strings.ToLower(strings.TrimSpace(g.searchText()))
	var list []*clientcore.ChannelStatus
	for _, ch := range chans {
		if q != "" {
			hay := strings.ToLower(ch.View.Name + " " + ch.View.ChannelID + " " + ch.View.CloudDisplay)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		list = append(list, ch)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].View.CloudDisplay != list[j].View.CloudDisplay {
			return list[i].View.CloudDisplay < list[j].View.CloudDisplay
		}
		return list[i].View.ChannelID < list[j].View.ChannelID
	})
	var key strings.Builder
	for _, ch := range list {
		key.WriteString(ch.View.ChannelID)
		key.WriteByte('|')
		key.WriteString(ch.View.CloudDisplay)
		key.WriteByte(';')
	}
	if key.String() == g.orderKey {
		return
	}
	g.orderKey = key.String()
	g.cardsBox.RemoveAll()
	g.cloudBox = map[string]*fyne.Container{}

	var cur string
	var box *fyne.Container
	for i, ch := range list {
		cloud := ch.View.CloudDisplay
		if cloud == "" {
			cloud = ch.View.Cloud
		}
		if cloud != cur {
			cur = cloud
			box = container.NewVBox()
			g.cloudBox[cloud] = box
			g.cardsBox.Add(widget.NewLabelWithStyle(cloud, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}))
			g.cardsBox.Add(box)
		}
		cv, ok := g.cardViews[ch.View.ChannelID]
		if !ok {
			cv = g.newCard(ch.View)
			g.cardViews[ch.View.ChannelID] = cv
		}
		box.Add(cv.card)
		_ = i
	}
}

func (g *gui) searchText() string {
	if g.searchEntry != nil {
		return g.searchEntry.Text
	}
	return ""
}

func (g *gui) newCard(v proto.ChannelView) *cardView {
	title := widget.NewLabelWithStyle(v.Name, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	sub := widget.NewLabel("127.0.0.1:—")
	sub.Wrapping = fyne.TextWrapWord
	status := widget.NewLabel("未连接")
	status.Importance = widget.LowImportance
	btn := widget.NewButton("连接", func() { g.toggle(v.ChannelID) })
	open := widget.NewButton("连接串", func() { g.showConnString(v.ChannelID) })
	body := container.NewVBox(title, sub, container.NewHBox(status, btn, open))
	card := widget.NewCard("", "", body)
	card.Resize(fyne.NewSize(520, 150))
	return &cardView{card: card, title: title, sub: sub, status: status, btn: btn}
}

func (g *gui) updateCard(cv *cardView, ch *clientcore.ChannelStatus) {
	port := "—"
	if ch.LocalPort > 0 {
		port = fmt.Sprintf("%d", ch.LocalPort)
	}
	rate := ""
	if !cv.lastAt.IsZero() {
		sec := time.Since(cv.lastAt).Seconds()
		if sec > 0.5 {
			in := int64(float64(ch.BytesIn.Load()-cv.lastIn) / sec)
			out := int64(float64(ch.BytesOut.Load()-cv.lastOut) / sec)
			rate = fmt.Sprintf(" ↓%s/s ↑%s/s", fmtBytes(in), fmtBytes(out))
			cv.lastAt, cv.lastIn, cv.lastOut = time.Now(), ch.BytesIn.Load(), ch.BytesOut.Load()
		}
	} else {
		cv.lastAt, cv.lastIn, cv.lastOut = time.Now(), ch.BytesIn.Load(), ch.BytesOut.Load()
	}
	protoName := "TCP"
	if ch.View.Proto == "udp" {
		protoName = "UDP"
	}
	if ch.Listening {
		cv.sub.SetText(fmt.Sprintf("127.0.0.1:%s · %s · 监听中 · %d 会话%s", port, protoName, ch.Sessions.Load(), rate))
		cv.status.SetText("监听中")
		cv.status.Importance = widget.SuccessImportance
		cv.btn.SetText("断开")
	} else {
		cv.sub.SetText(fmt.Sprintf("127.0.0.1:%s · %s · 已停止%s", port, protoName, rate))
		cv.status.SetText("已停止")
		cv.status.Importance = widget.LowImportance
		cv.btn.SetText("连接")
	}
	if ch.Error != "" {
		cv.status.SetText(short(ch.Error, 40))
		cv.status.Importance = widget.DangerImportance
	}
	cv.card.Refresh()
}

func (g *gui) toggle(channelID string) {
	c := g.client
	if c == nil {
		return
	}
	ch := findChannel(c.Channels(), channelID)
	if ch != nil && ch.Listening {
		c.DisconnectChannel(channelID)
		g.diag.add("停止监听: " + channelID)
		g.refresh(true)
		return
	}
	g.freq[channelID]++
	g.enabled[channelID] = true
	if _, err := c.ConnectChannel(channelID); err != nil {
		dialog.ShowError(err, g.win)
		g.diag.add("连接失败 " + channelID + ": " + err.Error())
		return
	}
	g.diag.add("开始监听: " + channelID)
	g.refresh(true)
}

func (g *gui) onEvent(ev clientcore.Event) {
	g.diag.add(fmt.Sprintf("%s %s %s", ev.Type, ev.Channel, ev.Msg))
	switch ev.Type {
	case clientcore.EventToast:
		if ev.Msg != "" && g.app != nil {
			g.app.SendNotification(fyne.NewNotification("ZZ", ev.Msg))
		}
	case clientcore.EventLogout:
		if g.loggingOut {
			g.loggingOut = false
			g.forceMsg = ""
		} else {
			reason := ev.Msg
			if reason == "" && g.client != nil {
				reason = g.client.LogoutReason()
			}
			g.forceMsg = "已退出登录: " + reason
			g.diag.add("强制下线: " + reason)
		}
		for _, ch := range g.client.Channels() {
			if ch.Listening {
				g.client.DisconnectChannel(ch.View.ChannelID)
			}
		}
		g.mu.Lock()
		g.cardViews = map[string]*cardView{}
		g.cloudBox = map[string]*fyne.Container{}
		g.orderKey = ""
		g.epoch++
		g.mu.Unlock()
		g.cardsBox = nil
		g.statusLabel, g.userLabel, g.countLabel, g.searchEntry = nil, nil, nil, nil
		if g.win != nil {
			g.win.Hide()
		}
		g.showLogin()
	case clientcore.EventState:
		g.refresh(false)
	case clientcore.EventChannels, clientcore.EventChannel:
		g.refresh(true)
	}
}

func (g *gui) stateText(s clientcore.State) string {
	switch s {
	case clientcore.StateConnected:
		return "在线"
	case clientcore.StateConnecting:
		return "连接中…"
	case clientcore.StateReconnecting:
		return "断线重连中(本地端口保持监听)"
	default:
		return "未连接"
	}
}

func findChannel(chans []*clientcore.ChannelStatus, id string) *clientcore.ChannelStatus {
	for i := range chans {
		if chans[i].View.ChannelID == id {
			return chans[i]
		}
	}
	return nil
}

func short(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func fmtBytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d%s", n, units[0])
	}
	return fmt.Sprintf("%.1f%s", f, units[i])
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (g *gui) installTray(chans []*clientcore.ChannelStatus) {
	desk, ok := g.app.(desktop.App)
	if !ok {
		return
	}
	type pair struct {
		id string
		n  int
	}
	var freq []pair
	for id, n := range g.freq {
		freq = append(freq, pair{id, n})
	}
	sort.Slice(freq, func(i, j int) bool { return freq[i].n > freq[j].n })
	if len(freq) > 3 {
		freq = freq[:3]
	}
	var items []*fyne.MenuItem
	listening := 0
	for _, ch := range chans {
		if ch.Listening {
			listening++
		}
	}
	head := fyne.NewMenuItem(fmt.Sprintf("ZZ 通道 · %s · %d 个监听中", g.stateText(g.client.State()), listening), nil)
	head.Disabled = true
	items = append(items, head, fyne.NewMenuItemSeparator())
	for _, f := range freq {
		id := f.id
		ch := findChannel(chans, id)
		label := id
		if ch != nil {
			label = ch.View.Name
			if ch.LocalPort > 0 {
				label += fmt.Sprintf(" 127.0.0.1:%d", ch.LocalPort)
			}
		}
		items = append(items, fyne.NewMenuItem(label, func() {
			if ch != nil && ch.LocalPort > 0 {
				g.win.Clipboard().SetContent(fmt.Sprintf("127.0.0.1:%d", ch.LocalPort))
			}
		}))
	}
	items = append(items,
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("打开主窗口", func() { g.win.Show(); g.win.RequestFocus() }),
		fyne.NewMenuItem("重新连接", func() { g.client.RetryNow() }),
		fyne.NewMenuItem("设置", g.showSettings),
		fyne.NewMenuItem("诊断日志", g.showDiagnostics),
	)
	auto := fyne.NewMenuItem("开机自启", func() {
		g.mu.Lock()
		g.cfg.AutoStart = !g.cfg.AutoStart
		on := g.cfg.AutoStart
		cfg := g.cfg
		g.mu.Unlock()
		_ = saveClientConfig(cfg)
		if err := autoStartFn(on); err != nil {
			g.diag.add("开机自启设置失败: " + err.Error())
		}
		g.refresh(true)
	})
	auto.Checked = g.cfg.AutoStart
	items = append(items,
		auto,
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("退出登录", func() { g.loggingOut = true; g.client.Logout() }),
		fyne.NewMenuItem("退出 ZZ", g.confirmQuit),
	)
	desk.SetSystemTrayMenu(fyne.NewMenu("ZZ", items...))
	desk.SetSystemTrayIcon(g.trayIcon())
}

// confirmQuit 退出整个客户端(与退出登录不同):先确认会停掉多少本地监听。
func (g *gui) confirmQuit() {
	n := 0
	if g.client != nil {
		for _, ch := range g.client.Channels() {
			if ch.Listening {
				n++
			}
		}
	}
	msg := fmt.Sprintf("将停止 %d 个本地端口监听并退出 ZZ。", n)
	if n > 0 {
		msg += "\n正在使用这些端口的工作会被中断。"
	}
	dialog.ShowConfirm("退出 ZZ", msg, func(ok bool) {
		if !ok {
			return
		}
		g.stopAll()
		g.diag.add("退出 ZZ:已停止全部监听")
		g.app.Quit()
	}, g.win)
}

func (g *gui) showSettings() {
	showSettingsDialog(g)
}

func (g *gui) showDiagnostics() {
	showDiagnosticsDialog(g)
}

func (g *gui) showConnString(id string) {
	showConnStringDialog(g, id)
}
