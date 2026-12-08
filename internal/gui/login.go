//go:build cgo

package gui

// C1 登录页:品牌分栏布局(左侧 240 蓝栏、右侧 360 表单列)。
// 设计定稿见 ui/prototype.html C1;这里只做 Fyne 能画出来的部分:
// 纯色、圆角、主题图标,不做渐变/毛玻璃/自绘图标。

import (
	"context"
	"errors"
	"image/color"
	"net"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"zz/internal/buildinfo"
	"zz/internal/clientconfig"
	"zz/internal/clientcore"
	"zz/internal/transport"
)

const (
	loginWinW   float32 = 660
	loginWinH   float32 = 560
	loginBrandW float32 = 240
	loginColW   float32 = 360

	loginFieldH float32 = 38
	loginGap    float32 = 4
)

// 暗色下不能直接复用浅色 tint(会刺眼),这里按主题变体切换。
var (
	colRedTintDark   = color.NRGBA{R: 59, G: 29, B: 29, A: 255}
	colAmberTintDark = color.NRGBA{R: 58, G: 45, B: 24, A: 255}
	colGreenTintDark = color.NRGBA{R: 24, G: 45, B: 33, A: 255}
)

// pickVariant 按当前主题变体选浅色/暗色值。
func pickVariant(v fyne.ThemeVariant, light, dark color.Color) color.Color {
	if v == theme.VariantDark {
		return dark
	}
	return light
}

// fieldRow 是「标签在上、输入框在下」的自定义表单行。
// 用独立控件而非 widget.Form:设计稿的标签在上,且测试可以按 Label 直接取 Entry。
type fieldRow struct {
	widget.BaseWidget

	Label string
	Entry *widget.Entry

	lbl *canvas.Text
}

// fieldLabelColor 返回表单标签的次要文字色:浅色 #6B7280、暗色 #9CA3AF。
func fieldLabelColor() color.Color {
	if fyne.CurrentApp() != nil && fyne.CurrentApp().Settings().ThemeVariant() == theme.VariantDark {
		return color.NRGBA{R: 156, G: 163, B: 175, A: 255}
	}
	return colTextMuted
}

func newFieldLabel(label string) *canvas.Text {
	l := canvas.NewText(label, fieldLabelColor())
	l.TextSize = 12
	return l
}

func newFieldRow(label string, entry *widget.Entry) *fieldRow {
	f := &fieldRow{Label: label, Entry: entry}
	f.lbl = newFieldLabel(label)
	f.ExtendBaseWidget(f)
	return f
}

func (f *fieldRow) CreateRenderer() fyne.WidgetRenderer { return &fieldRowRenderer{row: f} }

type fieldRowRenderer struct {
	row *fieldRow
}

func (r *fieldRowRenderer) Layout(size fyne.Size) {
	lh := r.row.lbl.MinSize().Height
	r.row.lbl.Move(fyne.NewPos(0, 0))
	r.row.lbl.Resize(fyne.NewSize(size.Width, lh))
	top := lh + loginGap
	eh := size.Height - top
	if eh < 0 {
		eh = 0
	}
	r.row.Entry.Move(fyne.NewPos(0, top))
	r.row.Entry.Resize(fyne.NewSize(size.Width, eh))
}

func (r *fieldRowRenderer) MinSize() fyne.Size {
	lh := r.row.lbl.MinSize().Height
	eh := r.row.Entry.MinSize().Height
	if eh < loginFieldH {
		eh = loginFieldH
	}
	w := r.row.lbl.MinSize().Width
	if ew := r.row.Entry.MinSize().Width; ew > w {
		w = ew
	}
	return fyne.NewSize(w, lh+loginGap+eh)
}

func (r *fieldRowRenderer) Refresh() {
	r.row.lbl.Color = fieldLabelColor()
	r.row.lbl.Refresh()
	r.row.Entry.Refresh()
}

func (r *fieldRowRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.row.lbl, r.row.Entry}
}

func (r *fieldRowRenderer) Destroy() {}

// loginCenterLayout 把单列内容锁在 loginColW 宽并水平/垂直居中,
// 内容高于窗口时从顶部开始(宁可裁底部说明也不压输入框)。
type loginCenterLayout struct{ width float32 }

func (l loginCenterLayout) MinSize(objs []fyne.CanvasObject) fyne.Size {
	h := float32(0)
	for _, o := range objs {
		h += o.MinSize().Height
	}
	return fyne.NewSize(l.width, h)
}

