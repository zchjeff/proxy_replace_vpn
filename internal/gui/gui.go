//go:build cgo

// Package gui 是员工客户端桌面端(Fyne)。C1–C8:登录、主窗口、连接串、
// 断线重连、托盘、设置、本地诊断、权限吊销。
package gui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"sort"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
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
	ChangePassword(oldPassword, newPassword string) error
	Logout()
	LogoutReason() string
	RetryNow()
	State() clientcore.State
	User() string
	RTT() time.Duration
	ReconnectInfo() (attempt int, next time.Time, reason string)
	Channels() []*clientcore.ChannelStatus
	RefreshChannels()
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
	statusDot   *canvas.Text
	statusBg    *canvas.Rectangle
	userLabel   *widget.Label
	countLabel  *widget.Label
	searchEntry *widget.Entry
	cardsBox    *fyne.Container
	banner      *widget.Label
	bannerWrap  *fyne.Container
	retryBtn    *widget.Button
	notice      *widget.Label
	noticeWrap  *fyne.Container

	mu          sync.Mutex
	cardViews   map[string]*cardView
	cloudBox    map[string]*fyne.Container
	orderKey    string
	cols        int // 通道橱窗当前列数(随窗口宽度自适应 1..3)
	enabled     map[string]bool
	freq        map[string]int
	knownViews  map[string]proto.ChannelView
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
	card            *fyne.Container
	title           *widget.Label
	addr            *canvas.Text // 本地地址,独立成行、加粗(清晰可读)
	meta            *canvas.Text // 协议 · 状态 · 会话/速率
	status          *canvas.Text // 底部状态文字(带彩点)
	stateDot        *canvas.Text // 底部状态彩点
	toggle          *switchToggle
	dot             *canvas.Text // 标题行状态点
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
	a.Settings().SetTheme(zzTheme{})
	g := &gui{
		app: a, cfg: loadClientConfig(), diag: newDiagLog(),
		cardViews: map[string]*cardView{}, cloudBox: map[string]*fyne.Container{},
		enabled: map[string]bool{}, freq: map[string]int{},
	}
	// 托盘必须在 app.Run() 之前第一次安装:Fyne 只在事件循环启动时(runGL 开头)
	// 调用一次 trayStart;若等到登录后才 SetSystemTrayMenu,那次检查早已过去,
	// 原生状态栏(nativeStart)永远不会启动,表现为「系统状态栏一直没有 ZZ 图标」。
	// 这里同步直调、不经 fyne.Do:启动前就在主 goroutine(=主线程)上,延迟入队会再次错过检查点。
	// 未登录灰图标也是 C5 要求的初始态。
	g.applyLoggedOutTray()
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

// presentWindow 用同一个窗口承载页面:首次调用创建窗口,之后原地替换内容并前置。
// 退出登录/重新登录只换内容,不销毁再新建窗口——macOS 上后者会让员工觉得
// 「整个应用退出了」,而且旧窗口会一直挂在 Fyne 的窗口列表里。
func (g *gui) presentWindow(content fyne.CanvasObject, size fyne.Size, hideOnClose bool) {
	if g.win == nil {
		g.win = g.app.NewWindow("ZZ 客户端")
		g.win.CenterOnScreen()
	} else if ov := g.win.Canvas().Overlays(); ov != nil {
		// 换页前关掉上一页遗留的对话框/弹出菜单,否则它们会压在新页面上。
		for ov.Top() != nil {
			ov.Remove(ov.Top())
		}
	}
	if hideOnClose {
		g.win.SetCloseIntercept(func() { g.win.Hide() })
	} else {
		g.win.SetCloseIntercept(nil)
	}
	g.win.Resize(size)
	g.win.SetContent(content)
	g.win.Show()
	g.win.RequestFocus()
}

