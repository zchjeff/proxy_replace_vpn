//go:build cgo && linux

package gui

import (
	"os"
	"path/filepath"
	"strings"
)

const autoStartDesktop = "io.zz.desktop.desktop"

// setAutoStart 在 Linux 上使用 XDG autostart。其它平台见各自文件。
func setAutoStart(enabled bool) error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "autostart", autoStartDesktop)
	if !enabled {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// Desktop Exec 用双引号包住含空格的路径；反斜杠和双引号需转义。
	escaped := strings.ReplaceAll(exe, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	body := []byte("[Desktop Entry]\n" +
		"Type=Application\n" +
		"Name=ZZ 客户端\n" +
		"Comment=ZZ 安全通道客户端\n" +
		"Exec=\"" + escaped + "\"\n" +
		"Icon=io.zz.desktop\n" +
		"Terminal=false\n" +
		"X-GNOME-Autostart-enabled=true\n")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, body, 0o644)
}
