//go:build !agent && !client

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zz/internal/console"
)

func TestSSHInstallValidation(t *testing.T) {
	srv := &Server{}
	if steps, err := srv.SSHInstall(console.InstallRequest{Host: "127.0.0.1"}, filepath.Join(t.TempDir(), "missing.tgz")); err == nil {
		t.Fatalf("missing archive should fail: %+v", steps)
	}

	archive := filepath.Join(t.TempDir(), "pkg.tgz")
	if err := os.WriteFile(archive, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	steps, err := srv.SSHInstall(console.InstallRequest{Host: "127.0.0.1", Port: 1, User: "root"}, archive)
	if err == nil || !strings.Contains(err.Error(), "密码或私钥") {
		t.Fatalf("no auth should fail before dial: %v %+v", err, steps)
	}
	if len(steps) == 0 || steps[len(steps)-1].Label != "SSH 认证" {
		t.Fatalf("auth failure step missing: %+v", steps)
	}
}

func TestShellQuote(t *testing.T) {
	got := shellQuote("/root/a'b")
	want := `'/root/a'\''b'`
	if got != want {
		t.Fatalf("shellQuote = %s, want %s", got, want)
	}
}
