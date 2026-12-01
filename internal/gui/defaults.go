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
// 指纹(允许员工在登录页点「修改」后手填)。
var defaultServerAddr string
var defaultServerPin string

// defaultUpdateURL 是安装包内置的自更新服务基址(如 https://console.example.com:7001),
// 由发布流程用 -ldflags -X zz/internal/gui.defaultUpdateURL=... 注入;为空表示未预置。
var defaultUpdateURL string

// defaultUpdateGitHubRepo 是安装包内置的 GitHub 更新源(owner/repo),
// 由发布流程用 -ldflags -X zz/internal/gui.defaultUpdateGitHubRepo=... 注入;为空表示未预置。
// 非空时优先于 defaultUpdateURL。
var defaultUpdateGitHubRepo string
