//go:build cgo

package gui

import (
	"fmt"
	"net"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"zz/internal/clientcore"
)

// showConnStringDialog 展示 C3:只给本地映射,不暴露 agent 地址与真实 target。
func showConnStringDialog(g *gui, channelID string) {
	ch := findChannel(g.client.Channels(), channelID)
	if ch == nil {
		return
	}
	port := ch.LocalPort
	listening := ch.Listening && port > 0
	isUDP := ch.View.Proto == "udp"

	host := "未监听"
	if listening {
		host = fmt.Sprintf("127.0.0.1:%d", port)
	}

	addrEntry := widget.NewEntry()
	addrEntry.SetText(host)

	// TCP:给 MySQL/JDBC 连接串;UDP:UDP 无"连接串"概念,给 dig 示例。
	mysql := fmt.Sprintf("mysql -h 127.0.0.1 -P %d -u <user> -p", port)
	jdbc := fmt.Sprintf("jdbc:mysql://127.0.0.1:%d/<db>?useSSL=false&allowPublicKeyRetrieval=true", port)
	dig := fmt.Sprintf("dig @127.0.0.1 -p %d your-host.internal", port)
	if !listening {
		mysql, jdbc, dig = "先启用通道后生成", "先启用通道后生成", "先启用通道后生成"
	}
	mysqlEntry := widget.NewEntry()
	mysqlEntry.SetText(mysql)
	jdbcEntry := widget.NewEntry()
	jdbcEntry.SetText(jdbc)
	digEntry := widget.NewEntry()
	digEntry.SetText(dig)

	copyBtn := func(text string) *widget.Button {
		return widget.NewButton("复制", func() { g.win.Clipboard().SetContent(text) })
	}

	muted := func(s string) *widget.Label {
		l := widget.NewLabel(s)
		l.Importance = widget.LowImportance
		return l
	}
	sectionLabel := func(s string) *widget.Label {
		return widget.NewLabelWithStyle(s, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	}

	testBtn := widget.NewButton("测试本地端口", func() {
		if !listening {
			dialog.ShowInformation("未监听", "该通道当前没有本地监听端口,请先启用。", g.win)
			return
		}
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 1500*time.Millisecond)
		if err != nil {
			dialog.ShowError(fmt.Errorf("本地端口不可达: %w", err), g.win)
			return
		}
		_ = conn.Close()
		dialog.ShowInformation("测试通过", fmt.Sprintf("已连上 %s(只验证本地监听,不验证后端登录)。", host), g.win)
	})

	switchPort := widget.NewButton("端口冲突?换一个", func() {
		g.mu.Lock()
		pmin, pmax := g.cfg.PortMin, g.cfg.PortMax
		g.mu.Unlock()
		if listening {
			g.client.DisconnectChannel(channelID)
		}
		g.client.SetPortRange(pmin, pmax)
		newPort, err := g.client.ConnectChannel(channelID)
		if err != nil {
			dialog.ShowError(err, g.win)
			g.refresh(false)
			return
		}
		g.diag.add(fmt.Sprintf("换端口 %s → 127.0.0.1:%d", channelID, newPort))
		g.refresh(false)
		dialog.ShowInformation("已换端口", fmt.Sprintf("新端口 127.0.0.1:%d;请把客户端连接串改到新端口。", newPort), g.win)
	})

	disconnect := widget.NewButton("断开此通道", func() {
		g.client.DisconnectChannel(channelID)
		g.diag.add(fmt.Sprintf("手动断开 %s", channelID))
		g.refresh(false)
	})

	// 页头:名称 + 协议 / 云 / 状态胶囊。
	protoColor := colBrand
	if isUDP {
		protoColor = colSuccess
	}
	statusChip := newChip("监听中", colSuccess, colGreenTint)
	if !listening {
		statusChip = newChip("已停止", colTextMuted, colGrayTint)
	}
	header := container.NewVBox(
		widget.NewLabelWithStyle(ch.View.Name, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		container.NewHBox(
			newChip(protoLabel(ch), colWhite, protoColor),
			newChip(ch.View.CloudDisplay, colTextMuted, colGrayTint),
			statusChip,
			muted(fmt.Sprintf("会话 %d 条", ch.Sessions.Load())),
		),
	)

	rows := []fyne.CanvasObject{
		header,
		widget.NewSeparator(),
		sectionLabel("本地地址"),
		container.NewBorder(nil, nil, nil, copyBtn(host), addrEntry),
		muted("连接串只指向 127.0.0.1;真实 target 与 agent 地址不会下发到客户端。"),
		widget.NewSeparator(),
	}
	if isUDP {
		rows = append(rows,
			sectionLabel("Dig 测试"),
			container.NewBorder(nil, nil, nil, copyBtn(dig), digEntry),
			muted("UDP 通道无「连接串」概念,可用 dig / nc -u 等 UDP 客户端访问本地端口。"),
		)
	} else {
		rows = append(rows,
			sectionLabel("MySQL"),
			container.NewBorder(nil, nil, nil, copyBtn(mysql), mysqlEntry),
			sectionLabel("JDBC"),
			container.NewBorder(nil, nil, nil, copyBtn(jdbc), jdbcEntry),
		)
	}
	rows = append(rows,
		widget.NewSeparator(),
		container.NewGridWithColumns(2, testBtn, switchPort),
		disconnect,
	)
	body := container.NewVBox(rows...)
	title := "连接详情 · " + ch.View.ChannelID
	if isUDP {
		title = "连接详情 · " + ch.View.ChannelID + " (UDP)"
	}
	d := dialog.NewCustom(title, "关闭", container.NewPadded(body), g.win)
	d.Resize(fyne.NewSize(580, 500))
	d.Show()
}

func protoLabel(ch *clientcore.ChannelStatus) string {
	if ch.View.Proto == "udp" {
		return "UDP"
	}
	return "TCP"
}
