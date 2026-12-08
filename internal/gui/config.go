//go:build cgo

package gui

import (
	"path/filepath"

	"zz/internal/clientconfig"
)

// ClientConfig 是客户端本机配置,结构与读写/预置回落逻辑抽到了
// internal/clientconfig(GUI 与 Linux CLI 客户端共享);这里只留 GUI 视角的薄封装。
type ClientConfig = clientconfig.ClientConfig

// autoStartFn 是设置开机自启的实现入口;自动化 UI 测试会替换成空实现,
// 避免测试真的去写/删用户的登录项。
var autoStartFn = setAutoStart

func configPath() string {
	return filepath.Join(stateRoot(), "client.yaml")
}

// stateRoot 是 GUI 的本机配置/状态根目录(默认用户配置目录下 zz)。
func stateRoot() string {
	return clientconfig.GUIStateRoot()
}

func stateDir() string {
	return stateRoot()
}

func loadClientConfig() ClientConfig {
	return clientconfig.Load(configPath())
}

func saveClientConfig(c ClientConfig) error {
	return clientconfig.Save(configPath(), c)
}

// presetPin 返回安装包内置指纹(可能为空)。
func presetPin() string {
	return clientconfig.PresetPin()
}

// samePin 比较两个指纹是否等价(忽略大小写、冒号/空格,按规范形态比对)。
func samePin(a, b string) bool {
	return clientconfig.SamePin(a, b)
}

// pinMatchesPreset 报告 pin 是否等于安装包内置值;登录页据此把指纹框置为只读。
func pinMatchesPreset(pin string) bool {
	return clientconfig.PinMatchesPreset(pin)
}
