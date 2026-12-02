//go:build cgo

package gui

import (
	"image/color"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

// 设计语言色板:与 ui/prototype.html 和 theme.go 保持一致。
// 这里集中声明,主窗口/登录/托盘的细节控件都从这里取色。
var (
	colBrand       = color.NRGBA{R: 37, G: 99, B: 235, A: 255}   // 品牌蓝 #2563EB
	colSuccess     = color.NRGBA{R: 22, G: 163, B: 74, A: 255}   // 成功绿 #16A34A
	colWarning     = color.NRGBA{R: 217, G: 119, B: 6, A: 255}   // 警告琥珀 #D97706
	colError       = color.NRGBA{R: 220, G: 38, B: 38, A: 255}   // 错误红 #DC2626
	colTextPrimary = color.NRGBA{R: 31, G: 41, B: 55, A: 255}    // 正文 #1F2937
	colTextMuted   = color.NRGBA{R: 107, G: 114, B: 128, A: 255} // 次要 #6B7280
	colFaint       = color.NRGBA{R: 154, G: 163, B: 173, A: 255} // 更淡 #9AA3AD
	colBorder      = color.NRGBA{R: 229, G: 233, B: 240, A: 255} // 边框 #E5E9F0
	colSurface     = color.NRGBA{R: 255, G: 255, B: 255, A: 255} // 卡片 #FFFFFF
	colBg          = color.NRGBA{R: 247, G: 248, B: 250, A: 255} // 背景 #F7F8FA
	colBlueTint    = color.NRGBA{R: 239, G: 244, B: 255, A: 255}
	colIndigo      = color.NRGBA{R: 99, G: 102, B: 241, A: 255} // 协议紫 #6366F1
	colIndigoTint  = color.NRGBA{R: 238, G: 240, B: 255, A: 255}
	colGreenTint   = color.NRGBA{R: 236, G: 253, B: 243, A: 255}
	colAmberTint   = color.NRGBA{R: 255, G: 247, B: 230, A: 255}
	colRedTint     = color.NRGBA{R: 254, G: 242, B: 242, A: 255}
	colGrayTint    = color.NRGBA{R: 241, G: 243, B: 247, A: 255}
	colSwitchOff   = color.NRGBA{R: 209, G: 213, B: 219, A: 255}
	colWhite       = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
)

// dotColor 返回通道行状态点的颜色:监听中在线=绿,监听中但链路断=琥珀,未监听=灰。
func dotColor(listening, online bool) color.Color {
	if listening {
		if online {
			return colSuccess
		}
		return colWarning
	}
	return colFaint
}

// newChip 画一个圆角胶囊标签(协议、高危等)。Fyne 无原生 chip,用矩形垫底。
func newChip(text string, fg, bg color.Color) fyne.CanvasObject {
	obj, _ := newChipText(text, fg, bg)
	return obj
}

// newChipText 额外返回胶囊里的文字对象,调用方需要就地改文案时用(如指纹来源变化)。
func newChipText(text string, fg, bg color.Color) (fyne.CanvasObject, *canvas.Text) {
	bgRect := canvas.NewRectangle(bg)
	bgRect.CornerRadius = 9
	t := canvas.NewText(text, fg)
	t.TextSize = 11
	t.TextStyle = fyne.TextStyle{Bold: true}
	return container.NewStack(bgRect, container.NewCenter(t)), t
}

// brandBadge 画固定尺寸的圆角方形品牌标志(如登录页的 "ZZ")。
// 用 GridWrap 锁死尺寸,避免放进 Border 左侧时被纵向拉成一条长条。
func brandBadge(size float32) fyne.CanvasObject {
	return brandBadgeTone(size, colBrand, colWhite)
}

// brandBadgeTone 是 brandBadge 的配色版本:登录页蓝底需要「白底蓝字」的反色标志。
func brandBadgeTone(size float32, bg, fg color.Color) fyne.CanvasObject {
	rect := canvas.NewRectangle(bg)
	rect.CornerRadius = size * 0.32
	t := canvas.NewText("ZZ", fg)
	t.TextSize = size * 0.4
	t.TextStyle = fyne.TextStyle{Bold: true}
	inner := container.NewStack(rect, container.NewCenter(t))
	return container.NewCenter(container.NewGridWrap(fyne.NewSize(size, size), inner))
}

// switchToggle 是自定义的开关控件:Fyne widget 包没有原生 switch,
// 这里用矩形轨道 + 圆形滑块实现,支持被 test.Tap 驱动的点击切换。
type switchToggle struct {
	widget.BaseWidget
	On        bool
	onChanged func(bool)
	w         float32
	h         float32
	disabled  bool
}

func newSwitchToggle(on bool, onChanged func(bool)) *switchToggle {
	return newSwitchToggleSized(44, 24, on, onChanged)
}

// newSwitchToggleSized 允许调用方指定尺寸(登录页用 38×21,通道卡片沿用 44×24)。
func newSwitchToggleSized(w, h float32, on bool, onChanged func(bool)) *switchToggle {
	s := &switchToggle{On: on, onChanged: onChanged, w: w, h: h}
	s.ExtendBaseWidget(s)
	return s
}

// Tapped 点击切换开关并回调。控件默认宽度较小,点哪都算。
func (s *switchToggle) Tapped(*fyne.PointEvent) {
	if s.disabled {
		return
	}
	s.On = !s.On
	s.Refresh()
	if s.onChanged != nil {
		s.onChanged(s.On)
	}
}

// SetDisabled 置灰并忽略点击(登录中表单禁用态),不改变当前开关值。
func (s *switchToggle) SetDisabled(d bool) {
	if s.disabled == d {
		return
	}
	s.disabled = d
	s.Refresh()
}

// SetOn 仅同步显示状态,不触发回调(用于刷新链路状态时回填)。
func (s *switchToggle) SetOn(on bool) {
	if s.On == on {
		return
	}
	s.On = on
	s.Refresh()
}

func (s *switchToggle) MinSize() fyne.Size {
	return fyne.NewSize(s.width(), s.height())
}

func (s *switchToggle) width() float32 {
	if s.w <= 0 {
		return 44
	}
	return s.w
}

func (s *switchToggle) height() float32 {
	if s.h <= 0 {
		return 24
	}
	return s.h
}

func (s *switchToggle) CreateRenderer() fyne.WidgetRenderer {
	track := canvas.NewRectangle(colSwitchOff)
	track.CornerRadius = 12
	knob := canvas.NewCircle(color.NRGBA{R: 255, G: 255, B: 255, A: 255})
	return &switchRenderer{toggle: s, track: track, knob: knob}
}

type switchRenderer struct {
	toggle *switchToggle
	track  *canvas.Rectangle
	knob   *canvas.Circle
}

func (r *switchRenderer) Layout(size fyne.Size) {
	r.track.Resize(size)
	r.track.CornerRadius = size.Height / 2
	h := size.Height - 6
	if h < 0 {
		h = 0
	}
	r.knob.Resize(fyne.NewSize(h, h))
	y := (size.Height - h) / 2
	var x float32
	switch {
	case r.toggle.disabled:
		if r.toggle.On {
			x = size.Width - h - 3
		} else {
			x = 3
		}
		r.track.FillColor = colGrayTint
		r.knob.FillColor = colBorder
	case r.toggle.On:
		x = size.Width - h - 3
		r.track.FillColor = colSuccess
		r.knob.FillColor = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	default:
		x = 3
		r.track.FillColor = colSwitchOff
		r.knob.FillColor = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	}
	r.knob.Move(fyne.NewPos(x, y))
	r.track.Refresh()
	r.knob.Refresh()
}

func (r *switchRenderer) MinSize() fyne.Size {
	return fyne.NewSize(r.toggle.width(), r.toggle.height())
}

func (r *switchRenderer) Refresh() {
	r.Layout(r.toggle.Size())
	canvas.Refresh(r.toggle)
}

func (r *switchRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.track, r.knob}
}

