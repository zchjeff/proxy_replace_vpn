//go:build cgo

package gui

import (
	"image/color"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/theme"

	"zz/internal/clientcore"
)

// zzTheme 是 ZZ 客户端主题:在 Fyne 默认主题之上收敛品牌色、状态色、
// 圆角与内边距。只覆盖少量项,其余回落默认主题,保证各平台观感一致且不塌。
//
// 说明:仓库不带字体二进制(避免给全量服务端/agent 二进制塞几 MB CJK 字体),
// 因此 Font 仍用系统默认字体(各桌面平台自带中文字形覆盖),仅统一配色与间距。
type zzTheme struct{}

func (zzTheme) Color(name fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	switch name {
	case theme.ColorNamePrimary:
		return color.NRGBA{R: 37, G: 99, B: 235, A: 255} // 品牌蓝
	case theme.ColorNameSuccess:
		return color.NRGBA{R: 22, G: 163, B: 74, A: 255}
	case theme.ColorNameWarning:
		return color.NRGBA{R: 217, G: 119, B: 6, A: 255}
	case theme.ColorNameError:
		return color.NRGBA{R: 220, G: 38, B: 38, A: 255}
	case theme.ColorNameBackground:
		if v == theme.VariantDark {
			return color.NRGBA{R: 24, G: 27, B: 33, A: 255}
		}
		return color.NRGBA{R: 247, G: 248, B: 250, A: 255}
	case theme.ColorNameInputBackground:
		if v == theme.VariantDark {
			return color.NRGBA{R: 33, G: 37, B: 45, A: 255}
		}
		return color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	case theme.ColorNameSeparator:
		if v == theme.VariantDark {
			return color.NRGBA{R: 55, G: 61, B: 72, A: 255}
		}
		return color.NRGBA{R: 226, G: 232, B: 240, A: 255}
	}
	return theme.DefaultTheme().Color(name, v)
}

func (zzTheme) Font(s fyne.TextStyle) fyne.Resource { return theme.DefaultTheme().Font(s) }

func (zzTheme) Icon(n fyne.ThemeIconName) fyne.Resource { return theme.DefaultTheme().Icon(n) }

func (zzTheme) Size(n fyne.ThemeSizeName) float32 {
	switch n {
	case theme.SizeNamePadding:
		return 8
	case theme.SizeNameText:
		return 14
	case theme.SizeNameScrollBar:
		return 12
	case theme.SizeNameSeparatorThickness:
		return 1
	case theme.SizeNameInputRadius:
		return 8
	case theme.SizeNameButtonRadius:
		return 8
	case theme.SizeNameCardRadius:
		return 14
	}
	return theme.DefaultTheme().Size(n)
}

// stateDotColor 返回状态条圆点的颜色:在线绿、连接/重连琥珀、离线灰。
func stateDotColor(s clientcore.State) color.Color {
	switch s {
	case clientcore.StateConnected:
		return color.NRGBA{R: 22, G: 163, B: 74, A: 255}
	case clientcore.StateConnecting, clientcore.StateReconnecting:
		return color.NRGBA{R: 217, G: 119, B: 6, A: 255}
	default:
		return color.NRGBA{R: 148, G: 163, B: 184, A: 255}
	}
}

// statusTint 返回整条状态色带的底色:在线浅绿、连接/重连浅琥珀、离线浅灰。
// 暗色模式下改用深色底,保证药丸内的浅色文字仍然清晰。
func statusTint(s clientcore.State) color.Color {
	dark := currentVariant() == theme.VariantDark
	switch s {
	case clientcore.StateConnected:
		if dark {
			return color.NRGBA{R: 24, G: 51, B: 35, A: 255}
		}
		return colGreenTint
	case clientcore.StateConnecting, clientcore.StateReconnecting:
		if dark {
			return color.NRGBA{R: 58, G: 44, B: 15, A: 255}
		}
		return colAmberTint
	default:
		if dark {
			return color.NRGBA{R: 42, G: 47, B: 56, A: 255}
		}
		return colGrayTint
	}
}
