// Command zz 是 ZZ 平台的统一入口。三产物共用此源码树:
//
//	zz (全量)      → 服务端 + agent + probe
//	zz -tags agent → 云上 agent(物理剔除签名/存储/控制台代码)
//	zz -tags client→ 客户端 CLI(M4)
package main

import (
	"fmt"
	"os"
)

const usageText = `zz — ZZ 内网服务安全接入平台

用法: zz <子命令> [参数]

子命令:
  version            显示版本
  probe <host:port>  探测 ZZ↔agent 链路双栈可达性
  agent <子命令>     云上 agent 运维(仅全量/agent 构建)
    run               前台运行 agent
    selfcheck         停机体检
    show-config       显示当前生效配置(验签后)
    show-cap          显示本地 cap
    cap set <cidrs>   修改本地 cap(逗号分隔 CIDR 列表)
  server <子命令>    服务端(M2,仅全量构建)
  client <子命令>    命令行客户端(仅全量/client 构建)
    setup             首次配置服务器地址与指纹
    login             登录(交互输入密码)
    run               前台运行(建议用 systemd 常驻)
    status/channels   查看状态 / 通道列表(--json 可选)
    enable/disable    启用 / 停用通道
    logout/update     退出登录 / 更新检查与下载
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "version", "ver":
		err = cmdVersion(os.Args[2:])
	case "probe":
		err = cmdProbe(os.Args[2:])
	case "agent":
		err = cmdAgent(os.Args[2:])
	case "server":
		err = cmdServer(os.Args[2:])
	case "client":
		err = cmdClient(os.Args[2:])
	case "help", "-h", "--help":
		fmt.Print(usageText)
	default:
		fmt.Fprintf(os.Stderr, "zz: 未知子命令 %q\n\n", os.Args[1])
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "zz: %v\n", err)
		// clientcli.ExitError 携带语义化退出码(0/1/78):78 = 需人工干预,
		// systemd 不应自动重启;其余错误统一退出 1。
		os.Exit(clientExitCode(err))
	}
}

// notBuilt 提示该子命令未编入当前产物(build tag 裁剪)。
func notBuilt(name string) error {
	return fmt.Errorf("子命令 %q 未包含在当前构建产物中(见 Makefile 构建矩阵)", name)
}