func (r *switchRenderer) Destroy() {}

// currentVariant 返回当前主题明暗,用于给自绘控件挑浅/深色。
func currentVariant() fyne.ThemeVariant {
	if fyne.CurrentApp() != nil {
		return fyne.CurrentApp().Settings().ThemeVariant()
	}
	return theme.VariantLight
}

// surfaceColor 返回卡片/面板底色:浅色纯白,暗色取深灰,避免暗色下白块刺眼。
func surfaceColor() color.Color {
	return pickVariant(currentVariant(), colSurface, color.NRGBA{R: 33, G: 37, B: 45, A: 255})
}

// textPrimaryColor 正文主色:浅色深灰、暗色浅灰,避免暗色下看不见。
func textPrimaryColor() color.Color {
	return pickVariant(currentVariant(), colTextPrimary, color.NRGBA{R: 229, G: 231, B: 235, A: 255})
}

// textMutedColor 次级文字色,同样做明暗适配。
func textMutedColor() color.Color {
	return pickVariant(currentVariant(), colTextMuted, color.NRGBA{R: 156, G: 163, B: 175, A: 255})
}

// paneBorderColor 返回面板描边色,暗色下用更深的灰线。
func paneBorderColor() color.Color {
	return pickVariant(currentVariant(), colBorder, color.NRGBA{R: 55, G: 61, B: 72, A: 255})
}

