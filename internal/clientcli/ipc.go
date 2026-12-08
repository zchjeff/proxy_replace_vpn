//go:build !agent

package clientcli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

// IPC 协议:守护进程在状态目录下监听 unix socket(zz-cli.sock,0600),
// 一连接一请求一应答,均为单行 JSON。CLI 子命令(status/channels/enable/
// disable/logout)优先走 IPC 实时操作运行中的守护进程;连不上 socket 则走离线路径。
type ipcRequest struct {
	Cmd  string   `json:"cmd"`            // status | channels | enable | disable | logout
	Args []string `json:"args,omitempty"` // enable/disable 的通道 ID 列表
}

type ipcResponse struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

// errDaemonNotRunning 是「socket 连不上」的哨兵错误:调用方据此走离线路径。
var errDaemonNotRunning = errors.New("守护进程未运行")

// ipcCall 向运行中的守护进程发一条请求并等待应答。
// socket 不存在/连不上返回 errDaemonNotRunning;守护进程应答失败返回其错误。
func ipcCall(stateDir string, req ipcRequest) (json.RawMessage, error) {
	conn, err := net.DialTimeout("unix", SocketPath(stateDir), 2*time.Second)
	if err != nil {
		return nil, errDaemonNotRunning
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return nil, fmt.Errorf("发送 IPC 请求失败: %w", err)
	}
	var resp ipcResponse
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&resp); err != nil {
		return nil, fmt.Errorf("读取 IPC 应答失败: %w", err)
	}
	if !resp.OK {
		return nil, errors.New(resp.Error)
	}
	return resp.Data, nil
}

// daemonRunning 报告守护进程是否在监听 IPC socket。
func daemonRunning(stateDir string) bool {
	conn, err := net.DialTimeout("unix", SocketPath(stateDir), time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// writeIPCResponse 按协议写一条应答(单行 JSON + 换行)。
func writeIPCResponse(w io.Writer, resp ipcResponse) error {
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return err
	}
	return nil
}

// ensureSocketFree 检查 socket 占用:能连上说明已有守护进程在运行(报错);
// 连不上但文件存在则是残留的死 socket,删除后由调用方重绑。
func ensureSocketFree(sockPath string) error {
	conn, err := net.DialTimeout("unix", sockPath, time.Second)
	if err == nil {
		conn.Close()
		return fmt.Errorf("zz client 已在运行(IPC: %s);如需重启请先停掉现有进程", sockPath)
	}
	if _, serr := os.Stat(sockPath); serr == nil {
		if rerr := os.Remove(sockPath); rerr != nil {
			return fmt.Errorf("清理残留 socket %s 失败: %w", sockPath, rerr)
		}
	}
	return nil
}
