//go:build !agent

// Package clientcli 是 Linux 命令行客户端(zz client)的实现:登录、前台守护、
// 通道管理(本地 IPC 实时生效)、自更新检查。与桌面端(zz-gui)共享 clientconfig
// 配置层与 clientcore 内核,但使用独立状态目录(默认 ~/.config/zz-cli),互不干扰。
// 纯 Go 无 cgo,不进 agent 二进制。
package clientcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zz/internal/clientconfig"
	"zz/internal/clientcore"
	"zz/internal/proto"
)

// Client 是 CLI 依赖的客户端内核能力。生产实现是 *clientcore.Client;
// 测试用假实现替换,不需要真实网络。
type Client interface {
	Login(ctx context.Context, user, password string) error
	Resume(ctx context.Context) error
	EnrollDevice() error
	Logout()
	LogoutReason() string
	State() clientcore.State
	User() string
	RTT() time.Duration
	ReconnectInfo() (attempt int, next time.Time, reason string)
	Channels() []*clientcore.ChannelStatus
	RefreshChannels()
	ConnectChannel(channelID string) (int, error)
	DisconnectChannel(channelID string)
	CertInfo() (count, quota int)
	Close()
}

// 保证生产内核始终满足 CLI 依赖。
var _ Client = (*clientcore.Client)(nil)

// 退出码约定(systemd 据此决定是否拉起):
//   - 0:正常停止(SIGTERM 优雅退出、无异常);
//   - 1:暂时性错误,可自动重启(网络不可达、恢复连接失败等);
//   - 78:需要人工干预,不要自动重启(未配置、未登录、令牌失效、已登出)。
//
// 78 选自 sysexits.h 的 EX_CONFIG:配置/凭证问题,重试无意义。
const (
	ExitOK   = 0
	ExitFail = 1
	ExitStop = 78
)

// ExitError 携带进程退出码;cmd/zz 据此设置 os.Exit。
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string { return e.Msg }

func exitf(code int, format string, a ...any) error {
	return &ExitError{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// ---- 状态目录与路径 ----

// SocketName 是 CLI 守护进程的本地 IPC socket 文件名(在状态目录内)。
const SocketName = "zz-cli.sock"

// ResolveStateDir 解析状态目录:显式 flag 优先,其次 ZZ_STATE_DIR 环境变量,
// 最后默认 ~/.config/zz-cli(GUI 用 ~/.config/zz,两者互不干扰)。
func ResolveStateDir(flagVal string) string {
	if v := strings.TrimSpace(flagVal); v != "" {
		return v
	}
	return clientconfig.CLIStateRoot()
}

// ConfigPath 返回状态目录下的 client.yaml 路径。
func ConfigPath(stateDir string) string { return filepath.Join(stateDir, "client.yaml") }

// SocketPath 返回状态目录下的 IPC socket 路径。
func SocketPath(stateDir string) string { return filepath.Join(stateDir, SocketName) }

// StatePath 返回状态目录下的 state.json(token)路径。
func StatePath(stateDir string) string { return filepath.Join(stateDir, "state.json") }

// loadConfig 读取状态目录下的客户端配置(文件不存在返回预置默认值)。
func loadConfig(stateDir string) clientconfig.ClientConfig {
	return clientconfig.Load(ConfigPath(stateDir))
}

// hasLoginState 报告是否已有登录令牌(state.json 存在)。
func hasLoginState(stateDir string) bool {
	_, err := os.Stat(StatePath(stateDir))
	return err == nil
}

// ---- 错误翻译(与 GUI humanErr 同源,提示文案适配命令行场景) ----

// humanErr 把跨端错误码翻译成面向用户的中文提示,并保留错误码便于对账/报障。
// 非 ZZ 错误(不含错误码)原样返回,避免吞掉信息。
func humanErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	code := ""
	for _, c := range []string{"E4001", "E1001", "E1002", "E1003", "E1004", "E2001", "E2002", "E2003", "E2004", "E2010", "E3001", "E3002", "E3003"} {
		if strings.Contains(msg, c) {
			code = c
			break
		}
	}
	if code == "" {
		return msg
	}
	hint := map[string]string{
		"E1001": "账号或密码不对",
		"E1002": "尝试过于频繁被临时锁定,请稍后再试",
		"E1003": "登录状态已过期,请重新 zz client login",
		"E1004": "设备证书无效或已被吊销",
		"E2001": "没有该通道的授权",
		"E2002": "通道已停用或已删除",
		"E2003": "并发会话超限,请稍后重试",
		"E2004": "当前不在允许的使用时间段",
		"E2010": "云端 agent 暂无可用配置,等控制台重新下发后再试",
		"E3001": "连不上云端 agent,请稍后重试",
		"E3002": "通道目标超出白名单被 agent 拒绝,请联系管理员",
		"E3003": "后端服务连接失败",
		"E4001": "本地端口冲突,可在 setup 里调整端口范围",
	}[code]
	if hint == "" {
		return msg
	}
	return hint + "(" + code + ")"
}

// isAuthError 报告恢复登录是否因凭证问题失败(此类错误重试无意义)。
func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	var pe *proto.Error
	if errors.As(err, &pe) {
		return pe.Code >= 1000 && pe.Code < 2000
	}
	for _, c := range []string{"E1001", "E1002", "E1003", "E1004"} {
		if strings.Contains(err.Error(), c) {
			return true
		}
	}
	return strings.Contains(err.Error(), "无保存的登录状态")
}