// rowHoverColor 返回列表行悬停底色,只做很轻的提亮。
func rowHoverColor() color.Color {
	return pickVariant(currentVariant(), color.NRGBA{R: 250, G: 251, B: 255, A: 255}, color.NRGBA{R: 40, G: 45, B: 55, A: 255})
}

// hoverRow 是带悬停底色的行容器。Fyne 没有原生 hover,这里用自定义控件包一层:
// 背景矩形铺底,内容容器铺在上面,鼠标进入时把底色换成 hover 色。
type hoverRow struct {
	widget.BaseWidget

	content fyne.CanvasObject
	bg      *canvas.Rectangle
	base    color.Color
	hover   color.Color
}

func newHoverRow(content fyne.CanvasObject, base, hover color.Color) *hoverRow {
	r := &hoverRow{content: content, bg: canvas.NewRectangle(base), base: base, hover: hover}
	r.ExtendBaseWidget(r)
	return r
}

func (r *hoverRow) CreateRenderer() fyne.WidgetRenderer {
	return &hoverRowRenderer{row: r}
}

func (r *hoverRow) MouseIn(*desktop.MouseEvent) {
	r.bg.FillColor = r.hover
	r.bg.Refresh()
}

func (r *hoverRow) MouseOut() {
	r.bg.FillColor = r.base
	r.bg.Refresh()
}

func (r *hoverRow) Cursor() desktop.Cursor { return desktop.DefaultCursor }

type hoverRowRenderer struct {
	row *hoverRow
}

func (r *hoverRowRenderer) MinSize() fyne.Size {
	return r.row.content.MinSize()
}

func (r *hoverRowRenderer) Layout(size fyne.Size) {
	r.row.bg.Resize(size)
	r.row.bg.Move(fyne.NewPos(0, 0))
	r.row.content.Resize(size)
	r.row.content.Move(fyne.NewPos(0, 0))
}

func (r *hoverRowRenderer) Refresh() {
	r.row.bg.FillColor = r.row.base
	r.Layout(r.row.Size())
	canvas.Refresh(r.row)
}

func (r *hoverRowRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.row.bg, r.row.content}
}

func (r *hoverRowRenderer) Destroy() {}

// hSpace 生成一段固定宽度的水平留白,弥补 HBox 间距在自绘行里不够明显的问题。
func hSpace(w float32) fyne.CanvasObject {
	sp := canvas.NewRectangle(color.Transparent)
	sp.SetMinSize(fyne.NewSize(w, 1))
	return sp
}

