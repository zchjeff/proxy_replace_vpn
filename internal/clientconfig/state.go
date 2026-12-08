//go:build !agent

package clientconfig

import (
	"os"
	"path/filepath"
)

// StateRoot 返回客户端状态根目录。ZZ_STATE_DIR 环境变量优先(便携部署、自动化
// 测试用临时目录);默认在用户配置目录下按 app 名建子目录——GUI 用 "zz",
// 命令行客户端用 "zz-cli"(见 docs/zz-client.md),两者互不干扰。
func StateRoot(app string) string {
	if dir := os.Getenv("ZZ_STATE_DIR"); dir != "" {
		return dir
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, app)
}

// GUIStateRoot 是 GUI 客户端(zz-gui)的状态根目录。
func GUIStateRoot() string { return StateRoot("zz") }

// CLIStateRoot 是命令行客户端(zz client)的状态根目录。
func CLIStateRoot() string { return StateRoot("zz-cli") }
