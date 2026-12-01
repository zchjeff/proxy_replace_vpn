//go:build cgo

package gui

import (
	"image/color"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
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
	bgRect := canvas.NewRectangle(bg)
	bgRect.CornerRadius = 9
	t := canvas.NewText(text, fg)
	t.TextSize = 11
	t.TextStyle = fyne.TextStyle{Bold: true}
	return container.NewStack(bgRect, container.NewCenter(t))
}

// brandBadge 画固定尺寸的圆角方形品牌标志(如登录页的 "ZZ")。
// 用 GridWrap 锁死尺寸,避免放进 Border 左侧时被纵向拉成一条长条。
func brandBadge(size float32) fyne.CanvasObject {
	rect := canvas.NewRectangle(colBrand)
	rect.CornerRadius = size * 0.32
	t := canvas.NewText("ZZ", colWhite)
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
}

func newSwitchToggle(on bool, onChanged func(bool)) *switchToggle {
	s := &switchToggle{On: on, onChanged: onChanged}
	s.ExtendBaseWidget(s)
	return s
}

// Tapped 点击切换开关并回调。控件默认宽度较小,点哪都算。
func (s *switchToggle) Tapped(*fyne.PointEvent) {
	s.On = !s.On
	s.Refresh()
	if s.onChanged != nil {
		s.onChanged(s.On)
	}
}

// SetOn 仅同步显示状态,不触发回调(用于刷新链路状态时回填)。
func (s *switchToggle) SetOn(on bool) {
	if s.On == on {
		return
	}
	s.On = on
	s.Refresh()
}

func (s *switchToggle) MinSize() fyne.Size { return fyne.NewSize(44, 24) }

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
	if r.toggle.On {
		x = size.Width - h - 3
		r.track.FillColor = colSuccess
	} else {
		x = 3
		r.track.FillColor = colSwitchOff
	}
	r.knob.Move(fyne.NewPos(x, y))
	r.track.Refresh()
	r.knob.Refresh()
}

func (r *switchRenderer) MinSize() fyne.Size { return fyne.NewSize(44, 24) }

func (r *switchRenderer) Refresh() {
	r.Layout(r.toggle.Size())
	canvas.Refresh(r.toggle)
}

func (r *switchRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.track, r.knob}
}

func (r *switchRenderer) Destroy() {}
