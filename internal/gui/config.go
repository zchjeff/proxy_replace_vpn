//go:build cgo

package gui

import (
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"zz/internal/transport"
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
	// 空则回落到安装包内置的 defaultUpdateURL;再空视为未配置更新。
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

func defaultConfig() ClientConfig {
	c := ClientConfig{
		RememberUser:    true,
		AutoEnable:      true,
		RefreshSecs:     60,
		PortMin:         13000,
		PortMax:         13999,
		UpdateAutoCheck: true,
	}
	// 安装包预置:仅作为默认值,用户 client.yaml 里的非空值会覆盖它。
	if defaultServerAddr != "" {
		c.ServerAddr = defaultServerAddr
		c.ServerAddrFromPreset = true
	}
	if defaultServerPin != "" {
		c.ServerPin = defaultServerPin
		c.ServerPinFromPreset = true
	}
	if defaultUpdateURL != "" {
		c.UpdateURL = defaultUpdateURL
	}
	if defaultUpdateGitHubRepo != "" {
		c.UpdateGitHubRepo = defaultUpdateGitHubRepo
	}
	if defaultUpdateMirror != "" {
		c.UpdateMirror = defaultUpdateMirror
	}
	return c
}

// presetPin 返回安装包内置指纹(可能为空)。
func presetPin() string {
	return strings.TrimSpace(defaultServerPin)
}

// samePin 比较两个指纹是否等价(忽略大小写、冒号/空格,按规范形态比对)。
func samePin(a, b string) bool {
	pa, ea := transport.ParsePin(a)
	pb, eb := transport.ParsePin(b)
	return ea == nil && eb == nil && pa == pb
}

// pinMatchesPreset 报告 pin 是否等于安装包内置值;登录页据此把指纹框置为只读。
func pinMatchesPreset(pin string) bool {
	pp := presetPin()
	if pp == "" || strings.TrimSpace(pin) == "" {
		return false
	}
	return samePin(pin, pp)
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
	// 来源标记必须按文件内容判断:缺字段的老配置视为「员工手填」,不能被
	// defaultConfig 里的 true 误标成预置值。
	c.ServerAddrFromPreset = false
	c.ServerPinFromPreset = false
	_ = yaml.Unmarshal(b, &c)
	// 预置兜底:老配置/显式留空时回落到安装包内置值(不覆盖用户非空值)。
	if strings.TrimSpace(c.ServerPin) == "" && defaultServerPin != "" {
		c.ServerPin = defaultServerPin
	}
	if strings.TrimSpace(c.ServerAddr) == "" && defaultServerAddr != "" {
		c.ServerAddr = defaultServerAddr
	}
	// 预置来源标记:标记为真的值(员工没改过)跟随新安装包的预置;标记为假的值
	// (员工手填)保持优先。老配置里恰好等于当前预置的值也补上标记。
	if defaultServerAddr != "" {
		if c.ServerAddrFromPreset {
			c.ServerAddr = defaultServerAddr
		}
		c.ServerAddrFromPreset = strings.TrimSpace(c.ServerAddr) == defaultServerAddr
	} else {
		c.ServerAddrFromPreset = false
	}
	if defaultServerPin != "" {
		if c.ServerPinFromPreset {
			c.ServerPin = defaultServerPin
		}
		c.ServerPinFromPreset = samePin(c.ServerPin, defaultServerPin)
	} else {
		c.ServerPinFromPreset = false
	}
	if strings.TrimSpace(c.UpdateURL) == "" && defaultUpdateURL != "" {
		c.UpdateURL = defaultUpdateURL
	}
	if strings.TrimSpace(c.UpdateGitHubRepo) == "" && defaultUpdateGitHubRepo != "" {
		c.UpdateGitHubRepo = defaultUpdateGitHubRepo
	}
	if strings.TrimSpace(c.UpdateMirror) == "" && defaultUpdateMirror != "" {
		c.UpdateMirror = defaultUpdateMirror
	}
	// 最后兜底:包内未预置更新源、也没有用户配置时,回落到内置 GitHub 仓库,
	// 保证开箱即可检查更新(见 defaults.go)。
	if strings.TrimSpace(c.UpdateURL) == "" && strings.TrimSpace(c.UpdateGitHubRepo) == "" && builtinUpdateGitHubRepo != "" {
		c.UpdateGitHubRepo = builtinUpdateGitHubRepo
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

func saveClientConfig(c ClientConfig) error {
	// 落盘前重算来源标记:等于当前预置的值视为「未手改」,下次升级预置可自动跟随。
	c.ServerAddrFromPreset = defaultServerAddr != "" && strings.TrimSpace(c.ServerAddr) == defaultServerAddr
	c.ServerPinFromPreset = defaultServerPin != "" && samePin(c.ServerPin, defaultServerPin)
	if err := os.MkdirAll(filepath.Dir(configPath()), 0o700); err != nil {
		return err
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(configPath(), b, 0o600)
}
