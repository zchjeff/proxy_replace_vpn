//go:build cgo

// Package gui 是 zz 客户端的 Fyne 壳:登录(C1)、通道卡列表(C2)、
// 连接状态与字节速率(C3/C6/C7)、托盘(C5)、系统通知(C8)。
// 交互照搬 ui/prototype.html,视觉按 Fyne 重画。逻辑全部在 clientcore。
package gui

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
	"gopkg.in/yaml.v3"

	"zz/internal/clientcore"
	"zz/internal/proto"
	"zz/internal/transport"
)

// ClientConfig 是本机客户端配置(首登录时保存)。
type ClientConfig struct {
	ServerAddr string `yaml:"server_addr"`
	ServerPin  string `yaml:"server_pin"`
	User       string `yaml:"user"`
}

func configPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "zz", "client.yaml")
}

func loadClientConfig() ClientConfig {
	var c ClientConfig
	b, err := os.ReadFile(configPath())
	if err == nil {
		_ = yaml.Unmarshal(b, &c)
	}
	return c
}

func saveClientConfig(c ClientConfig) {
	_ = os.MkdirAll(filepath.Dir(configPath()), 0o700)
	b, _ := yaml.Marshal(c)
	_ = os.WriteFile(configPath(), b, 0o600)
}

// Run 启动 GUI;阻塞到退出。
func Run() error {
	a := app.NewWithID("io.zz.desktop")
	g := &gui{app: a, cfg: loadClientConfig()}
	g.showLogin()
	a.Run()
	if g.client != nil {
		g.client.Close()
	}
	return nil
}

type gui struct {
	app   fyne.App
	win   fyne.Window
	cfg   ClientConfig
	client *clientcore.Client

	cardsBox *fyne.Container
	statusLabel *widget.Label
	userLabel   *widget.Label
	cardViews map[string]*cardView
}

type cardView struct {
	card     *widget.Card
	title    *widget.Label
	sub      *widget.Label
	btn      *widget.Button
	lastIn, lastOut int64
	lastAt   time.Time
}

func (g *gui) showLogin() {
	w := g.app.NewWindow("ZZ 登录")
	g.win = w
	w.Resize(fyne.NewSize(420, 380))

	server := widget.NewEntry()
	server.SetText(g.cfg.ServerAddr)
	server.SetPlaceHolder("zz.example.com:7000")
	pin := widget.NewEntry()
	pin.SetText(g.cfg.ServerPin)
	pin.SetPlaceHolder("ZZ 服务端证书指纹(64 位 hex,首次部署时下发)")
	user := widget.NewEntry()
	user.SetText(g.cfg.User)
	pass := widget.NewPasswordEntry()
	pass.SetPlaceHolder("密码")
	state := widget.NewLabel("")

	form := &widget.Form{
		Items: []*widget.FormItem{
			{Text: "服务器", Widget: server},
			{Text: "指纹", Widget: pin},
			{Text: "账号", Widget: user},
			{Text: "密码", Widget: pass},
		},
		SubmitText: "登录",
		OnSubmit: func() {
			if server.Text == "" || pin.Text == "" || user.Text == "" || pass.Text == "" {
				state.Text = "请填全所有字段"
				state.Refresh()
				return
			}
			fp, err := transport.ParsePin(pin.Text)
			if err != nil {
				state.Text = "指纹格式不对(64 位 hex,可带冒号)"
				state.Refresh()
				return
			}
			g.cfg = ClientConfig{ServerAddr: server.Text, ServerPin: string(fp), User: user.Text}
			saveClientConfig(g.cfg)
			state.Text = "连接中…"
			state.Refresh()

			client, err := clientcore.New(clientcore.Options{
				ServerAddr: server.Text,
				ServerPin:  fp,
				StateDir:   stateDir(),
				Logger:     nil,
				OnEvent:    g.onEvent,
			})
			if err != nil {
				state.Text = err.Error()
				state.Refresh()
				return
			}
			go func() {
				if err := client.Login(nil, user.Text, pass.Text); err != nil {
					msg := err.Error()
					if pe, ok := err.(*proto.Error); ok {
						msg = pe.Error()
					}
					client.Close()
					w := g.win
					if w != nil {
						dialog.ShowInformation("登录失败", msg, w)
					}
					return
				}
				g.onLoginDone(client)
			}()
		},
	}
	w.SetContent(container.NewVBox(
		widget.NewLabelWithStyle("ZZ 内网服务接入", fyne.TextAlignCenter, fyne.TextStyle{Bold: true}),
		form,
		state,
		widget.NewLabel("首次使用:服务器地址与指纹由管理员提供"),
	))
	w.Show()
}

func (g *gui) onLoginDone(c *clientcore.Client) {
	g.client = c
	g.showMain()
}

