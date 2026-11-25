//go:build !agent

// 自测用真客户端:走 clientcore 全链路(登录 → 本地端口 → 回声校验)。
// 用法: zzselftest <serverAddr> <serverPinHex> <user> <pass> <tcpChannel> <udpChannel>
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"zz/internal/clientcore"
	"zz/internal/transport"
)

func main() {
	if len(os.Args) != 7 {
		fmt.Fprintln(os.Stderr, "usage: zzselftest <serverAddr> <serverPinHex> <user> <pass> <tcpChannel> <udpChannel>")
		os.Exit(2)
	}
	serverAddr, pinHex, user, pass, tcpCh, udpCh := os.Args[1], os.Args[2], os.Args[3], os.Args[4], os.Args[5], os.Args[6]
	pin, err := transport.ParsePin(pinHex)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bad pin:", err)
		os.Exit(1)
	}

	c, err := clientcore.New(clientcore.Options{
		ServerAddr: serverAddr,
		ServerPin:  pin,
		StateDir:   os.TempDir() + "/zz-selftest-client",
		Logger:     nil,
		OnEvent:    func(ev clientcore.Event) { fmt.Fprintf(os.Stderr, "[event] %s %s %s\n", ev.Type, ev.Channel, ev.Msg) },
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "new client:", err)
		os.Exit(1)
	}
	defer c.Close()

	if err := c.Login(context.Background(), user, pass); err != nil {
		fmt.Fprintln(os.Stderr, "login:", err)
		os.Exit(1)
	}
	fmt.Println("PASS login")

	// 错密码用户应被拒(E1001)
	// (此处略:单进程内第二个内核验证,见集成测试 TestClientCoreRejections)

	tcpPort, err := c.ConnectChannel(tcpCh)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect tcp channel:", err)
		os.Exit(1)
	}
	// TCP 全链路回声
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", tcpPort), 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial local tcp:", err)
		os.Exit(1)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	msg := "selftest-tcp-payload"
	if _, err := conn.Write([]byte(msg)); err != nil {
		fmt.Fprintln(os.Stderr, "tcp write:", err)
		os.Exit(1)
	}
	buf := make([]byte, len(msg))
	if _, err := readFull(conn, buf); err != nil {
		fmt.Fprintln(os.Stderr, "tcp echo:", err)
		os.Exit(1)
	}
	if string(buf) != msg {
		fmt.Fprintf(os.Stderr, "tcp echo mismatch: %q\n", buf)
		os.Exit(1)
	}
	conn.Close()
	fmt.Println("PASS tcp echo via local port")

	udpPort, err := c.ConnectChannel(udpCh)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect udp channel:", err)
		os.Exit(1)
	}
	pc, err := net.DialTimeout("udp", fmt.Sprintf("127.0.0.1:%d", udpPort), 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial local udp:", err)
		os.Exit(1)
	}
	_ = pc.SetDeadline(time.Now().Add(5 * time.Second))
	umsg := "selftest-udp-payload"
	if _, err := pc.Write([]byte(umsg)); err != nil {
		fmt.Fprintln(os.Stderr, "udp write:", err)
		os.Exit(1)
	}
	ubuf := make([]byte, 1024)
	n, err := pc.Read(ubuf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "udp echo:", err)
		os.Exit(1)
	}
	if string(ubuf[:n]) != umsg {
		fmt.Fprintf(os.Stderr, "udp echo mismatch: %q\n", ubuf[:n])
		os.Exit(1)
	}
	fmt.Println("PASS udp echo via local port")

	// 通道卡状态:本地端口 + 字节计数
	for _, st := range c.Channels() {
		fmt.Printf("channel %-12s port=%d listening=%v in=%d out=%d\n",
			st.View.ChannelID, st.LocalPort, st.Listening, st.BytesIn.Load(), st.BytesOut.Load())
	}
	fmt.Println("SELFTEST-CLIENT-OK")
}

func readFull(conn net.Conn, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := conn.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
