//go:build cgo && !darwin && !linux && !windows

package gui

// setAutoStart 在尚未支持的平台是 no-op;设置仍会保存,不影响连接。
func setAutoStart(enabled bool) error { return nil }
