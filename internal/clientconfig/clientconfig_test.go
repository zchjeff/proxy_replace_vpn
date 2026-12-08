//go:build !agent

package clientconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zz/internal/proto"
)

// withPresets 临时注入安装包预置值,测试结束后恢复。
func withPresets(t *testing.T, addr, pin string) {
	t.Helper()
	oldAddr, oldPin := DefaultServerAddr, DefaultServerPin
	t.Cleanup(func() { DefaultServerAddr, DefaultServerPin = oldAddr, oldPin })
	DefaultServerAddr, DefaultServerPin = addr, pin
}

func configPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "client.yaml")
}

// TestLoadPresetFallbackAndOverride 校验安装包预置值的读取优先级:
// 用户 client.yaml 的非空值 > 包内预置 > 空;显式留空时回落到预置。
func TestLoadPresetFallbackAndOverride(t *testing.T) {
	withPresets(t, "10.0.0.8:7000", strings.Repeat("ab", 32))
	path := configPath(t)

	// 1) 没有 client.yaml -> 用预置。
	got := Load(path)
	if got.ServerAddr != "10.0.0.8:7000" || got.ServerPin != strings.Repeat("ab", 32) {
		t.Fatalf("无配置时应回落预置,得到 %+v", got)
	}
	if !PinMatchesPreset(got.ServerPin) {
		t.Fatal("预置指纹应判为预置")
	}

	// 2) 用户填了别的值 -> 覆盖预置,不再判为预置。
	user := DefaultConfig()
	user.ServerAddr = "10.9.9.9:7000"
	user.ServerPin = strings.Repeat("cd", 32)
	if err := Save(path, user); err != nil {
		t.Fatal(err)
	}
	got = Load(path)
	if got.ServerAddr != user.ServerAddr || got.ServerPin != user.ServerPin {
		t.Fatalf("用户配置应覆盖预置,得到 %+v", got)
	}
	if PinMatchesPreset(got.ServerPin) {
		t.Fatal("用户自填指纹不应判为预置")
	}

	// 3) 文件里显式空 pin -> 回落预置。
	if err := Save(path, ClientConfig{ServerAddr: "10.9.9.9:7000"}); err != nil {
		t.Fatal(err)
	}
	got = Load(path)
	if got.ServerPin != strings.Repeat("ab", 32) {
		t.Fatalf("空 pin 应回落预置,得到 %q", got.ServerPin)
	}
}

// TestLoadPresetFollowsUpgrade 验证预置来源标记:
// 员工没改过的预置值随新安装包自动更新;手改过的值保持优先。
func TestLoadPresetFollowsUpgrade(t *testing.T) {
	withPresets(t, "10.0.0.8:7000", strings.Repeat("ab", 32))
	path := configPath(t)

	// 首次登录:值来自预置 -> 落盘标记为预置。
	c := Load(path)
	if !c.ServerAddrFromPreset || !c.ServerPinFromPreset {
		t.Fatalf("首次加载应标记为预置: %+v", c)
	}
	if err := Save(path, c); err != nil {
		t.Fatal(err)
	}

	// 升级安装包换了预置 -> 自动跟随。
	DefaultServerAddr = "10.0.0.9:7000"
	DefaultServerPin = strings.Repeat("cd", 32)
	got := Load(path)
	if got.ServerAddr != "10.0.0.9:7000" || !SamePin(got.ServerPin, strings.Repeat("cd", 32)) {
		t.Fatalf("未手改的预置值应跟随新包: %+v", got)
	}
	if !got.ServerAddrFromPreset || !got.ServerPinFromPreset {
		t.Fatalf("跟随新预置后仍应标记为预置: %+v", got)
	}

	// 员工手改指纹 -> 标记清除,再升级预置也不覆盖。
	got.ServerPin = strings.Repeat("ef", 32)
	if err := Save(path, got); err != nil {
		t.Fatal(err)
	}
	DefaultServerPin = strings.Repeat("12", 32)
	got = Load(path)
	if !SamePin(got.ServerPin, strings.Repeat("ef", 32)) {
		t.Fatalf("手改指纹被预置覆盖: %+v", got)
	}
	if got.ServerPinFromPreset {
		t.Fatal("手改指纹不应再标记为预置")
	}
}

// TestLoadLegacyNoMarkerStaysPut 老 client.yaml 没有来源标记时按手填处理,
// 与新预置不一致也不静默覆盖。
func TestLoadLegacyNoMarkerStaysPut(t *testing.T) {
	withPresets(t, "", strings.Repeat("cd", 32))
	old := strings.Repeat("ab", 32)
	path := configPath(t)
	body := "server_addr: 10.0.0.8:7000\nserver_pin: " + old + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	got := Load(path)
	if !SamePin(got.ServerPin, old) {
		t.Fatalf("无标记的老配置不应被静默覆盖: %+v", got)
	}
	if got.ServerPinFromPreset {
		t.Fatal("无标记的老配置不应标记为预置")
	}
}

