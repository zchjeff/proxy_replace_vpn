//go:build cgo

package gui

import (
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// ClientConfig 是客户端本机配置(只存本地,不上传)。
type ClientConfig struct {
	ServerAddr   string `yaml:"server_addr"`
	ServerPin    string `yaml:"server_pin"`
	User         string `yaml:"user"`
	RememberUser bool   `yaml:"remember_user"`
	AutoStart    bool   `yaml:"auto_start"`
	AutoEnable   bool   `yaml:"auto_enable"`
	RefreshSecs  int    `yaml:"refresh_secs"`
	PortMin      int    `yaml:"port_min"`
	PortMax      int    `yaml:"port_max"`
	AltServer    string `yaml:"alt_server"`
}

func defaultConfig() ClientConfig {
	return ClientConfig{
		RememberUser: true,
		AutoEnable:   true,
		RefreshSecs:  60,
		PortMin:      13000,
		PortMax:      13999,
	}
}

// autoStartFn 是设置开机自启的实现入口;自动化 UI 测试会替换成空实现,
// 避免测试真的去写/删用户的登录项。
var autoStartFn = setAutoStart

func configPath() string {
	return filepath.Join(stateRoot(), "client.yaml")
}

// stateRoot 是本机配置/状态根目录。默认在用户配置目录下;
// ZZ_STATE_DIR 可覆盖(便携部署、自动化 UI 测试用临时目录)。
func stateRoot() string {
	if dir := os.Getenv("ZZ_STATE_DIR"); dir != "" {
		return dir
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "zz")
}

func stateDir() string {
	return stateRoot()
}

func loadClientConfig() ClientConfig {
	c := defaultConfig()
	b, err := os.ReadFile(configPath())
	if err != nil {
		return c
	}
	_ = yaml.Unmarshal(b, &c)
	// 老配置没有这些字段,给默认值兜底。
	if c.RefreshSecs < 5 {
		c.RefreshSecs = 60
	}
	if c.PortMin == 0 && c.PortMax == 0 {
		c.PortMin, c.PortMax = 13000, 13999
	}
	return c
}

func saveClientConfig(c ClientConfig) error {
	if err := os.MkdirAll(filepath.Dir(configPath()), 0o700); err != nil {
		return err
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(configPath(), b, 0o600)
}
