//go:build cgo

package gui

import (
	"strings"
	"testing"
)

// TestConfigPresetFallbackAndOverride 校验安装包预置值的读取优先级:
// 用户 client.yaml 的非空值 > 包内预置 > 空;显式留空时回落到预置。
func TestConfigPresetFallbackAndOverride(t *testing.T) {
	t.Setenv("ZZ_STATE_DIR", t.TempDir())
	oldAddr, oldPin := defaultServerAddr, defaultServerPin
	defer func() { defaultServerAddr, defaultServerPin = oldAddr, oldPin }()

	defaultServerAddr = "10.0.0.8:7000"
	defaultServerPin = strings.Repeat("ab", 32)

	// 1) 没有 client.yaml -> 用预置
	got := loadClientConfig()
	if got.ServerAddr != defaultServerAddr || got.ServerPin != defaultServerPin {
		t.Fatalf("无配置时应回落预置,得到 %+v", got)
	}
	if !pinMatchesPreset(got.ServerPin) {
		t.Fatal("预置指纹应判为预置")
	}

	// 2) 用户填了别的值 -> 覆盖预置,不再判为预置
	user := defaultConfig()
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
	if got.ServerPin != defaultServerPin {
		t.Fatalf("空 pin 应回落预置,得到 %q", got.ServerPin)
	}
}