// TestLoadUpdateBuiltinFallback 验证更新源兜底链:用户配置 > 包内预置 > 内置仓库。
func TestLoadUpdateBuiltinFallback(t *testing.T) {
	oldURL, oldRepo, oldBuiltin := DefaultUpdateURL, DefaultUpdateGitHubRepo, BuiltinUpdateGitHubRepo
	t.Cleanup(func() {
		DefaultUpdateURL, DefaultUpdateGitHubRepo, BuiltinUpdateGitHubRepo = oldURL, oldRepo, oldBuiltin
	})
	path := configPath(t)

	// 什么都没有 -> 内置仓库兜底。
	DefaultUpdateURL, DefaultUpdateGitHubRepo, BuiltinUpdateGitHubRepo = "", "", "owner/repo"
	// 注意:兜底只对「文件存在但未配置更新源」生效(与原 GUI 语义一致);
	// 文件不存在时 DefaultConfig 直接返回,不走兜底。
	if err := os.WriteFile(path, []byte("server_addr: 10.0.0.8:7000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Load(path); got.UpdateGitHubRepo != "owner/repo" {
		t.Fatalf("应回落内置仓库,得到 %+v", got)
	}

	// 包内预置 GitHub 源 -> 优先于内置。
	DefaultUpdateGitHubRepo = "preset/repo"
	if got := Load(path); got.UpdateGitHubRepo != "preset/repo" {
		t.Fatalf("包内预置应优先,得到 %+v", got)
	}

	// 用户配置 UpdateURL -> 覆盖预置的 GitHub 源。
	cfg := ClientConfig{UpdateURL: "https://console.example.com:7001"}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	got := Load(path)
	if got.UpdateURL != "https://console.example.com:7001" {
		t.Fatalf("用户 UpdateURL 应保留,得到 %+v", got)
	}
}

// TestSaveFilePermissions 验证配置文件权限与目录创建。
func TestSaveFilePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "client.yaml")
	if err := Save(path, ClientConfig{ServerAddr: "10.0.0.8:7000"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("配置文件权限应为 0600,得到 %o", fi.Mode().Perm())
	}
	// 老配置缺省字段兜底。
	if got := Load(path); got.RefreshSecs != 60 || got.PortMin != 13000 || got.PortMax != 13999 {
		t.Fatalf("老配置应兜底默认值,得到 %+v", got)
	}
}

// TestStateRootEnvOverride 验证 ZZ_STATE_DIR 优先、不同 app 默认目录不同。
func TestStateRootEnvOverride(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ZZ_STATE_DIR", tmp)
	if got := StateRoot("zz"); got != tmp {
		t.Fatalf("ZZ_STATE_DIR 应优先,得到 %q", got)
	}
	t.Setenv("ZZ_STATE_DIR", "")
	if StateRoot("zz") == StateRoot("zz-cli") {
		t.Fatal("GUI 与 CLI 默认状态目录应不同,避免互踩")
	}
	if GUIStateRoot() == CLIStateRoot() {
		t.Fatal("便捷函数应分别指向各自目录")
	}
}

// TestIsHighRisk 验证高危通道判定:名称或通道 ID 含 ssh/jump。
func TestIsHighRisk(t *testing.T) {
	if !IsHighRisk(proto.ChannelView{Name: "生产 SSH"}) ||
		!IsHighRisk(proto.ChannelView{ChannelID: "ch-jump-1"}) ||
		IsHighRisk(proto.ChannelView{Name: "RDS 只读"}) {
		t.Fatal("高危通道判定与 GUI 语义不一致")
	}
}

// TestRestoreSet 验证恢复启用集:「上次启用 ∩ 当前可见」;AutoEnable 关时空集。
func TestRestoreSet(t *testing.T) {
	saved := []string{"ch-a-01", "ch-b-02", "ch-gone"}
	visible := []string{"ch-a-01", "ch-b-02", "ch-c-03"}
	got := RestoreSet(saved, visible, true)
	if len(got) != 2 || !got["ch-a-01"] || !got["ch-b-02"] || got["ch-c-03"] || got["ch-gone"] {
		t.Fatalf("恢复集应为上次启用∩当前可见,得到 %v", got)
	}
	if got := RestoreSet(saved, visible, false); len(got) != 0 {
		t.Fatalf("AutoEnable 关闭时应为空集,得到 %v", got)
	}
}

// TestSortedIDs 验证启用集合写回前的排序整理。
func TestSortedIDs(t *testing.T) {
	got := SortedIDs(map[string]bool{"ch-b-02": true, "ch-a-01": true, "ch-c-03": false})
	if len(got) != 2 || got[0] != "ch-a-01" || got[1] != "ch-b-02" {
		t.Fatalf("应排序去重,得到 %v", got)
	}
}