func (g *gui) showLogin() {
	server := widget.NewEntry()
	server.SetText(g.cfg.ServerAddr)
	server.SetPlaceHolder("ZZ 服务器内网地址,如 10.0.0.8:8443")
	pin := widget.NewEntry()
	pin.SetText(g.cfg.ServerPin)
	pin.SetPlaceHolder("服务器证书指纹(SHA-256)")
	// 安装包预置:指纹命中内置值时置灰只读,员工核对无误直接登录即可;
	// 需要换服务器/换证时点「修改指纹」解锁手填。用户自己填过的值绝不覆盖。
	pinPreset := pinMatchesPreset(g.cfg.ServerPin)
	if pinPreset {
		pin.Disable()
	}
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

	// 预置提示:说明指纹来源,避免员工以为「填不了」是故障。
	hintText := ""
	if pinPreset {
		hintText = "服务器与指纹已预置,核对无误后直接输入账号密码登录;如需更换服务器,点「修改指纹」。"
	} else if presetPin() != "" && strings.TrimSpace(g.cfg.ServerPin) != "" {
		hintText = "注意:安装包内置指纹与上次保存的不同,请向管理员确认后再登录。"
	}
	hint := widget.NewLabel(hintText)
	hint.Wrapping = fyne.TextWrapWord
	hint.Importance = widget.LowImportance
	// 没有提示文字时不占位,避免登录表单中间出现大块空白。
	if hintText == "" {
		hint.Hide()
	}
	// 无强制登出等原因时同样不占位。
	if g.forceMsg == "" {
		msg.Hide()
	}

	// busy 防重复点击;登录期间禁用按钮并内联提示,替代模态"登录中"弹窗。
	var busy bool
	loginBtn := widget.NewButton("登录", nil)
	login := func() {
		if busy {
			return
		}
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
			g.diag.add("登录失败: " + err.Error())
			dialog.ShowError(errors.New(humanErr(err)), g.win)
			return
		}
		g.client = cl
		busy = true
		loginBtn.Disable()
		msg.Show()
		msg.Importance = widget.LowImportance
		msg.SetText("正在连接 ZZ 服务器…")
		go func() {
			// 登录整体限时 30s:避免主备各 8s 叠加后界面长时间无响应;
			// 必须传非 nil ctx——内核 dial() 会 context.WithTimeout(ctx,...)。
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := g.client.Login(ctx, name, pass.Text); err != nil {
				he := humanErr(err)
				// 登录在后台 goroutine 跑,界面更新回主线程。
				fyne.Do(func() {
					msg.Importance = widget.DangerImportance
					msg.SetText(he)
					dialog.ShowError(errors.New(he), g.win)
					busy = false
					loginBtn.Enable()
				})
				// 最后再写 diag:它是测试/调用方观察"登录失败"的信号,
				// 放到所有 UI 变更之后可避免与遍历控件树的数据竞争。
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
			fyne.Do(g.onLoginDone)
		}()
	}
	loginBtn.OnTapped = login
	pass.OnSubmitted = func(string) { login() }

	// 仅当指纹来自安装包预置时,才给出「修改指纹」解锁入口。
	var editPin *widget.Button
	editPin = widget.NewButton("修改指纹", func() {
		pin.Enable()
		pin.Refresh()
		editPin.Hide()
		hint.SetText("请向管理员索取最新指纹后手动填写;填写后将不再使用安装包预置值。")
		hint.Show()
	})
	if !pinPreset {
		editPin.Hide()
	}

	loginBtn.Importance = widget.HighImportance

	// C1:品牌头(固定方形标志 + 标题/副标题),把"这是公司的内网通道客户端"说清楚。
	title := canvas.NewText("登录内网通道", colTextPrimary)
	title.TextSize = 20
	title.TextStyle = fyne.TextStyle{Bold: true}
	subtitle := widget.NewLabelWithStyle("用公司账号登录,自动拉取你有权限的通道", fyne.TextAlignLeading, fyne.TextStyle{})
	subtitle.Importance = widget.LowImportance
	headText := container.NewVBox(title, subtitle)
	header := container.NewBorder(nil, nil,
		container.NewPadded(brandBadge(40)), nil,
		headText,
	)

	form := container.NewVBox(
		header,
		widget.NewSeparator(),
		widget.NewForm(
			widget.NewFormItem("服务器", server),
			widget.NewFormItem("指纹", pin),
			widget.NewFormItem("账号", user),
			widget.NewFormItem("密码", pass),
		),
		hint,
		editPin,
		remember,
		msg,
		loginBtn,
		widget.NewLabel("首次登录自动签发设备证书(每账号最多 2 台);登录失败 5 次锁定 10 分钟。"),
	)
	g.presentWindow(container.NewPadded(form), fyne.NewSize(440, 470), false)
}

func (g *gui) onLoginDone() {
	g.forceMsg = ""
	g.showMain()
}

