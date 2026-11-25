//go:build cgo

package gui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"

	"fyne.io/fyne/v2"

	"zz/internal/clientcore"
)

// 托盘三态图标:在线(绿)、重连中(琥珀)、离线(灰)。
// 用代码生成 32x32 PNG,避免仓库里带二进制素材,也保证各平台一致。
var (
	trayOnline = trayDot("tray-online.png", color.RGBA{R: 34, G: 197, B: 94, A: 255})
	trayRetry  = trayDot("tray-retry.png", color.RGBA{R: 245, G: 158, B: 11, A: 255})
	trayOff    = trayDot("tray-off.png", color.RGBA{R: 148, G: 163, B: 184, A: 255})
)

func trayDot(name string, c color.RGBA) fyne.Resource {
	const size = 32
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	cx, cy := float64(size-1)/2, float64(size-1)/2
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			d := math.Hypot(float64(x)-cx, float64(y)-cy)
			a := 0.0
			switch {
			case d <= 12:
				a = 1
			case d <= 14:
				a = (14 - d) / 2
			}
			if a > 0 {
				img.Set(x, y, color.RGBA{R: c.R, G: c.G, B: c.B, A: uint8(255 * a)})
			}
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return fyne.NewStaticResource(name, buf.Bytes())
}

// trayIcon 根据连接状态选择图标。
func (g *gui) trayIcon() fyne.Resource {
	if g.client == nil {
		return trayOff
	}
	switch g.client.State() {
	case clientcore.StateConnected:
		return trayOnline
	case clientcore.StateReconnecting, clientcore.StateConnecting:
		return trayRetry
	default:
		return trayOff
	}
}
