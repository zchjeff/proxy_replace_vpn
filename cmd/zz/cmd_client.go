//go:build !agent

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"zz/internal/clientcli"
)

// clientUsage 是 zz client 的用法说明。flag 解析按 agent 子命令的惯例:
// 每个子命令一个 FlagSet,--state-dir 为公共参数。
const clientUsage = `用法: zz client <子命令> [参数]

Linux 命令行客户端:登录一次、常驻运行,把内网通道映射成本地端口。

子命令:
  setup               首次配置:--server <host:port> --pin <64位指纹> [--alt-server <host:port>]
  login               登录并保存令牌(密码交互输入,免回显;-u 指定账号)
  run                 前台运行守护进程:恢复上次启用的通道,建议用 systemd 常驻
  status              查看连接状态(--json 输出 JSON)
  channels            列出可用通道(--json 输出 JSON)
  enable <id...>      启用通道并记住(高危通道会提示)
  disable <id...>     停用通道并记住
  logout              退出登录并清除令牌(设备证书保留)
  update <动作>       check 检查更新 / download 下载安装包(校验后打印安装命令)

公共参数(所有子命令):
  --state-dir <目录>  状态目录(默认 ~/.config/zz-cli;环境变量 ZZ_STATE_DIR 优先)

选项可以写在子命令任意位置(如 zz client enable ch-a-01 --state-dir X)。
`

func cmdClient(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, clientUsage)
		os.Exit(2)
	}
	var err error
	switch args[0] {
	case "setup":
		err = clientSetup(args[1:])
	case "login":
		err = clientLogin(args[1:])
	case "run":
		err = clientRun(args[1:])
	case "status":
		err = clientStatus(args[1:])
	case "channels":
		err = clientChannels(args[1:])
	case "enable":
		err = clientEnable(args[1:])
	case "disable":
		err = clientDisable(args[1:])
	case "logout":
		err = clientLogout(args[1:])
	case "update":
		err = clientUpdate(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "zz client: 未知子命令 %q\n\n", args[0])
		fmt.Fprint(os.Stderr, clientUsage)
		os.Exit(2)
	}
	return err
}

// clientStateDirFlag 注册公共的 --state-dir 参数。
func clientStateDirFlag(fs *flag.FlagSet) *string {
	return fs.String("state-dir", "", "状态目录(默认 ~/.config/zz-cli;环境变量 ZZ_STATE_DIR 优先)")
}

// clientSplitArgs 把参数重排为「选项在前、位置参数在后」两组。
// Go 的 flag 包遇到首个位置参数就停止解析,像 `zz client enable ch-a --state-dir X`
// 会把选项误当通道 ID;这里在解析前手工分拣。valueFlags 是会消费下一个独立
// 参数的选项名集合(布尔选项如 --json 不在其中,须显式写 --json=true 才带值)。
func clientSplitArgs(args []string, valueFlags map[string]bool) (flags, rest []string) {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" { // 约定:-- 之后全部是位置参数
			return flags, append(rest, args[i+1:]...)
		}
		if len(tok) > 1 && tok[0] == '-' {
			flags = append(flags, tok)
			if !strings.Contains(tok, "=") {
				name := strings.TrimLeft(tok, "-")
				if valueFlags[name] && i+1 < len(args) {
					i++
					flags = append(flags, args[i])
				}
			}
			continue
		}
		rest = append(rest, tok)
	}
	return flags, rest
}

// clientParseArgs 在 clientSplitArgs 的基础上完成解析,返回位置参数。
func clientParseArgs(fs *flag.FlagSet, args []string, valueFlags map[string]bool) ([]string, error) {
	flags, rest := clientSplitArgs(args, valueFlags)
	if err := fs.Parse(flags); err != nil {
		return nil, err
	}
	return append(rest, fs.Args()...), nil
}

// clientExitCode 从 clientcli.ExitError 提取进程退出码(78=需人工干预,不自动重启)。
func clientExitCode(err error) int {
	var ec *clientcli.ExitError
	if errors.As(err, &ec) {
		return ec.Code
	}
	return 1
}

