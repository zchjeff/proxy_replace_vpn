//go:build cgo

package gui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"zz/internal/buildinfo"
)

// diagEntry 是一条本地诊断时间线记录。
type diagEntry struct {
	at   time.Time
	text string
}

type diagLog struct {
	mu      sync.Mutex
	entries []diagEntry
}

func newDiagLog() *diagLog { return &diagLog{} }

func (d *diagLog) add(text string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = append(d.entries, diagEntry{at: time.Now(), text: text})
	if len(d.entries) > 500 {
		d.entries = d.entries[len(d.entries)-500:]
	}
}

func (d *diagLog) snapshot() []diagEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]diagEntry, len(d.entries))
	copy(out, d.entries)
	return out
}

func (d *diagLog) text() string {
	var b []byte
	for _, e := range d.snapshot() {
		b = append(b, fmt.Sprintf("%s  %s\n", e.at.Format("15:04:05"), e.text)...)
	}
	return string(b)
}

// errLegend 是 C7 的错误码对照表。
const errLegend = `E1001 服务器不可达:检查是否在公司内网
E1003 认证失败/被限速:稍后重试或找管理员
E2002 本地端口被占用:自动顺延或手动换端口
E2010 agent 端无可用配置:等控制台重新下发
E2011 通道配置被 agent 拒绝(target 超出 allowed/cap):找管理员提升白名单
E3001 agent 不可达:看控制台隧道状态,等自动重连`

// diagExport 生成导出内容:版本 + 通道配置 + 时间线,不含密码/目标地址。
func (g *gui) diagExport() string {
	var b strings.Builder
	fmt.Fprintf(&b, "ZZ 客户端 %s\n导出时间 %s\n\n", buildinfo.Version, time.Now().Format("2006-01-02 15:04:05"))
	b.WriteString("通道:\n")
	if g.client != nil {
		for _, ch := range g.client.Channels() {
			fmt.Fprintf(&b, "  %s %s %s 本地端口=%d 监听=%v 会话=%d\n",
				ch.View.ChannelID, ch.View.Name, ch.View.CloudDisplay, ch.LocalPort, ch.Listening, ch.Sessions.Load())
		}
	}
	b.WriteString("\n时间线:\n")
	b.WriteString(g.diag.text())
	return b.String()
}

// showDiagnosticsDialog 展示 C7:左侧时间线,右侧错误码对照;底部复制 / 导出诊断包。
func showDiagnosticsDialog(g *gui) {
	muted := func(s string) *widget.Label {
		l := widget.NewLabel(s)
		l.Importance = widget.LowImportance
		return l
	}

	body := widget.NewMultiLineEntry()
	body.Wrapping = fyne.TextWrapWord
	body.SetText(g.diag.text())
	body.Disable()

	legend := widget.NewLabel(errLegend)
	legend.Wrapping = fyne.TextWrapWord
	legend.Importance = widget.LowImportance
	legendCard := container.NewPadded(container.NewVBox(
		widget.NewLabelWithStyle("错误码对照", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		legend,
	))

	head := container.NewBorder(nil, nil,
		newChip("ZZ", colWhite, colBrand), nil,
		container.NewVBox(
			widget.NewLabelWithStyle("本地诊断", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
			container.NewHBox(
				newChip(fmt.Sprintf("共 %d 条", len(g.diag.snapshot())), colTextMuted, colGrayTint),
				muted("最近 500 条事件,按时间倒序展示"),
			),
		),
	)

	copyBtn := widget.NewButton("复制", func() {
		g.win.Clipboard().SetContent(g.diag.text())
	})
	exportBtn := widget.NewButton("导出诊断包", func() {
		path := filepath.Join(stateDir(), "diag-"+time.Now().Format("20060102-150405")+".txt")
		if err := os.WriteFile(path, []byte(g.diagExport()), 0o600); err != nil {
			dialog.ShowError(err, g.win)
			return
		}
		g.diag.add(fmt.Sprintf("导出诊断: %s", path))
		dialog.ShowInformation("已导出", path, g.win)
	})
	exportBtn.Importance = widget.HighImportance

	split := container.NewHSplit(container.NewPadded(body), legendCard)
	split.Offset = 0.6
	footer := container.NewBorder(nil, nil, nil, container.NewHBox(copyBtn, exportBtn), nil)
	content := container.NewBorder(
		container.NewPadded(head),
		container.NewPadded(footer),
		nil, nil,
		split,
	)
	d := dialog.NewCustom("本地诊断", "关闭", content, g.win)
	d.Resize(fyne.NewSize(680, 560))
	d.Show()
}