func (g *gui) showMain() {
	// 应用头:白色应用栏 + 固定尺寸品牌角标 + 标题 + 账号 + 常显操作入口。
	// 品牌角标用 brandBadge(固定尺寸),否则放进 Border 左侧会被挤成窄条。
	logo := brandBadge(38)
	titleText := canvas.NewText("ZZ 通道", colTextPrimary)
	titleText.TextSize = 17
	titleText.TextStyle = fyne.TextStyle{Bold: true}
	subText := canvas.NewText("内网服务接入", colTextMuted)
	subText.TextSize = 11
	titleBox := container.NewVBox(titleText, subText)
	userLabel := widget.NewLabel("")
	// 用户名用上下 Spacer 撑满行高并垂直居中,避免与右侧按钮文字基线错位(HBox 会把子项拉满整行高,标签默认顶对齐)。
	userBox := container.NewVBox(layout.NewSpacer(), userLabel, layout.NewSpacer())
	// 顶部把常用入口平铺显示(设置 / 修改密码 / 诊断 / 退出登录),不再藏进「⋯」。
	// 全部用 LowImportance 的文字按钮,安静不抢眼,也不会把左侧标题挤变形。
	setBtn := widget.NewButton("设置", g.showSettings)
	setBtn.Importance = widget.LowImportance
	passBtn := widget.NewButton("修改密码", g.showChangePassword)
	passBtn.Importance = widget.LowImportance
	diagHdr := widget.NewButton("诊断", g.showDiagnostics)
	diagHdr.Importance = widget.LowImportance
	logoutBtn := widget.NewButton("退出登录", g.doLogout)
	logoutBtn.Importance = widget.LowImportance
	headerInner := container.NewBorder(nil, nil,
		container.NewHBox(logo, titleBox),
		container.NewHBox(userBox, setBtn, passBtn, diagHdr, logoutBtn), nil)
	headerBg := canvas.NewRectangle(colSurface)
	header := container.NewStack(headerBg,
		container.New(layout.NewCustomPaddedLayout(10, 10, 14, 14), headerInner))

	// 状态条:圆角色块说清全局(在线/重连/离线各一色),左右一行放下,不折行。
	status := widget.NewLabel("连接中…")
	status.TextStyle = fyne.TextStyle{Bold: true}
	statusDot := canvas.NewText("●", stateDotColor(clientcore.StateConnecting))
	statusDot.TextSize = 12
	statusBg := canvas.NewRectangle(statusTint(clientcore.StateConnecting))
	statusBg.CornerRadius = 10
	count := widget.NewLabel("")
	count.TextStyle = fyne.TextStyle{Bold: true}
	stripInner := container.NewBorder(nil, nil, container.NewHBox(statusDot, status), count, nil)
	statusStrip := container.NewPadded(container.NewStack(statusBg,
		container.New(layout.NewCustomPaddedLayout(8, 8, 12, 12), stripInner)))

	search := widget.NewEntry()
	search.SetPlaceHolder("搜索通道 / 云 / channel_id")
	search.OnChanged = func(string) { g.rebuildCards() }
	refreshBtn := widget.NewButtonWithIcon("", theme.ViewRefreshIcon(), func() {
		// 手动刷新:先向服务端拉取最新通道(应答由 readLoop 收),再本地重绘。
		if g.client != nil {
			g.client.RefreshChannels()
		}
		g.refresh(true)
	})
	searchRow := container.NewPadded(container.NewBorder(nil, nil, nil, refreshBtn, search))

	banner := widget.NewLabel("")
	banner.Wrapping = fyne.TextWrapWord
	banner.Importance = widget.WarningImportance
	banner.Hide()
	retryBtn := widget.NewButton("立即重试", func() {
		if g.client != nil {
			g.client.RetryNow()
		}
	})
	retryBtn.Importance = widget.HighImportance
	retryBtn.Hide()
	bannerWrap := container.NewVBox(container.NewBorder(nil, nil, banner, retryBtn, nil))

	notice := widget.NewLabel("")
	notice.Wrapping = fyne.TextWrapWord
	notice.Importance = widget.DangerImportance
	notice.Hide()
	noticeWrap := container.NewVBox(notice)

	top := container.NewVBox(header, widget.NewSeparator(), statusStrip, noticeWrap, bannerWrap, searchRow)

	enableBtn := widget.NewButton("全部启用常用", func() { g.enableAll() })
	stopBtn := widget.NewButton("全部停止", func() { g.stopAll() })
	footerInner := container.NewBorder(nil, nil,
		container.NewHBox(enableBtn, stopBtn), nil, nil)
	footerBg := canvas.NewRectangle(colSurface)
	footer := container.NewVBox(widget.NewSeparator(), container.NewStack(footerBg,
		container.New(layout.NewCustomPaddedLayout(8, 8, 14, 14), footerInner)))

	g.mu.Lock()
	g.cardViews = map[string]*cardView{}
	g.cloudBox = map[string]*fyne.Container{}
	g.knownViews = map[string]proto.ChannelView{}
	g.orderKey = ""
	g.mu.Unlock()
	cards := container.NewVBox()
	// 只允许纵向滚动:横向一律靠响应式列宽消化,避免出现横向滚动条和右侧被裁切。
	scroll := container.NewVScroll(cards)
	g.statusLabel = status
	g.statusDot = statusDot
	g.statusBg = statusBg
	g.banner = banner
	g.bannerWrap = bannerWrap
	g.retryBtn = retryBtn
	g.notice = notice
	g.noticeWrap = noticeWrap
	g.userLabel = userLabel
	g.countLabel = count
	g.searchEntry = search
	g.cardsBox = cards
	// 关闭窗口 = 隐藏到托盘,不退出。
	g.presentWindow(container.NewBorder(top, footer, nil, nil, scroll), fyne.NewSize(900, 780), true)

	// 首次进入:恢复上次启用的通道(新通道默认不启用)。
	g.restoreEnabled()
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
				// 周期到点:主动向服务端拉取一次通道视图,再重绘(避免只本地刷新看不到新通道)。
				if g.client != nil {
					g.client.RefreshChannels()
				}
				// 定时器回调在后台 goroutine,重绘回主线程。
				fyne.Do(func() { g.refresh(false) })
			}
		}
	}()
	if g.onMainShown != nil {
		g.onMainShown()
	}
}

