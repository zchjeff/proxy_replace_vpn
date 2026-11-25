//go:build cgo && !darwin

package gui

// setAutoStart 在非 macOS 平台暂不实现登录项;设置仍会保存,不影响连接。
func setAutoStart(enabled bool) error { return nil }
