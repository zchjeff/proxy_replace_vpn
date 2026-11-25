//go:build cgo && windows

package gui

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows/registry"
)

const (
	autoStartRunKey = `Software\Microsoft\Windows\CurrentVersion\Run`
	autoStartValue  = "ZZClient"
)

// setAutoStart 在 Windows 上写 HKCU Run 键。其它平台见各自文件。
func setAutoStart(enabled bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, autoStartRunKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	if !enabled {
		if err := k.DeleteValue(autoStartValue); err != nil && err != syscall.ERROR_FILE_NOT_FOUND {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return k.SetStringValue(autoStartValue, `"`+exe+`"`)
}