// restoreEnabled 登录后恢复上次启用的通道:只启用「上次启用集合 ∩ 当前可见通道」,
// 其余通道(含新接入通道)默认不启用。AutoEnable 关闭时启动全部不启用,但保留记忆。
// 高危通道不特殊过滤:上次开着就恢复(可在设置里关闭该行为)。
func (g *gui) restoreEnabled() {
	c := g.client
	if c == nil {
		return
	}
	g.mu.Lock()
	auto := g.cfg.AutoEnable
	saved := make(map[string]bool, len(g.cfg.EnabledChannels))
	for _, id := range g.cfg.EnabledChannels {
		saved[id] = true
	}
	g.mu.Unlock()

	restored := map[string]bool{}
	if auto {
		for _, ch := range c.Channels() {
			if !saved[ch.View.ChannelID] {
				continue
			}
			restored[ch.View.ChannelID] = true
			if ch.Listening {
				continue
			}
			go func(id string) {
				if _, err := c.ConnectChannel(id); err != nil {
					g.diag.add("恢复启用失败 " + id + ": " + err.Error())
				}
			}(ch.View.ChannelID)
		}
	}
	g.mu.Lock()
	g.enabled = restored
	g.mu.Unlock()
}

// markEnabled/markDisabled/clearEnabled 维护内存启用集合并落盘(client.yaml),
// 让下次启动能恢复本次的启用状态。
func (g *gui) markEnabled(id string) {
	g.mu.Lock()
	g.enabled[id] = true
	g.mu.Unlock()
	g.persistEnabled()
}

func (g *gui) markDisabled(id string) {
	g.mu.Lock()
	delete(g.enabled, id)
	g.mu.Unlock()
	g.persistEnabled()
}

func (g *gui) clearEnabled() {
	g.mu.Lock()
	g.enabled = map[string]bool{}
	g.mu.Unlock()
	g.persistEnabled()
}