func (l loginCenterLayout) Layout(objs []fyne.CanvasObject, size fyne.Size) {
	total := float32(0)
	for _, o := range objs {
		total += o.MinSize().Height
	}
	y := (size.Height - total) / 2
	if y < 0 {
		y = 0
	}
	x := (size.Width - l.width) / 2
	if x < 0 {
		x = 0
	}
	for _, o := range objs {
		h := o.MinSize().Height
		o.Resize(fyne.NewSize(l.width, h))
		o.Move(fyne.NewPos(x, y))
		y += h
	}
}

// bannerBox 是可复用的内联横幅:圆角底色 + 单条可换行文字。
// 登录页的失败提示、指纹来源提示、强制下线提示都用它,不再弹模态对话框。
type bannerBox struct {
	root  *fyne.Container
	bg    *canvas.Rectangle
	label *widget.Label
}

func newBannerBox() *bannerBox {
	bg := canvas.NewRectangle(colRedTint)
	bg.CornerRadius = 8
	label := widget.NewLabel("")
	label.Wrapping = fyne.TextWrapWord
	inner := container.New(layout.NewCustomPaddedLayout(6, 6, 10, 10), label)
	root := container.NewStack(bg, inner)
	root.Hide()
	return &bannerBox{root: root, bg: bg, label: label}
}

func (b *bannerBox) set(text string, importance widget.Importance, bg color.Color) {
	b.bg.FillColor = bg
	b.label.Importance = importance
	b.label.SetText(text)
	b.bg.Refresh()
	b.root.Show()
}

func (b *bannerBox) clear() {
	b.label.SetText("")
	b.root.Hide()
}

// vSpace 生成固定高度的垂直间距(VBox 默认只有 8px 间距,设计稿需要分级留白)。
func vSpace(h float32) fyne.CanvasObject {
	return container.NewGridWrap(fyne.NewSize(1, h), canvas.NewRectangle(color.Transparent))
}

func whiteText(s string, size float32, alpha uint8) *canvas.Text {
	t := canvas.NewText(s, color.NRGBA{R: 255, G: 255, B: 255, A: alpha})
	t.TextSize = size
	return t
}