// avatarBadge 画一个圆形账号头像(品牌蓝浅底 + 首字),放在顶部账号名前。
func avatarBadge(size float32, initial string) fyne.CanvasObject {
	bg := canvas.NewRectangle(colBlueTint)
	bg.CornerRadius = size / 2
	t := canvas.NewText(initial, colBrand)
	t.TextSize = size * 0.42
	t.TextStyle = fyne.TextStyle{Bold: true}
	inner := container.NewStack(bg, container.NewCenter(t))
	return container.NewCenter(container.NewGridWrap(fyne.NewSize(size, size), inner))
}

// initialOf 取字符串首个字符作为头像文字,空串回退到 "Z"。
func initialOf(s string) string {
	for _, r := range s {
		return string(r)
	}
	return "Z"
}

// linkButton 是行内紧凑操作入口(可选图标 + 文字),高度约 22,悬停时浅底加深文字。
// Fyne 原生 widget.Button 最小高度约 40,放进两行列表会把行撑高,这里自绘一个轻量版本。
type linkButton struct {
	widget.BaseWidget

	text  string
	icon  fyne.Resource
	onTap func()

	bg    *canvas.Rectangle
	hover bool
}

func newLinkButton(text string, icon fyne.Resource, onTap func()) *linkButton {
	b := &linkButton{text: text, icon: icon, onTap: onTap}
	b.bg = canvas.NewRectangle(color.Transparent)
	b.bg.CornerRadius = 6
	b.ExtendBaseWidget(b)
	return b
}

func (b *linkButton) CreateRenderer() fyne.WidgetRenderer {
	r := &linkButtonRenderer{btn: b, bg: b.bg}
	items := make([]fyne.CanvasObject, 0, 2)
	if b.icon != nil {
		ic := canvas.NewImageFromResource(b.icon)
		ic.FillMode = canvas.ImageFillContain
		ic.SetMinSize(fyne.NewSize(13, 13))
		r.icon = ic
		items = append(items, ic)
	}
	r.label = canvas.NewText(b.text, textMutedColor())
	r.label.TextSize = 12
	items = append(items, r.label)
	r.row = container.NewHBox(items...)
	return r
}

func (b *linkButton) Tapped(*fyne.PointEvent) {
	if b.onTap != nil {
		b.onTap()
	}
}

func (b *linkButton) MouseIn(*desktop.MouseEvent) {
	b.hover = true
	b.Refresh()
}

func (b *linkButton) MouseOut() {
	b.hover = false
	b.Refresh()
}

func (b *linkButton) Cursor() desktop.Cursor { return desktop.PointerCursor }

type linkButtonRenderer struct {
	btn   *linkButton
	bg    *canvas.Rectangle
	row   *fyne.Container
	icon  fyne.CanvasObject
	label *canvas.Text
}

const linkBtnPadX, linkBtnPadY float32 = 7, 3

func (r *linkButtonRenderer) MinSize() fyne.Size {
	s := r.row.MinSize()
	return fyne.NewSize(s.Width+2*linkBtnPadX, s.Height+2*linkBtnPadY)
}

func (r *linkButtonRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	r.bg.Move(fyne.NewPos(0, 0))
	r.row.Resize(fyne.NewSize(size.Width-2*linkBtnPadX, size.Height-2*linkBtnPadY))
	r.row.Move(fyne.NewPos(linkBtnPadX, linkBtnPadY))
}

func (r *linkButtonRenderer) Refresh() {
	if r.btn.hover {
		r.bg.FillColor = rowHoverColor()
		r.label.Color = textPrimaryColor()
	} else {
		r.bg.FillColor = color.Transparent
		r.label.Color = textMutedColor()
	}
	r.bg.Refresh()
	r.label.Refresh()
	r.Layout(r.btn.Size())
}

func (r *linkButtonRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.bg, r.row}
}

func (r *linkButtonRenderer) Destroy() {}
