//go:build !agent && !client

// 全链路测试:真 clientcore(登录/本地端口/断线重连)↔ 真 ZZ 服务端 ↔
// 真 agent ↔ 本地回声后端。验证 C 端可见的一切行为。
package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"zz/internal/clientcore"
	"zz/internal/proto"
	"zz/internal/transport"
)

func quietLogger() *slog.Logger {
	if v := os.Getenv("ZZ_TEST_VERBOSE"); v != "" {
		return slog.Default()
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

// clientHarness 在 serverHarness 之上叠一个客户端内核。
func newClientHarness(t *testing.T) (*serverHarness, *clientcore.Client, clientcore.Options) {
	t.Helper()
	h := newServerHarness(t)

	opts := clientcore.Options{
		ServerAddr: h.gwAddr,
		ServerPin:  transport.Fingerprint(h.sg.TunnelCert.Certificate[0]),
		StateDir:   t.TempDir(),
		Logger:     quietLogger(),
		OnEvent:    func(clientcore.Event) {},
	}
	client, err := clientcore.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return h, client, opts
}

// dialLocal127 经客户端本地端口打一条 TCP 到回声后端。
func dialLocal127(t *testing.T, port int, msg string) (string, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(msg)); err != nil {
		return "", err
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func udpLocalEcho(t *testing.T, port int, msg string) (string, error) {
	t.Helper()
	pc, err := net.DialTimeout("udp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		return "", err
	}
	defer pc.Close()
	_ = pc.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := pc.Write([]byte(msg)); err != nil {
		return "", err
	}
	buf := make([]byte, 1024)
	n, err := pc.Read(buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}

func TestClientCoreEndToEnd(t *testing.T) {
	h, client, _ := newClientHarness(t)

	// 登录:通道卡就位
	if err := client.Login(context.Background(), "u1", h.userPW); err != nil {
		t.Fatalf("login: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool { return client.State() == clientcore.StateConnected })
	chs := client.Channels()
	if len(chs) == 0 {
		t.Fatal("no channels after login")
	}

	// 两个通道开本地监听
	tcpPort, udpPort := 0, 0
	for _, ch := range chs {
		switch ch.View.ChannelID {
		case "ch-a-tcp":
			p, err := client.ConnectChannel("ch-a-tcp")
			if err != nil {
				t.Fatalf("connect ch-a-tcp: %v", err)
			}
			tcpPort = p
		case "ch-a-udp":
			p, err := client.ConnectChannel("ch-a-udp")
			if err != nil {
				t.Fatalf("connect ch-a-udp: %v", err)
			}
			udpPort = p
		}
	}
	if tcpPort == 0 || udpPort == 0 {
		t.Fatalf("missing channel ports: tcp=%d udp=%d", tcpPort, udpPort)
	}

	// TCP 全链路 echo:clientcore 本地端口 → 网关 → agent → 回声后端
	if got, err := dialLocal127(t, tcpPort, "hello fullchain"); err != nil || got != "hello fullchain" {
		t.Fatalf("tcp echo: got %q err %v", got, err)
	}
	// UDP:两跳 DNS 风格(两个客户端 socket = 两条 agent 会话)
	if got, err := udpLocalEcho(t, udpPort, "dns-query-1"); err != nil || got != "dns-query-1" {
		t.Fatalf("udp echo 1: got %q err %v", got, err)
	}
	if got, err := udpLocalEcho(t, udpPort, "dns-query-2"); err != nil || got != "dns-query-2" {
		t.Fatalf("udp echo 2: got %q err %v", got, err)
	}

	// 字节计数可见
	waitFor(t, 3*time.Second, func() bool {
		for _, ch := range client.Channels() {
			if ch.View.ChannelID == "ch-a-tcp" && ch.BytesIn.Load() > 0 && ch.BytesOut.Load() > 0 {
				return true
			}
		}
		return false
	})

	// 断链重连:杀掉服务端↔agent 的隧道;服务端自动重拨,客户端维持循环照常
	h.srv.Tunnels().KillAllTunnels()
	// 客户端可能短暂看到 Reconnecting,也可能无感(服务端腿断,客户端腿没断)
	waitFor(t, 20*time.Second, func() bool {
		got, err := dialLocal127(t, tcpPort, "after-reconnect")
		return err == nil && got == "after-reconnect"
	})

	// 断开通道:本地端口停止
	client.DisconnectChannel("ch-a-tcp")
	waitFor(t, 2*time.Second, func() bool {
		for _, ch := range client.Channels() {
			if ch.View.ChannelID == "ch-a-tcp" {
				return !ch.Listening
			}
		}
		return false
	})
}

// TestClientCoreRejections:无授权/错密码场景的 E 码语义。
func TestClientCoreRejections(t *testing.T) {
	h, client, _ := newClientHarness(t)
	_ = h

	// 错密码 → E1001
	err := client.Login(context.Background(), "u1", "wrong-password")
	if err == nil {
		t.Fatal("wrong password must fail")
	}
	if pe, ok := err.(*proto.Error); !ok || pe.Code != proto.E1001 {
		t.Fatalf("want E1001, got %v", err)
	}

	// 登录成功后连无授权通道 → E2001
	if err := client.Login(context.Background(), "u1", h.userPW); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return client.State() == clientcore.StateConnected })
	if _, err := client.ConnectChannel("ch-b-tcp"); err == nil {
		t.Fatal("unauthorized channel must fail")
	} else if pe, ok := err.(*proto.Error); !ok || pe.Code != proto.E2001 {
		t.Fatalf("want E2001, got %v", err)
	}

	// 不存在的通道 → E2001
	if _, err := client.ConnectChannel("ch-nope"); err == nil {
		t.Fatal("missing channel must fail")
	}
}

// TestClientResume:token 落盘后 Resume 免密恢复。
func TestClientResume(t *testing.T) {
	h, client, opts := newClientHarness(t)
	if err := client.Login(context.Background(), "u1", h.userPW); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return client.State() == clientcore.StateConnected })

	// 新内核(同 StateDir)直接 Resume
	c2, err := clientcore.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if err := c2.Resume(context.Background()); err != nil {
		t.Fatalf("resume: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool { return c2.State() == clientcore.StateConnected })
	if c2.User() != "u1" {
		t.Fatalf("resume user: %q", c2.User())
	}
	if len(c2.Channels()) == 0 {
		t.Fatal("resume channels empty")
	}
}

func TestDisabledUserLosesSessions(t *testing.T) {
	h, c, _ := newClientHarness(t)
	ctx := context.Background()
	if err := c.Login(ctx, "u1", h.userPW); err != nil {
		t.Fatal(err)
	}
	tcpPort, err := c.ConnectChannel("ch-a-tcp")
	if err != nil {
		t.Fatal(err)
	}
	udpPort, err := c.ConnectChannel("ch-a-udp")
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", tcpPort))
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	tcp.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err = tcp.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err = io.ReadFull(tcp, b[:]); err != nil {
		t.Fatal(err)
	}
	if got, err := udpLocalEcho(t, udpPort, "udp"); err != nil || got != "udp" {
		t.Fatalf("UDP %q: %v", got, err)
	}
	u, err := h.st.UserByName(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if err = h.st.SetUserStatus(ctx, u.ID, "disabled"); err != nil {
		t.Fatal(err)
	}
	h.srv.KickUser(u.ID, "账号禁用")
	waitFor(t, 3*time.Second, func() bool { return c.State() == clientcore.StateDisconnected })
	if c.LogoutReason() != "账号禁用" || len(c.Channels()) != 0 || c.User() != "" {
		t.Fatal("登出后原因或通道状态错误")
	}
	if _, err = tcp.Read(b[:]); err == nil {
		t.Fatal("已建立的 TCP 连接仍能读取")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("已有连接未被主动关闭")
	}
	if got, err := dialLocal127(t, tcpPort, "new"); err == nil {
		t.Fatalf("仍能访问 TCP: %q", got)
	}
	// 重新绑定原 UDP 端口,验证客户端已撤销监听。
	pc, err := net.ListenPacket("udp", fmt.Sprintf("127.0.0.1:%d", udpPort))
	if err != nil {
		t.Fatal(err)
	}
	pc.Close()
	if err = c.Login(ctx, "u1", h.userPW); err == nil {
		t.Fatal("禁用后仍可登录")
	}
}
