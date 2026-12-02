//go:build cgo

package gui

// 安装包内置的默认服务器地址与指纹,由发布流程在编译 zz-gui 时通过
// -ldflags -X 注入,例如:
//
//	go build ... -ldflags "-X zz/internal/gui.defaultServerAddr=10.0.0.8:7000 \
//	                        -X zz/internal/gui.defaultServerPin=<64 位 hex>"
//
// 未注入时为空字符串,行为等同旧版(登录页全部手填)。
// 注意:-X 只能给可寻址的 string 变量赋值,不能用 const。
// 读取优先级始终是「用户 client.yaml > 包内预置 > 空」,预置值绝不静默覆盖用户已填的
// 指纹(允许员工在登录页点「更换」后手填)。
var defaultServerAddr string
var defaultServerPin string

// defaultUpdateURL 是安装包内置的自更新服务基址(如 https://console.example.com:7001),
// 由发布流程用 -ldflags -X zz/internal/gui.defaultUpdateURL=... 注入;为空表示未预置。
var defaultUpdateURL string

// defaultUpdateGitHubRepo 是安装包内置的 GitHub 更新源(owner/repo),
// 由发布流程用 -ldflags -X zz/internal/gui.defaultUpdateGitHubRepo=... 注入;为空表示未预置。
// 非空时优先于 defaultUpdateURL。
var defaultUpdateGitHubRepo string

// builtinUpdateGitHubRepo 是最后一道更新源兜底:当安装包没有通过 ldflags 预置任何更新源、
// 员工本机 client.yaml 也没有配置 update_url / update_github_repo 时,直接使用本仓库的
// 公开 GitHub Release 检查更新(latest.json 与各平台安装包由发布流水线生成)。
// 这样「make build-gui」不带参数也能开箱检查更新。私有化部署/改仓库时用
// -ldflags -X zz/internal/gui.builtinUpdateGitHubRepo=<owner/repo> 覆盖;显式置空即关闭该兜底。
var builtinUpdateGitHubRepo = "zchjeff/proxy_replace_vpn"

// defaultUpdateMirror 是安装包内置的下载加速镜像前缀(可选),由发布流程用
// -ldflags -X zz/internal/gui.defaultUpdateMirror=... 注入(如 https://ghfast.top/);
// 为空表示不预置,员工可在设置里自行填写。镜像仅加速安装包下载,清单仍直连 GitHub 校验。
var defaultUpdateMirror string
