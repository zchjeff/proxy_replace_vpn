//go:build cgo

package gui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zz/internal/clientconfig"
)

// TestConfigPresetFallbackAndOverride 校验安装包预置值的读取优先级:
// 用户 client.yaml 的非空值 > 包内预置 > 空;显式留空时回落到预置。
func TestConfigPresetFallbackAndOverride(t *testing.T) {
	t.Setenv("ZZ_STATE_DIR", t.TempDir())
	oldAddr, oldPin := clientconfig.DefaultServerAddr, clientconfig.DefaultServerPin
	defer func() { clientconfig.DefaultServerAddr, clientconfig.DefaultServerPin = oldAddr, oldPin }()

	clientconfig.DefaultServerAddr = "10.0.0.8:7000"
	clientconfig.DefaultServerPin = strings.Repeat("ab", 32)

	// 1) 没有 client.yaml -> 用预置
	got := loadClientConfig()
	if got.ServerAddr != clientconfig.DefaultServerAddr || got.ServerPin != clientconfig.DefaultServerPin {
		t.Fatalf("无配置时应回落预置,得到 %+v", got)
	}
	if !pinMatchesPreset(got.ServerPin) {
		t.Fatal("预置指纹应判为预置")
	}

	// 2) 用户填了别的值 -> 覆盖预置,不再判为预置
	user := clientconfig.DefaultConfig()
	user.ServerAddr = "10.9.9.9:7000"
	user.ServerPin = strings.Repeat("cd", 32)
	if err := saveClientConfig(user); err != nil {
		t.Fatal(err)
	}
	got = loadClientConfig()
	if got.ServerAddr != user.ServerAddr || got.ServerPin != user.ServerPin {
		t.Fatalf("用户配置应覆盖预置,得到 %+v", got)
	}
	if pinMatchesPreset(got.ServerPin) {
		t.Fatal("用户自填指纹不应判为预置")
	}

	// 3) 文件里显式空 pin -> 回落预置
	if err := saveClientConfig(ClientConfig{ServerAddr: "10.9.9.9:7000"}); err != nil {
		t.Fatal(err)
	}
	got = loadClientConfig()
	if got.ServerPin != clientconfig.DefaultServerPin {
		t.Fatalf("空 pin 应回落预置,得到 %q", got.ServerPin)
	}
}

// TestConfigPresetFollowsUpgrade 验证预置来源标记:
// 员工没改过的预置值随新安装包自动更新;手改过的值保持优先。
func TestConfigPresetFollowsUpgrade(t *testing.T) {
	t.Setenv("ZZ_STATE_DIR", t.TempDir())
	oldAddr, oldPin := clientconfig.DefaultServerAddr, clientconfig.DefaultServerPin
	defer func() { clientconfig.DefaultServerAddr, clientconfig.DefaultServerPin = oldAddr, oldPin }()

	clientconfig.DefaultServerAddr = "10.0.0.8:7000"
	clientconfig.DefaultServerPin = strings.Repeat("ab", 32)

	// 首次登录:值来自预置 -> 落盘标记为预置。
	c := loadClientConfig()
	if !c.ServerAddrFromPreset || !c.ServerPinFromPreset {
		t.Fatalf("首次加载应标记为预置: %+v", c)
	}
	if err := saveClientConfig(c); err != nil {
		t.Fatal(err)
	}

	// 升级安装包换了预置 -> 自动跟随。
	clientconfig.DefaultServerAddr = "10.0.0.9:7000"
	clientconfig.DefaultServerPin = strings.Repeat("cd", 32)
	got := loadClientConfig()
	if got.ServerAddr != clientconfig.DefaultServerAddr || !samePin(got.ServerPin, clientconfig.DefaultServerPin) {
		t.Fatalf("未手改的预置值应跟随新包: %+v", got)
	}
	if !got.ServerAddrFromPreset || !got.ServerPinFromPreset {
		t.Fatalf("跟随新预置后仍应标记为预置: %+v", got)
	}

	// 员工手改指纹 -> 标记清除,再升级预置也不覆盖。
	got.ServerPin = strings.Repeat("ef", 32)
	if err := saveClientConfig(got); err != nil {
		t.Fatal(err)
	}
	clientconfig.DefaultServerPin = strings.Repeat("12", 32)
	got = loadClientConfig()
	if !samePin(got.ServerPin, strings.Repeat("ef", 32)) {
		t.Fatalf("手改指纹被预置覆盖: %+v", got)
	}
	if got.ServerPinFromPreset {
		t.Fatal("手改指纹不应再标记为预置")
	}
}

// TestConfigLegacyNoMarkerStaysPut 老 client.yaml 没有来源标记时按手填处理,
// 与新预置不一致也不静默覆盖;登录页用「使用安装包预置」让员工一键切换。
func TestConfigLegacyNoMarkerStaysPut(t *testing.T) {
	t.Setenv("ZZ_STATE_DIR", t.TempDir())
	oldPin := clientconfig.DefaultServerPin
	defer func() { clientconfig.DefaultServerPin = oldPin }()

	old := strings.Repeat("ab", 32)
	clientconfig.DefaultServerPin = strings.Repeat("cd", 32)
	body := "server_addr: 10.0.0.8:7000\nserver_pin: " + old + "\n"
	if err := os.WriteFile(filepath.Join(os.Getenv("ZZ_STATE_DIR"), "client.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	got := loadClientConfig()
	if !samePin(got.ServerPin, old) {
		t.Fatalf("无标记的老配置不应被静默覆盖: %+v", got)
	}
	if got.ServerPinFromPreset {
		t.Fatal("无标记的老配置不应标记为预置")
	}
}
