//go:build !agent

package clientconfig

import (
	"strings"

	"zz/internal/transport"
)

// 安装包内置的默认服务器地址、指纹与更新源,由发布流程在编译 zz-gui / zz client 时
// 通过 -ldflags -X 注入,例如:
//
//	go build ... -ldflags "-X zz/internal/clientconfig.DefaultServerAddr=10.0.0.8:7000 \
//	                        -X zz/internal/clientconfig.DefaultServerPin=<64 位 hex>"
//
// 未注入时为空字符串,行为等同旧版(登录页全部手填)。
// 注意:-X 只能给可寻址的 string 变量赋值,不能用 const。
// 读取优先级始终是「用户 client.yaml > 包内预置 > 空」,预置值绝不静默覆盖用户已填的
// 指纹(允许员工在登录页点「更换」后手填)。
//
// DefaultServerAddr 是安装包内置的服务器地址。
var DefaultServerAddr string

// DefaultServerPin 是安装包内置的隧道证书指纹。
var DefaultServerPin string

// DefaultUpdateURL 是安装包内置的自更新服务基址(如 https://console.example.com:7001),
// 为空表示未预置。
var DefaultUpdateURL string

// DefaultUpdateGitHubRepo 是安装包内置的 GitHub 更新源(owner/repo),为空表示未预置。
// 非空时优先于 DefaultUpdateURL。
var DefaultUpdateGitHubRepo string

// DefaultUpdateMirror 是安装包内置的下载加速镜像前缀(可选,如 https://ghfast.top/),
// 为空表示不预置。镜像仅加速安装包下载,清单仍直连获取校验。
var DefaultUpdateMirror string

// BuiltinUpdateGitHubRepo 是最后一道更新源兜底:当安装包没有通过 ldflags 预置任何
// 更新源、员工本机 client.yaml 也没有配置 update_url / update_github_repo 时,直接使用
// 本仓库的公开 GitHub Release 检查更新(latest.json 与各平台安装包由发布流水线生成)。
// 这样「make build-gui」不带参数也能开箱检查更新。私有化部署/改仓库时用
// -ldflags -X zz/internal/clientconfig.BuiltinUpdateGitHubRepo=<owner/repo> 覆盖;
// 显式置空即关闭该兜底。
var BuiltinUpdateGitHubRepo = "zchjeff/proxy_replace_vpn"

// PresetPin 返回安装包内置指纹(可能为空)。
func PresetPin() string {
	return strings.TrimSpace(DefaultServerPin)
}

// SamePin 比较两个指纹是否等价(忽略大小写、冒号/空格,按规范形态比对)。
func SamePin(a, b string) bool {
	pa, ea := transport.ParsePin(a)
	pb, eb := transport.ParsePin(b)
	return ea == nil && eb == nil && pa == pb
}

// PinMatchesPreset 报告 pin 是否等于安装包内置值;登录页据此把指纹框置为只读。
func PinMatchesPreset(pin string) bool {
	pp := PresetPin()
	if pp == "" || strings.TrimSpace(pin) == "" {
		return false
	}
	return SamePin(pin, pp)
}