// showLogin 构建 C1 登录页。窗口固定 660×560,左侧品牌栏、右侧表单列。
// 没有预置值且本机也没配过服务器/指纹时(CI 构建常见),先走强制配置页,不展示登录表单。
func (g *gui) showLogin() {
	if strings.TrimSpace(g.cfg.ServerAddr) == "" || strings.TrimSpace(g.cfg.ServerPin) == "" {
		g.showLoginSetup()
		return
	}

	variant := g.app.Settings().ThemeVariant()
	errBg := pickVariant(variant, colRedTint, colRedTintDark)
	warnBg := pickVariant(variant, colAmberTint, colAmberTintDark)
	greenBg := pickVariant(variant, colGreenTint, colGreenTintDark)

	// ---- 输入 ----
	server := widget.NewEntry()
	server.SetText(g.cfg.ServerAddr)
	server.SetPlaceHolder("如 10.0.0.8:8443")
	pin := widget.NewEntry()
	pin.SetText(g.cfg.ServerPin)
	pin.SetPlaceHolder("服务器证书指纹(SHA-256)")
	pin.AlwaysShowValidationError = true
	user := widget.NewEntry()
	if g.cfg.RememberUser {
		user.SetText(g.cfg.User)
	}
	user.SetPlaceHolder("公司账号")
	pass := widget.NewPasswordEntry()
	pass.SetPlaceHolder("登录密码")
	pass.AlwaysShowValidationError = true

	serverRow := newFieldRow("服务器", server)
	pinRow := newFieldRow("指纹", pin)
	accountRow := newFieldRow("账号", user)
	passRow := newFieldRow("密码", pass)

	remember := newSwitchToggleSized(38, 21, g.cfg.RememberUser, func(b bool) { g.cfg.RememberUser = b })

	// ---- 指纹区:已配置时默认折叠成一行摘要,「更换」展开 ----
	preset := presetPin()
	pinPreset := pinMatchesPreset(g.cfg.ServerPin)
	chipLabel := "✓ 指纹已配置"
	if pinPreset {
		chipLabel = "✓ 指纹已预置"
	}

	sumChip, chipTextObj := newChipText(chipLabel, colSuccess, greenBg)
	sumAddr := widget.NewLabel(g.cfg.ServerAddr)
	sumAddr.TextStyle = fyne.TextStyle{Bold: true}
	collapseBtn := widget.NewButton("收起", nil)
	collapseBtn.Importance = widget.LowImportance
	changeBtn := widget.NewButton("更换", nil)
	changeBtn.Importance = widget.LowImportance
	sumLabel := container.New(layout.NewCustomPaddedLayout(0, 0, 0, 12), newFieldLabel("服务器"))
	summaryRow := container.NewBorder(nil, nil, sumLabel,
		container.NewHBox(sumChip, changeBtn), sumAddr)

	banners := struct {
		force *bannerBox
		hint  *bannerBox
		err   *bannerBox
	}{
		force: newBannerBox(),
		hint:  newBannerBox(),
		err:   newBannerBox(),
	}
	if g.forceMsg != "" {
		banners.force.set(g.forceMsg, widget.WarningImportance, warnBg)
	}

	// 指纹来源说明(只影响展开态)。用户自己配置的指纹不提示,只有「会覆盖安装包预置」
	// 或「与预置不一致」这两种情况需要提醒。
	switch {
	case pinPreset:
		banners.hint.set("修改后将不再使用安装包预置的指纹。", widget.WarningImportance, warnBg)
	case preset != "":
		banners.hint.set("内置指纹与上次保存的不同,可直接使用安装包预置或向管理员确认。", widget.WarningImportance, warnBg)
	}

	// 升级安装包换了预置、而本机还留着旧值时,给一个一键采用新预置的入口。
	usePresetBtn := widget.NewButton("使用安装包预置", nil)
	usePresetBtn.Importance = widget.LowImportance
	usePresetRow := container.NewBorder(nil, nil, nil, usePresetBtn)
	usePresetRow.Hide()
	usePresetBtn.OnTapped = func() {
		pin.SetText(presetPin())
		if a := strings.TrimSpace(clientconfig.DefaultServerAddr); a != "" {
			server.SetText(a)
		}
		pin.SetValidationError(nil)
		server.SetValidationError(nil)
		banners.hint.set("已切换为安装包预置的地址与指纹,确认后直接登录。", widget.SuccessImportance, greenBg)
		chipTextObj.Text = "✓ 指纹已预置"
		chipTextObj.Refresh()
		usePresetRow.Hide()
	}

	expandBox := container.New(layout.NewCustomPaddedVBoxLayout(6))
	collapseRow := container.NewBorder(nil, nil, nil, collapseBtn)
	expandBox.Add(collapseRow)
	expandBox.Add(banners.hint.root)
	if !pinPreset {
		usePresetRow.Show()
	}
	if preset != "" {
		expandBox.Add(usePresetRow)
	}
	expandBox.Add(serverRow)
	expandBox.Add(pinRow)

	var expanded bool
	setExpanded := func(v bool) {
		expanded = v
		if v {
			summaryRow.Hide()
			expandBox.Show()
			if pinPreset {
				pin.Enable()
			}
		} else {
			summaryRow.Show()
			expandBox.Hide()
			if pinPreset {
				pin.Disable()
			}
		}
	}
	changeBtn.OnTapped = func() { setExpanded(true) }
	collapseBtn.OnTapped = func() { setExpanded(false) }
	// 与预置不一致时必须展开,让员工核对;其余情况(含无预置时自己配置的)折叠。
	setExpanded(preset != "" && !pinPreset)

	fingerprintBox := container.New(layout.NewCustomPaddedVBoxLayout(6), summaryRow, expandBox)

	// ---- 记住账号 ----
	remHint := canvas.NewText("只保存账号,不保存密码", fieldLabelColor())
	remHint.TextSize = 11
	rememberRow := container.NewBorder(nil, nil,
		container.NewHBox(container.NewGridWrap(fyne.NewSize(38, 21), remember), widget.NewLabel("记住账号")),
		remHint, nil)

	// ---- 按钮与忙碌态 ----
	loginBtn := widget.NewButton("登录", nil)
	loginBtn.Importance = widget.HighImportance
	loginWrap := container.NewGridWrap(fyne.NewSize(loginColW, 42), loginBtn)

	// 忙碌态:禁用按钮的文案在 Fyne 里会淡到几乎看不清,这里换成同尺寸的
	// 蓝色状态条,点击由 busy 标记拦截,进度条在下方给出活动感。
	busyLabel := whiteText("正在连接 ZZ 服务器…", 14, 255)
	busyLabel.TextStyle = fyne.TextStyle{Bold: true}
	busyRect := canvas.NewRectangle(colBrand)
	busyRect.CornerRadius = 8
	busyWrap := container.NewGridWrap(fyne.NewSize(loginColW, 42),
		container.NewStack(busyRect, container.NewCenter(busyLabel)))
	busyWrap.Hide()

	progress := widget.NewProgressBarInfinite()
	progressWrap := container.NewGridWrap(fyne.NewSize(loginColW, 3), progress)
	progressWrap.Hide()

	var busy bool
	setBusy := func(b bool) {
		busy = b
		if b {
			loginWrap.Hide()
			busyWrap.Show()
			progressWrap.Show()
			server.Disable()
			pin.Disable()
			user.Disable()
			pass.Disable()
			remember.SetDisabled(true)
			return
		}
		loginWrap.Show()
		busyWrap.Hide()
		progressWrap.Hide()
		server.Enable()
		user.Enable()
		pass.Enable()
		remember.SetDisabled(false)
		if !pinPreset || expanded {
			pin.Enable()
		}
	}

	clearErrs := func() {
		banners.err.clear()
		pass.SetValidationError(nil)
		pin.SetValidationError(nil)
	}
	server.OnChanged = func(string) { clearErrs() }
	pin.OnChanged = func(s string) {
		clearErrs()
		if pinMatchesPreset(s) {
			chipTextObj.Text = "✓ 指纹已预置"
		} else {
			chipTextObj.Text = "✓ 指纹已配置"
		}
		chipTextObj.Refresh()
	}
	user.OnChanged = func(string) { clearErrs() }
	pass.OnChanged = func(string) { clearErrs() }

	login := func() {
		if busy {
			return
		}
		clearErrs()
		addr := strings.TrimSpace(server.Text)
		pinText := strings.TrimSpace(pin.Text)
		name := strings.TrimSpace(user.Text)
		if addr == "" || pinText == "" || name == "" || pass.Text == "" {
			banners.err.set("服务器、指纹、账号、密码都要填。", widget.DangerImportance, errBg)
			if pass.Text == "" {
				pass.SetValidationError(errors.New("请输入密码"))
			}
			return
		}
		p, err := transport.ParsePin(pinText)
		if err != nil {
			banners.err.set("指纹格式不对: "+err.Error(), widget.DangerImportance, errBg)
			pin.SetValidationError(errors.New("指纹格式不对"))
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
			banners.err.set(humanErr(err), widget.DangerImportance, errBg)
			return
		}
		g.client = cl
		setBusy(true)
		go func() {
			// 登录整体限时 30s:主备各 8s 叠加也不会让界面长时间无响应。
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := g.client.Login(ctx, name, pass.Text); err != nil {
				he := humanErr(err)
				fyne.Do(func() {
					setBusy(false)
					banners.err.set(he, widget.DangerImportance, errBg)
					pass.SetValidationError(errors.New("登录失败,请核对账号密码"))
				})
				// diag 是测试/调用方观察失败信号的口子,放在 UI 变更之后避免数据竞争。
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

	// ---- 右列内容 ----
	content := container.New(layout.NewCustomPaddedVBoxLayout(6),
		banners.force.root,
		fingerprintBox,
		vSpace(10),
		accountRow,
		vSpace(2),
		passRow,
		vSpace(10),
		rememberRow,
		vSpace(2),
		banners.err.root,
		loginWrap,
		busyWrap,
		progressWrap,
	)

	rightBg := canvas.NewRectangle(zzTheme{}.Color(theme.ColorNameBackground, variant))
	right := container.NewStack(rightBg, container.New(loginCenterLayout{loginColW}, content))

	g.presentLogin(container.NewBorder(nil, nil,
		container.NewGridWrap(fyne.NewSize(loginBrandW, loginWinH), loginBrandColumn()), nil, right))
}

// presentLogin 把登录/配置页放进固定尺寸窗口,并让左侧品牌栏贴到窗口边缘。
func (g *gui) presentLogin(root fyne.CanvasObject) {
	g.presentWindow(root, fyne.NewSize(loginWinW, loginWinH), false)
	if g.win != nil {
		// 品牌栏要贴到窗口边缘,关掉画布默认的 8px 内边距;主窗口再恢复。
		g.win.SetPadded(false)
		g.win.SetFixedSize(true)
	}
}

// loginBrandColumn 构建左侧品牌栏(蓝底白字,底部证书说明与版本号)。
func loginBrandColumn() fyne.CanvasObject {
	title := whiteText("登录内网通道", 21, 255)
	title.TextStyle = fyne.TextStyle{Bold: true}
	brandTop := container.NewVBox(
		brandBadgeTone(46, colWhite, colBrand),
		vSpace(18),
		title,
		vSpace(8),
		whiteText("用公司账号登录", 12, 215),
		whiteText("自动拉取你有权限的通道", 12, 215),
	)
	brandBottom := container.NewVBox(
		whiteText("首次登录自动签发设备证书", 11, 185),
		whiteText("(每账号最多 2 台)", 11, 185),
		whiteText("登录失败 5 次将锁定 10 分钟", 11, 185),
		vSpace(16),
		whiteText("版本 "+buildinfo.Version, 10, 140),
	)
	brandBody := container.NewBorder(nil, brandBottom, nil, nil, brandTop)
	return container.NewStack(
		canvas.NewRectangle(colBrand),
		container.New(layout.NewCustomPaddedLayout(32, 26, 26, 26), brandBody),
	)
}

// showLoginSetup 是「安装包没预置、本机也没配过」时的第一步:
// 只填服务器地址与证书指纹,校验通过并写入 client.yaml 后才进入登录页。
// GitHub Actions 构建不带 -ldflags 预置,员工第一次打开就走这里。
func (g *gui) showLoginSetup() {
	variant := g.app.Settings().ThemeVariant()
	errBg := pickVariant(variant, colRedTint, colRedTintDark)

	server := widget.NewEntry()
	server.SetText(g.cfg.ServerAddr)
	server.SetPlaceHolder("如 10.0.0.8:8443")
	server.AlwaysShowValidationError = true
	pin := widget.NewEntry()
	pin.SetText(g.cfg.ServerPin)
	pin.SetPlaceHolder("64 位十六进制指纹")
	pin.AlwaysShowValidationError = true

	title := canvas.NewText("配置服务器", zzTheme{}.Color(theme.ColorNameForeground, variant))
	title.TextSize = 20
	title.TextStyle = fyne.TextStyle{Bold: true}
	line1 := canvas.NewText("首次使用需要填写管理员提供的服务器地址与证书指纹。", fieldLabelColor())
	line1.TextSize = 12
	line2 := canvas.NewText("保存后写入本机配置,下次启动可直接登录。", fieldLabelColor())
	line2.TextSize = 12

	banner := newBannerBox()
	btn := widget.NewButton("保存并继续", nil)
	btn.Importance = widget.HighImportance
	btnWrap := container.NewGridWrap(fyne.NewSize(loginColW, 42), btn)

	serverRow := newFieldRow("服务器", server)
	pinRow := newFieldRow("指纹", pin)

	clearErrs := func() {
		banner.clear()
		server.SetValidationError(nil)
		pin.SetValidationError(nil)
	}
	server.OnChanged = func(string) { clearErrs() }
	pin.OnChanged = func(string) { clearErrs() }

	save := func() {
		addr := strings.TrimSpace(server.Text)
		pinText := strings.TrimSpace(pin.Text)
		if addr == "" || pinText == "" {
			banner.set("服务器地址和证书指纹都要填。", widget.DangerImportance, errBg)
			if addr == "" {
				server.SetValidationError(errors.New("请输入服务器地址"))
			}
			if pinText == "" {
				pin.SetValidationError(errors.New("请输入证书指纹"))
			}
			return
		}
		if err := validateServerAddr(addr); err != nil {
			banner.set("服务器地址格式不对: "+err.Error(), widget.DangerImportance, errBg)
			server.SetValidationError(errors.New("服务器地址格式不对"))
			return
		}
		if _, err := transport.ParsePin(pinText); err != nil {
			banner.set("指纹格式不对: "+err.Error(), widget.DangerImportance, errBg)
			pin.SetValidationError(errors.New("指纹格式不对"))
			return
		}
		g.cfg.ServerAddr, g.cfg.ServerPin = addr, pinText
		_ = saveClientConfig(g.cfg)
		g.showLogin()
	}
	btn.OnTapped = save
	server.OnSubmitted = func(string) { pin.FocusGained() }
	pin.OnSubmitted = func(string) { save() }

	content := container.New(layout.NewCustomPaddedVBoxLayout(6),
		title,
		vSpace(2),
		line1,
		line2,
		vSpace(12),
		serverRow,
		pinRow,
		vSpace(6),
		banner.root,
		vSpace(2),
		btnWrap,
	)
	rightBg := canvas.NewRectangle(zzTheme{}.Color(theme.ColorNameBackground, variant))
	right := container.NewStack(rightBg, container.New(loginCenterLayout{loginColW}, content))
	g.presentLogin(container.NewBorder(nil, nil,
		container.NewGridWrap(fyne.NewSize(loginBrandW, loginWinH), loginBrandColumn()), nil, right))
}

// validateServerAddr 要求 host:port,端口 1-65535;不在这里做 DNS/连通性检查。
func validateServerAddr(addr string) error {
	host, portText, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || strings.TrimSpace(host) == "" {
		return errors.New("应为 host:port,如 10.0.0.8:8443")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("端口应在 1-65535 之间")
	}
	return nil
}