func (g *gui) showMain() {
	w := g.app.NewWindow("ZZ")
	g.win = w
	w.Resize(fyne.NewSize(480, 640))
	w.SetCloseIntercept(func() { w.Hide() }) // 关窗 → 托盘

	g.cardViews = map[string]*cardView{}
	g.cardsBox = container.NewVBox()
	g.statusLabel = widget.NewLabel("已连接")
	g.userLabel = widget.NewLabel(g.cfg.User)

	logout := widget.NewButton("退出登录", func() {
		if g.client != nil {
			g.client.Logout()
			g.client.Close()
			g.client = nil
		}
		g.showLogin()
	})

	header := container.NewBorder(nil, nil, g.userLabel, logout, g.statusLabel)
	scroll := container.NewScroll(g.cardsBox)
	w.SetContent(container.NewBorder(header, nil, nil, nil, scroll))

	// 托盘
	if desk, ok := g.app.(desktop.App); ok {
		menu := fyne.NewMenu("ZZ",
			fyne.NewMenuItem("显示主窗口", func() { w.Show() }),
			fyne.NewMenuItem("退出登录", func() { logout.OnTapped() }),
		)
		desk.SetSystemTrayMenu(menu)
	}

	// 状态轮询(500ms;避免跨线程操作 UI)
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for range t.C {
			if g.client == nil || g.win != w {
				return
			}
			if g.win != nil {
				g.refresh()
			}
		}
	}()

	g.refresh()
	w.Show()
	g.app.SendNotification(fyne.NewNotification("ZZ", "已连接"))
}

func (g *gui) refresh() {
	c := g.client
	if c == nil || g.cardsBox == nil {
		return
	}
	g.statusLabel.SetText(stateText(c.State()))
	chs := c.Channels()

	seen := map[string]bool{}
	for _, ch := range chs {
		seen[ch.View.ChannelID] = true
		cv := g.cardViews[ch.View.ChannelID]
		if cv == nil {
			cv = g.newCard(ch)
			g.cardViews[ch.View.ChannelID] = cv
			g.cardsBox.Add(cv.card)
		}
		now := time.Now()
		dt := now.Sub(cv.lastAt).Seconds()
		if dt <= 0 {
			dt = 0.5
		}
		inRate := float64(ch.BytesIn.Load()-cv.lastIn) / dt
		outRate := float64(ch.BytesOut.Load()-cv.lastOut) / dt
		cv.lastIn, cv.lastOut, cv.lastAt = ch.BytesIn.Load(), ch.BytesOut.Load(), now

		if ch.Listening {
			cv.title.SetText(fmt.Sprintf("%s(%s)", ch.View.Name, ch.View.CloudDisplay))
			cv.sub.SetText(fmt.Sprintf("127.0.0.1:%d · %s · ↓%.0f B/s ↑%.0f B/s",
				ch.LocalPort, protoLabel(ch.View.Proto), inRate, outRate))
			cv.btn.SetText("断开")
		} else {
			cv.title.SetText(fmt.Sprintf("%s(%s)", ch.View.Name, ch.View.CloudDisplay))
			cv.sub.SetText(fmt.Sprintf("%s · 未连接", protoLabel(ch.View.Proto)))
			cv.btn.SetText("连接")
		}
		if ch.Error != "" {
			cv.sub.SetText(cv.sub.Text + " · " + ch.Error)
		}
	}
	for id, cv := range g.cardViews {
		if !seen[id] {
			g.cardsBox.Remove(cv.card)
			delete(g.cardViews, id)
		}
	}
	g.cardsBox.Refresh()
}

func (g *gui) newCard(ch *clientcore.ChannelStatus) *cardView {
	cv := &cardView{lastAt: time.Now()}
	channelID := ch.View.ChannelID
	cv.title = widget.NewLabel(ch.View.Name)
	cv.title.TextStyle = fyne.TextStyle{Bold: true}
	cv.sub = widget.NewLabel("…")
	cv.btn = widget.NewButton("连接", func() {
		if g.client == nil {
			return
		}
		if ch.Listening {
			g.client.DisconnectChannel(channelID)
			return
		}
		go func() {
			if _, err := g.client.ConnectChannel(channelID); err != nil {
				g.app.SendNotification(fyne.NewNotification("ZZ", "通道连接失败:"+err.Error()))
			}
		}()
	})
	body := container.NewVBox(cv.sub, cv.btn)
	cv.card = widget.NewCard("", "", container.NewBorder(nil, nil, cv.title, nil, body))
	return cv
}

func (g *gui) onEvent(ev clientcore.Event) {
	switch ev.Type {
	case clientcore.EventToast:
		if g.app != nil && ev.Msg != "" {
			g.app.SendNotification(fyne.NewNotification("ZZ", ev.Msg))
		}
	case clientcore.EventLogout:
		if g.app != nil {
			g.app.SendNotification(fyne.NewNotification("ZZ", "已被登出:"+ev.Msg))
		}
	}
}

func stateText(s clientcore.State) string {
	switch s {
	case clientcore.StateConnected:
		return "● 已连接"
	case clientcore.StateConnecting:
		return "○ 连接中…"
	case clientcore.StateReconnecting:
		return "◐ 断线重连中(本地端口保持监听)"
	default:
		return "○ 未连接"
	}
}

func protoLabel(p string) string {
	if p == "udp" {
		return "UDP"
	}
	return "TCP"
}

func stateDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "zz")
}
