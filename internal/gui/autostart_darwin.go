//go:build cgo && darwin

package gui

import (
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// setAutoStart 在 macOS 上写入/移除登录项(LaunchAgent)。其它平台是 no-op。
func setAutoStart(enabled bool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, "Library", "LaunchAgents")
	plist := filepath.Join(dir, "io.zz.desktop.plist")
	uid := fmt.Sprintf("gui/%d", os.Getuid())
	if !enabled {
		_ = exec.Command("launchctl", "bootout", uid, plist).Run()
		if err := os.Remove(plist); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var path strings.Builder
	if err := xml.EscapeText(&path, []byte(exe)); err != nil {
		return err
	}
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>io.zz.desktop</string>
<key>ProgramArguments</key><array><string>%s</string></array>
<key>RunAtLoad</key><true/>
</dict></plist>
`, path.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(plist, []byte(body), 0o644); err != nil {
		return err
	}
	// 已在运行时先 bootout,避免 bootstrap 报 already loaded。
	_ = exec.Command("launchctl", "bootout", uid, plist).Run()
	if out, err := exec.Command("launchctl", "bootstrap", uid, plist).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