func clientSetup(args []string) error {
	fs := flag.NewFlagSet("client setup", flag.ContinueOnError)
	stateDir := clientStateDirFlag(fs)
	server := fs.String("server", "", "ZZ 服务器地址(如 10.0.0.8:7000)")
	pin := fs.String("pin", "", "ZZ 服务器证书指纹(64 位十六进制)")
	alt := fs.String("alt-server", "", "备用服务器地址(可选)")
	portMin := fs.Int("port-min", 0, "本地监听端口范围起始")
	portMax := fs.Int("port-max", 0, "本地监听端口范围结束")
	refresh := fs.Int("refresh-secs", 0, "通道列表刷新间隔(秒)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "用法: zz client setup --server <host:port> --pin <64位指纹> [--alt-server ...]")
		os.Exit(2)
	}
	return clientcli.Setup(clientcli.ResolveStateDir(*stateDir), *server, *pin, *alt, *portMin, *portMax, *refresh)
}

func clientLogin(args []string) error {
	fs := flag.NewFlagSet("client login", flag.ContinueOnError)
	stateDir := clientStateDirFlag(fs)
	user := fs.String("u", "", "账号(默认沿用上次登录账号)")
	server := fs.String("server", "", "覆盖服务器地址并持久化(可选)")
	pin := fs.String("pin", "", "覆盖服务器指纹并持久化(可选)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "用法: zz client login [-u 账号] [--server ...] [--pin ...]")
		os.Exit(2)
	}
	return clientcli.Login(clientcli.ResolveStateDir(*stateDir), *user, *server, *pin)
}

func clientRun(args []string) error {
	fs := flag.NewFlagSet("client run", flag.ContinueOnError)
	stateDir := clientStateDirFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "用法: zz client run")
		os.Exit(2)
	}
	return clientcli.RunDaemon(clientcli.ResolveStateDir(*stateDir))
}

func clientStatus(args []string) error {
	fs := flag.NewFlagSet("client status", flag.ContinueOnError)
	stateDir := clientStateDirFlag(fs)
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "用法: zz client status [--json]")
		os.Exit(2)
	}
	return clientcli.Status(clientcli.ResolveStateDir(*stateDir), *asJSON)
}

func clientChannels(args []string) error {
	fs := flag.NewFlagSet("client channels", flag.ContinueOnError)
	stateDir := clientStateDirFlag(fs)
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "用法: zz client channels [--json]")
		os.Exit(2)
	}
	return clientcli.ListChannels(clientcli.ResolveStateDir(*stateDir), *asJSON)
}

func clientEnable(args []string) error {
	return clientToggle("enable", args)
}

func clientDisable(args []string) error {
	return clientToggle("disable", args)
}

func clientToggle(name string, args []string) error {
	fs := flag.NewFlagSet("client "+name, flag.ContinueOnError)
	stateDir := clientStateDirFlag(fs)
	ids, err := clientParseArgs(fs, args, map[string]bool{"state-dir": true})
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		fmt.Fprintf(os.Stderr, "用法: zz client %s <通道ID> [通道ID...](见 zz client channels)\n", name)
		os.Exit(2)
	}
	if name == "enable" {
		return clientcli.Enable(clientcli.ResolveStateDir(*stateDir), ids)
	}
	return clientcli.Disable(clientcli.ResolveStateDir(*stateDir), ids)
}

func clientLogout(args []string) error {
	fs := flag.NewFlagSet("client logout", flag.ContinueOnError)
	stateDir := clientStateDirFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "用法: zz client logout")
		os.Exit(2)
	}
	return clientcli.Logout(clientcli.ResolveStateDir(*stateDir))
}

func clientUpdate(args []string) error {
	fs := flag.NewFlagSet("client update", flag.ContinueOnError)
	stateDir := clientStateDirFlag(fs)
	out := fs.String("out", "", "下载目录(默认状态目录)")
	rest, err := clientParseArgs(fs, args, map[string]bool{"state-dir": true, "out": true})
	if err != nil {
		return err
	}
	if len(rest) != 1 || (rest[0] != "check" && rest[0] != "download") {
		fmt.Fprintln(os.Stderr, "用法: zz client update <check|download> [--out 目录]")
		os.Exit(2)
	}
	return clientcli.Update(clientcli.ResolveStateDir(*stateDir), rest[0], *out)
}
