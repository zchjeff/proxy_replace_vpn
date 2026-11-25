//go:build cgo && linux

package gui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAutoStartLinux(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)

	if err := setAutoStart(true); err != nil {
		t.Fatalf("启用自启失败: %v", err)
	}
	path := filepath.Join(dir, "autostart", autoStartDesktop)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取自启文件失败: %v", err)
	}
	text := string(body)
	for _, want := range []string{"[Desktop Entry]", "Exec=\"", "X-GNOME-Autostart-enabled=true"} {
		if !strings.Contains(text, want) {
			t.Errorf("自启文件缺少 %q:\n%s", want, text)
		}
	}
	if err := setAutoStart(false); err != nil {
		t.Fatalf("关闭自启失败: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("关闭自启后文件仍存在: %v", err)
	}
}
