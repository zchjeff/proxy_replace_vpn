//go:build !agent

// Package clientconfig 是客户端本机配置的共享层:GUI(zz-gui)与 Linux 命令行
// 客户端(zz client)共用的 client.yaml 结构、读写与预置回落逻辑,以及状态根目录、
// 指纹比较、高危通道判定、启用集恢复语义。纯 Go 无 cgo,不进 agent 二进制。
package clientconfig

import (
	"os"
	"path/filepath"
	"strings"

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
	// UpdateURL 是员工端自更新的服务基址(如 https://console.example.com:7001)。
	// 空则回落到安装包内置的 DefaultUpdateURL;再空视为未配置更新。
	UpdateURL string `yaml:"update_url"`
	// UpdateGitHubRepo 是 GitHub 仓库(owner/repo)。非空时优先直接从 GitHub Release
	// 最新正式版取更新(覆盖 UpdateURL);为空则走 UpdateURL 指向的控制台。
	UpdateGitHubRepo string `yaml:"update_github_repo"`
	// UpdateMirror 是 GitHub Release 安装包的下载加速源前缀(如 https://ghfast.top/),
	// 下载时拼在完整 GitHub 地址之前(如 https://ghfast.top/https://github.com/...)。
	// 仅用于加速安装包下载;版本清单始终直连 GitHub 获取,校验 sha256 来自该清单。为空不加速。
	UpdateMirror string `yaml:"update_mirror"`
	// UpdateAutoCheck 表示登录后自动静默检查一次更新(有新版才弹提示)。默认开启。
	UpdateAutoCheck bool `yaml:"update_auto_check"`
	// EnabledChannels 记住上次启用的通道(通道 ID),下次启动据此恢复本地监听;
	// 不在其中的通道(含新接入通道)默认不启用。
	EnabledChannels []string `yaml:"enabled_channels"`
	// ServerAddrFromPreset / ServerPinFromPreset 记录该值是否来自安装包预置:
	// true 表示员工没手改过,升级到新预置包时自动跟随新值;false 表示员工手填,
	// 永远优先(对应文档「自填值永不被预置覆盖」)。
	ServerAddrFromPreset bool `yaml:"server_addr_from_preset,omitempty"`
	ServerPinFromPreset  bool `yaml:"server_pin_from_preset,omitempty"`
}

// DefaultConfig 返回安装包预置叠加后的默认配置(GUI 与 CLI 同一语义)。
func DefaultConfig() ClientConfig {
	c := ClientConfig{
		RememberUser:    true,
		AutoEnable:      true,
		RefreshSecs:     60,
		PortMin:         13000,
		PortMax:         13999,
		UpdateAutoCheck: true,
	}
	// 安装包预置:仅作为默认值,用户 client.yaml 里的非空值会覆盖它。
	if DefaultServerAddr != "" {
		c.ServerAddr = DefaultServerAddr
		c.ServerAddrFromPreset = true
	}
	if DefaultServerPin != "" {
		c.ServerPin = DefaultServerPin
		c.ServerPinFromPreset = true
	}
	if DefaultUpdateURL != "" {
		c.UpdateURL = DefaultUpdateURL
	}
	if DefaultUpdateGitHubRepo != "" {
		c.UpdateGitHubRepo = DefaultUpdateGitHubRepo
	}
	if DefaultUpdateMirror != "" {
		c.UpdateMirror = DefaultUpdateMirror
	}
	return c
}

// Load 从 path 读客户端配置;文件不存在或损坏时返回预置默认值。
// 预置回落与来源标记逻辑见函数内注释,GUI 与 CLI 共用。
func Load(path string) ClientConfig {
	c := DefaultConfig()
	b, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	// 来源标记必须按文件内容判断:缺字段的老配置视为「员工手填」,不能被
	// DefaultConfig 里的 true 误标成预置值。
	c.ServerAddrFromPreset = false
	c.ServerPinFromPreset = false
	_ = yaml.Unmarshal(b, &c)
	// 预置兜底:老配置/显式留空时回落到安装包内置值(不覆盖用户非空值)。
	if strings.TrimSpace(c.ServerPin) == "" && DefaultServerPin != "" {
		c.ServerPin = DefaultServerPin
	}
	if strings.TrimSpace(c.ServerAddr) == "" && DefaultServerAddr != "" {
		c.ServerAddr = DefaultServerAddr
	}
	// 预置来源标记:标记为真的值(员工没改过)跟随新安装包的预置;标记为假的值
	// (员工手填)保持优先。老配置里恰好等于当前预置的值也补上标记。
	if DefaultServerAddr != "" {
		if c.ServerAddrFromPreset {
			c.ServerAddr = DefaultServerAddr
		}
		c.ServerAddrFromPreset = strings.TrimSpace(c.ServerAddr) == DefaultServerAddr
	} else {
		c.ServerAddrFromPreset = false
	}
	if DefaultServerPin != "" {
		if c.ServerPinFromPreset {
			c.ServerPin = DefaultServerPin
		}
		c.ServerPinFromPreset = SamePin(c.ServerPin, DefaultServerPin)
	} else {
		c.ServerPinFromPreset = false
	}
	if strings.TrimSpace(c.UpdateURL) == "" && DefaultUpdateURL != "" {
		c.UpdateURL = DefaultUpdateURL
	}
	if strings.TrimSpace(c.UpdateGitHubRepo) == "" && DefaultUpdateGitHubRepo != "" {
		c.UpdateGitHubRepo = DefaultUpdateGitHubRepo
	}
	if strings.TrimSpace(c.UpdateMirror) == "" && DefaultUpdateMirror != "" {
		c.UpdateMirror = DefaultUpdateMirror
	}
	// 最后兜底:包内未预置更新源、也没有用户配置时,回落到内置 GitHub 仓库,
	// 保证开箱即可检查更新(见 preset.go)。
	if strings.TrimSpace(c.UpdateURL) == "" && strings.TrimSpace(c.UpdateGitHubRepo) == "" && BuiltinUpdateGitHubRepo != "" {
		c.UpdateGitHubRepo = BuiltinUpdateGitHubRepo
	}
	// 老配置没有这些字段,给默认值兜底。
	if c.RefreshSecs < 5 {
		c.RefreshSecs = 60
	}
	if c.PortMin == 0 && c.PortMax == 0 {
		c.PortMin, c.PortMax = 13000, 13999
	}
	return c
}

// Save 把配置写回 path(先重算来源标记再落盘,0600 权限)。
func Save(path string, c ClientConfig) error {
	// 落盘前重算来源标记:等于当前预置的值视为「未手改」,下次升级预置可自动跟随。
	c.ServerAddrFromPreset = DefaultServerAddr != "" && strings.TrimSpace(c.ServerAddr) == DefaultServerAddr
	c.ServerPinFromPreset = DefaultServerPin != "" && SamePin(c.ServerPin, DefaultServerPin)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}