// persistEnabled 把当前启用集合写回 cfg.EnabledChannels 并落盘(记住上次启用配置)。
func (g *gui) persistEnabled() {
	g.mu.Lock()
	ids := make([]string, 0, len(g.enabled))
	for id, on := range g.enabled {
		if on {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	g.cfg.EnabledChannels = ids
	cfg := g.cfg
	g.mu.Unlock()
	if err := saveClientConfig(cfg); err != nil {
		g.diag.add("保存启用配置失败: " + err.Error())
	}
}

func (g *gui) enableAll() {
	c := g.client
	if c == nil {
		return
	}
	var toConnect []string
	g.mu.Lock()
	for _, ch := range c.Channels() {
		if ch.Listening || g.isHighRisk(ch.View) {
			continue
		}
		g.enabled[ch.View.ChannelID] = true
		toConnect = append(toConnect, ch.View.ChannelID)
	}
	g.mu.Unlock()
	for _, id := range toConnect {
		go func(id string) {
			if _, err := c.ConnectChannel(id); err != nil {
				g.diag.add("启用失败 " + id + ": " + err.Error())
			}
		}(id)
	}
	g.persistEnabled()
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
	g.clearEnabled()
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
	// 窗口宽度变化时重排列数:触发一次卡片重建。
	if c := g.desiredCols(); c != g.cols {
		g.cols = c
		g.orderKey = ""
	}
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
	if g.statusDot != nil {
		g.statusDot.Color = stateDotColor(state)
		g.statusDot.Refresh()
	}
	if g.statusBg != nil {
		g.statusBg.FillColor = statusTint(state)
		g.statusBg.Refresh()
	}
	if g.banner != nil && g.bannerWrap != nil {
		if state == clientcore.StateReconnecting {
			att, next, _ := c.ReconnectInfo()
			wait := int(time.Until(next).Seconds())
			if wait < 0 {
				wait = 0
			}
			g.banner.SetText(fmt.Sprintf("链路已断开，正在重连（第 %d 次）——约 %d 秒后重试（退避间隔 1→2→4→8→16→30s）。本地端口仍监听，新连接会被立即重置（RST）。", att, wait))
			g.banner.Show()
			if g.retryBtn != nil {
				g.retryBtn.Show()
			}
		} else {
			g.banner.Hide()
			if g.retryBtn != nil {
				g.retryBtn.Hide()
			}
		}
		g.bannerWrap.Refresh()
	}
	g.userLabel.SetText(c.User())
	g.countLabel.SetText(fmt.Sprintf("可用 %d 条(监听 %d 条)", len(chans), listening))
	g.detectRevoked(chans)
	g.rebuildCards()
	for _, ch := range chans {
		if v := g.cardViews[ch.View.ChannelID]; v != nil {
			g.updateCard(v, ch)
		}
	}
	g.installTray(chans)
}

// detectRevoked 对比前后两次的通道集合：服务端下发的通道消失即视为权限被撤销，
// 从列表移除并弹出撤销提示（C8）。首次刷新只建立基线，不误报。
func (g *gui) detectRevoked(chans []*clientcore.ChannelStatus) {
	cur := make(map[string]proto.ChannelView, len(chans))
	for _, ch := range chans {
		cur[ch.View.ChannelID] = ch.View
	}
	var gone []string
	g.mu.Lock()
	for id, v := range g.knownViews {
		if _, ok := cur[id]; !ok {
			gone = append(gone, v.Name)
			delete(g.cardViews, id)
			delete(g.enabled, id)
		}
	}
	g.knownViews = cur
	g.mu.Unlock()
	if len(gone) == 0 {
		return
	}
	g.persistEnabled()
	names := strings.Join(gone, "、")
	g.diag.add("权限撤销: " + names)
	if g.notice != nil {
		g.notice.SetText("权限已撤销：" + names + " · 已从列表移除")
		g.notice.Show()
		if g.noticeWrap != nil {
			g.noticeWrap.Refresh()
		}
	}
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

	counts := map[string]int{}
	for _, ch := range list {
		cloud := ch.View.CloudDisplay
		if cloud == "" {
			cloud = ch.View.Cloud
		}
		counts[cloud]++
	}

	var cur string
	var box *fyne.Container
	for _, ch := range list {
		cloud := ch.View.CloudDisplay
		if cloud == "" {
			cloud = ch.View.Cloud
		}
		if cloud != cur {
			cur = cloud
			cols := g.cols
			if cols < 1 {
				cols = 1
			}
			box = container.NewGridWithColumns(cols)
			g.cloudBox[cloud] = box
			cloudDot := canvas.NewText("●", colBrand)
			cloudDot.TextSize = 9
			head := container.NewBorder(nil, nil,
				container.NewHBox(cloudDot, widget.NewLabelWithStyle(cloud, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})),
				container.NewCenter(newChip(fmt.Sprintf("%d 条", counts[cloud]), colTextMuted, colGrayTint)), nil)
			g.cardsBox.Add(container.NewPadded(head))
			g.cardsBox.Add(box)
		}
		cv, ok := g.cardViews[ch.View.ChannelID]
		if !ok {
			cv = g.newCard(ch.View)
			g.cardViews[ch.View.ChannelID] = cv
		}
		box.Add(container.NewPadded(cv.card))
	}
}

// desiredCols 根据当前窗口宽度决定通道橱窗的列数(1..3)。
// 每列至少约 240px(扣掉滚动条与两侧留白),既保证卡片里的地址/按钮不被挤,
// 也保证整行宽度不超过可视区——原来按 200px、上限 4 会算多列导致横向溢出。
func (g *gui) desiredCols() int {
	var w float32
	if g.win != nil {
		w = g.win.Canvas().Size().Width
	}
	cols := int((w - 56) / 240)
	if cols < 1 {
		cols = 1
	}
	if cols > 3 {
		cols = 3
	}
	return cols
}

func (g *gui) searchText() string {
	if g.searchEntry != nil {
		return g.searchEntry.Text
	}
	return ""
}

func (g *gui) newCard(v proto.ChannelView) *cardView {
	dot := canvas.NewText("●", dotColor(false, false))
	dot.TextSize = 8
	title := widget.NewLabelWithStyle(v.Name, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	title.Truncation = fyne.TextTruncateEllipsis
	protoName := "TCP"
	if v.Proto == "udp" {
		protoName = "UDP"
	}
	chipFg, chipBg := colBrand, colBlueTint
	if v.Proto == "udp" {
		chipFg, chipBg = colIndigo, colIndigoTint
	}
	chips := container.NewHBox(newChip(protoName, chipFg, chipBg))
	if g.isHighRisk(v) {
		chips.Add(newChip("高危", colError, colRedTint))
	}
	sw := newSwitchToggle(false, func(on bool) { g.onToggle(v.ChannelID, on) })
	// 标题行:左侧状态点,中间名称(占满剩余宽度,过长才省略为 …),右侧协议胶囊与开关。
	// 注意:名称必须放在 Border 的 center,放进 HBox 会被压成「…」。
	top := container.NewBorder(nil, nil, dot, container.NewHBox(chips, sw), title)

	// 地址独立成行、加粗深色,是卡片里最先要看清的信息。
	addr := canvas.NewText("127.0.0.1:—", colTextPrimary)
	addr.TextSize = 13
	addr.TextStyle = fyne.TextStyle{Bold: true}
	// 次行说明:协议 · 状态 · 会话/速率,用可读的次级灰,不再挤进地址行。
	meta := canvas.NewText(protoName+" · 已停止", colTextMuted)
	meta.TextSize = 10
	// 底栏:彩点 + 状态文字,右侧两个操作按钮。
	stateDot := canvas.NewText("●", colFaint)
	stateDot.TextSize = 7
	status := canvas.NewText("未连接", colFaint)
	status.TextSize = 10
	open := widget.NewButton("连接串", func() { g.showConnString(v.ChannelID) })
	open.Importance = widget.LowImportance
	copyBtn := widget.NewButton("复制地址", func() { g.copyPort(v.ChannelID) })
	copyBtn.Importance = widget.LowImportance
	footer := container.NewBorder(nil, nil,
		container.NewHBox(stateDot, status), container.NewHBox(copyBtn, open), nil)

	body := container.New(layout.NewCustomPaddedVBoxLayout(4), top, addr, meta, widget.NewSeparator(), footer)
	inner := container.New(layout.NewCustomPaddedLayout(10, 10, 12, 12), body)

	// 卡片背景:白底 + 圆角 + 细描边 + 轻投影。widget.Card 的底色取主题 Background
	// (#F7F8FA)与页面同色,卡片会“融进”背景、没有白卡层次,所以这里自绘。
	bg := canvas.NewRectangle(colSurface)
	bg.CornerRadius = 12
	bg.StrokeColor = colBorder
	bg.StrokeWidth = 1
	bg.Shadow = canvas.Shadow{
		Color:      color.NRGBA{R: 16, G: 24, B: 40, A: 20},
		BlurRadius: 12,
		Offset:     fyne.NewPos(0, 3),
		Variant:    canvas.BoxShadow,
	}
	card := container.NewStack(bg, inner)
	return &cardView{card: card, title: title, addr: addr, meta: meta, status: status, stateDot: stateDot, toggle: sw, dot: dot}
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
	online := true
	if g.client != nil {
		online = g.client.State() == clientcore.StateConnected
	}
	if cv.addr != nil {
		cv.addr.Text = "127.0.0.1:" + port
		cv.addr.Refresh()
	}
	word := "已停止"
	stColor := colFaint
	tail := rate
	if ch.Listening {
		if online {
			word = "监听中"
			stColor = colSuccess
			tail = fmt.Sprintf(" · %d 会话%s", ch.Sessions.Load(), rate)
		} else {
			word = "暂不可用"
			stColor = colWarning
		}
	}
	if cv.meta != nil {
		cv.meta.Text = protoName + " · " + word + tail
		cv.meta.Refresh()
	}
	if cv.status != nil {
		st := word
		if ch.Error != "" {
			st = short(ch.Error, 40)
			stColor = colError
		}
		cv.status.Text = st
		cv.status.Color = stColor
		cv.status.Refresh()
	}
	if cv.stateDot != nil {
		cv.stateDot.Color = stColor
		cv.stateDot.Refresh()
	}
	if cv.toggle != nil {
		cv.toggle.SetOn(ch.Listening)
	}
	if cv.dot != nil {
		cv.dot.Color = dotColor(ch.Listening, online)
		cv.dot.Refresh()
	}
	cv.card.Refresh()
}

// onToggle 处理通道行开关:开=连接,关=断开;高危通道开启需二次确认。
func (g *gui) onToggle(channelID string, on bool) {
	c := g.client
	if c == nil {
		return
	}
	if !on {
		c.DisconnectChannel(channelID)
		g.markDisabled(channelID)
		g.diag.add("停止监听: " + channelID)
		g.refresh(true)
		return
	}
	ch := findChannel(c.Channels(), channelID)
	if ch != nil && g.isHighRisk(ch.View) {
		dialog.ShowConfirm("确认开启高危通道",
			"该通道疑似 SSH/跳板等高风险访问("+ch.View.Name+"),确认在本机开启本地端口?",
			func(ok bool) {
				if ok {
					g.connectChannel(channelID)
				} else if v := g.cardViews[channelID]; v != nil {
					v.toggle.SetOn(false)
				}
			}, g.win)
		return
	}
	g.connectChannel(channelID)
}

func (g *gui) connectChannel(channelID string) {
	c := g.client
	if c == nil {
		return
	}
	g.freq[channelID]++
	if _, err := c.ConnectChannel(channelID); err != nil {
		g.diag.add("连接失败 " + channelID + ": " + err.Error())
		if v := g.cardViews[channelID]; v != nil {
			v.toggle.SetOn(false)
		}
		dialog.ShowError(errors.New(humanErr(err)), g.win)
		return
	}
	g.markEnabled(channelID)
	g.diag.add("开始监听: " + channelID)
	g.refresh(true)
}

// copyPort 把通道的本地端口复制到剪贴板,并给一条可见反馈(替代托盘静默复制)。
func (g *gui) copyPort(channelID string) {
	if g.client == nil {
		return
	}
	ch := findChannel(g.client.Channels(), channelID)
	if ch == nil || ch.LocalPort == 0 {
		return
	}
	addr := fmt.Sprintf("127.0.0.1:%d", ch.LocalPort)
	if g.win != nil {
		g.win.Clipboard().SetContent(addr)
	}
	g.diag.add("已复制: " + addr)
	if g.app != nil {
		g.app.SendNotification(fyne.NewNotification("ZZ", "已复制 "+addr))
	}
}

// onEvent 接收内核推送(来自内核 goroutine);界面改动统一投递到主线程执行,
// 否则 macOS 上换页/新建窗口会触发 AppKit 异常,表现为「点退出登录后应用直接没了」。
func (g *gui) onEvent(ev clientcore.Event) {
	g.diag.add(fmt.Sprintf("%s %s %s", ev.Type, ev.Channel, ev.Msg))
	fyne.Do(func() { g.handleEvent(ev) })
}

func (g *gui) handleEvent(ev clientcore.Event) {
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
		if c := g.client; c != nil {
			for _, ch := range c.Channels() {
				if ch.Listening {
					c.DisconnectChannel(ch.View.ChannelID)
				}
			}
		}
		g.mu.Lock()
		g.cardViews = map[string]*cardView{}
		g.cloudBox = map[string]*fyne.Container{}
		g.knownViews = map[string]proto.ChannelView{}
		g.orderKey = ""
		g.epoch++
		g.mu.Unlock()
		g.cardsBox = nil
		g.statusLabel, g.userLabel, g.countLabel, g.searchEntry = nil, nil, nil, nil
		// 原地换回登录页(不隐藏/重建窗口),托盘同步切成「未登录」。
		g.showLogin()
		g.installLoggedOutTray()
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

// humanErr 把跨端错误码翻译成面向用户的中文提示,并保留错误码便于对账/报障。
// 非 ZZ 错误(不含错误码)原样返回,避免吞掉信息。
func humanErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	code := ""
	for _, c := range []string{"E4001", "E1001", "E1003", "E2002", "E2010", "E2011", "E3001"} {
		if strings.Contains(msg, c) {
			code = c
			break
		}
	}
	if code == "" {
		return msg
	}
	hint := map[string]string{
		"E1001": "连不上服务器:请确认已连公司内网/VPN,并核对服务器地址与指纹。",
		"E1003": "账号或密码不对,或尝试过于频繁被临时锁定;请稍后再试或联系管理员。",
		"E2002": "本机端口被占用:可在「连接串」里点「端口冲突?换一个」自动顺延。",
		"E2010": "云端 agent 暂无可用配置:等控制台重新下发后再试。",
		"E2011": "通道目标超出白名单被 agent 拒绝:请联系管理员调整 allowed/cap。",
		"E3001": "连不上云端 agent:请稍后重试,或在控制台查看隧道状态。",
		"E4001": "本地端口冲突:请换一个本地端口。",
	}[code]
	if hint == "" {
		return msg
	}
	return hint + "(" + code + ")"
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

// loggedOutTrayMenu 构造未登录态托盘菜单:不再显示通道/监听信息,
// 只留「打开登录窗口 / 退出 ZZ」,避免托盘还挂着已失效的旧通道。
func (g *gui) loggedOutTrayMenu() *fyne.Menu {
	head := fyne.NewMenuItem("ZZ 通道 · 未登录", nil)
	head.Disabled = true
	open := fyne.NewMenuItem("打开登录窗口", func() {
		if g.win != nil {
			g.win.Show()
			g.win.RequestFocus()
		}
	})
	quit := fyne.NewMenuItem("退出 ZZ", g.confirmQuit)
	return fyne.NewMenu("ZZ", head, fyne.NewMenuItemSeparator(), open, quit)
}

// applyLoggedOutTray 在当前 goroutine 直接安装未登录托盘(不延迟)。
// 启动时必须在 app.Run() 之前、主线程上调用:这是让 Fyne 在事件循环启动时
// 触发 trayStart、真正创建状态栏图标的关键;若包进 fyne.Do 延后执行会错过检查点。
func (g *gui) applyLoggedOutTray() {
	desk, ok := g.app.(desktop.App)
	if !ok {
		return
	}
	desk.SetSystemTrayMenu(g.loggedOutTrayMenu())
	desk.SetSystemTrayIcon(trayOff)
}

// installLoggedOutTray 运行时(退出登录后)把托盘切成未登录态。
// 此时事件循环已运行、托盘已启动,只需刷新菜单/图标,故用 fyne.Do 回主线程。
func (g *gui) installLoggedOutTray() {
	if _, ok := g.app.(desktop.App); !ok {
		return
	}
	fyne.Do(g.applyLoggedOutTray)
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
		// 托盘菜单回调跑在 systray 自己的线程上,界面操作必须投递回主线程。
		fyne.NewMenuItem("打开主窗口", func() {
			fyne.Do(func() {
				if g.win != nil {
					g.win.Show()
					g.win.RequestFocus()
				}
			})
		}),
		fyne.NewMenuItem("重新连接", func() {
			if c := g.client; c != nil {
				c.RetryNow()
			}
		}),
		fyne.NewMenuItem("设置", func() { fyne.Do(g.showSettings) }),
		fyne.NewMenuItem("诊断日志", func() { fyne.Do(g.showDiagnostics) }),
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
		fyne.Do(func() { g.refresh(true) })
	})
	auto.Checked = g.cfg.AutoStart
	items = append(items,
		auto,
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("退出登录", func() { fyne.Do(g.doLogout) }),
		fyne.NewMenuItem("退出 ZZ", func() { fyne.Do(g.confirmQuit) }),
	)
	menu := fyne.NewMenu("ZZ", items...)
	// Fyne 2.8 的 SetSystemTrayMenu 首次调用会在调用方 goroutine 上同步创建隐藏的
	// SystrayMonitor 窗口;installTray 经刷新链路多由登录/事件/定时器 goroutine 触发,
	// 直接调用会触发 macOS AppKit "NSWindow should only be instantiated on the main
	// thread" 异常而崩溃整个进程。Fyne 的窗口类兼容层不覆盖此路径,故统一用 fyne.Do
	// 调度到主线程执行(从主线程调用只是入队,从 goroutine 调用会正确排队)。
	fyne.Do(func() {
		desk.SetSystemTrayMenu(menu)
		desk.SetSystemTrayIcon(g.trayIcon())
	})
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

// doLogout 主动退出登录(与退出 ZZ 不同):只回登录页,不停掉托盘进程。
func (g *gui) doLogout() {
	if g.client == nil {
		return
	}
	g.loggingOut = true
	g.client.Logout()
}

// showOverflow 打开应用头「⋯」溢出菜单:设置 / 诊断 / 退出登录。
func (g *gui) showOverflow() {
	if g.win == nil {
		return
	}
	menu := fyne.NewMenu("",
		fyne.NewMenuItem("设置", g.showSettings),
		fyne.NewMenuItem("修改密码", g.showChangePassword),
		fyne.NewMenuItem("诊断", g.showDiagnostics),
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("退出登录", g.doLogout),
	)
	pop := widget.NewPopUpMenu(menu, g.win.Canvas())
	sz := g.win.Canvas().Size()
	pop.ShowAtPosition(fyne.NewPos(sz.Width-180, 60))
}

func (g *gui) showSettings() {
	showSettingsDialog(g)
}

func (g *gui) showChangePassword() {
	showChangePasswordDialog(g)
}

func (g *gui) showDiagnostics() {
	showDiagnosticsDialog(g)
}

func (g *gui) showConnString(id string) {
	showConnStringDialog(g, id)
}
