//go:build !agent

// 自测用真客户端:走 clientcore 全链路。
//
//	zzselftest <serverAddr> <serverPin> <user> <pass> <tcpChannel> <udpChannel>
//	zzselftest -mode max -conns 2 <server> <pin> <user> <pass> <tcpChannel> <udpChannel>
//	zzselftest -mode hold -hold 30s <server> <pin> <user> <pass> <tcpChannel> <udpChannel>
//	zzselftest -delay 3s <server> <pin> <user> <pass> <tcpChannel> <udpChannel>
//
// 默认 echo 模式做 TCP/UDP 回声校验;max 模式用于验证 max_sessions;
// hold 模式保持本地连接,供脚本验证停用通道/踢会话时连接被断开。
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"zz/internal/clientcore"
	"zz/internal/proto"
	"zz/internal/transport"
)

type eventRecorder struct {
	mu    sync.Mutex
	codes []uint16
}

func (r *eventRecorder) add(ev clientcore.Event) {
	fmt.Fprintf(os.Stderr, "[event] %s %s %s", ev.Type, ev.Channel, ev.Msg)
	if ev.Code != 0 {
		fmt.Fprintf(os.Stderr, " (code=%d)", ev.Code)
	}
	fmt.Fprintln(os.Stderr)
	if ev.Code != 0 {
		r.mu.Lock()
		r.codes = append(r.codes, ev.Code)
		r.mu.Unlock()
	}
}

func (r *eventRecorder) has(code uint16) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.codes {
		if c == code {
			return true
		}
	}
	return false
}

func main() {
	mode := flag.String("mode", "echo", "echo|max|hold")
	conns := flag.Int("conns", 0, "max/hold 模式保持的本地连接数")
	hold := flag.Duration("hold", 0, "hold 模式最长保持时间")
	delay := flag.Duration("delay", 0, "登录后延迟再连接(用于在登录与连接之间注入变更)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: zzselftest [-mode echo|max|hold] [-conns n] [-hold 30s] [-delay 3s] <serverAddr> <serverPinHex> <user> <pass> <tcpChannel> <udpChannel>")
	}
	flag.Parse()
	args := flag.Args()
	if len(args) != 6 {
		flag.Usage()
		os.Exit(2)
	}
	serverAddr, pinHex, user, pass, tcpCh, udpCh := args[0], args[1], args[2], args[3], args[4], args[5]
	pin, err := transport.ParsePin(pinHex)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bad pin:", err)
		os.Exit(1)
	}

	rec := &eventRecorder{}
	c, err := clientcore.New(clientcore.Options{
		ServerAddr: serverAddr,
		ServerPin:  pin,
		StateDir:   os.TempDir() + "/zz-selftest-client",
		Logger:     nil,
		OnEvent:    rec.add,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "new client:", err)
		os.Exit(1)
	}

	ctx := context.Background()
	if err := c.Login(ctx, user, pass); err != nil {
		fmt.Fprintln(os.Stderr, "login:", err)
		c.Close()
		os.Exit(1)
	}
	fmt.Println("PASS login")
	if *delay > 0 {
		time.Sleep(*delay)
	}

	var code int
	switch *mode {
	case "echo":
		code = runEcho(c, tcpCh, udpCh)
	case "max":
		code = runMax(c, tcpCh, *conns, rec)
	case "hold":
		code = runHold(c, tcpCh, *conns, *hold)
	default:
		fmt.Fprintf(os.Stderr, "unknown mode %q\n", *mode)
		code = 2
	}
	c.Close()
	os.Exit(code)
}

func runEcho(c *clientcore.Client, tcpCh, udpCh string) int {
	tcpPort, err := c.ConnectChannel(tcpCh)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect tcp channel:", err)
		return 1
	}
	// TCP 全链路回声
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", tcpPort), 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial local tcp:", err)
		return 1
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	msg := "selftest-tcp-payload"
	if _, err := conn.Write([]byte(msg)); err != nil {
		fmt.Fprintln(os.Stderr, "tcp write:", err)
		return 1
	}
	buf := make([]byte, len(msg))
	if _, err := readFull(conn, buf); err != nil {
		fmt.Fprintln(os.Stderr, "tcp echo:", err)
		return 1
	}
	if string(buf) != msg {
		fmt.Fprintf(os.Stderr, "tcp echo mismatch: %q\n", buf)
		return 1
	}
	fmt.Println("PASS tcp echo via local port")

	udpPort, err := c.ConnectChannel(udpCh)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect udp channel:", err)
		return 1
	}
	pc, err := net.DialTimeout("udp", fmt.Sprintf("127.0.0.1:%d", udpPort), 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial local udp:", err)
		return 1
	}
	defer pc.Close()
	_ = pc.SetDeadline(time.Now().Add(5 * time.Second))
	umsg := "selftest-udp-payload"
	if _, err := pc.Write([]byte(umsg)); err != nil {
		fmt.Fprintln(os.Stderr, "udp write:", err)
		return 1
	}
	ubuf := make([]byte, 1024)
	n, err := pc.Read(ubuf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "udp echo:", err)
		return 1
	}
	if string(ubuf[:n]) != umsg {
		fmt.Fprintf(os.Stderr, "udp echo mismatch: %q\n", ubuf[:n])
		return 1
	}
	fmt.Println("PASS udp echo via local port")

	for _, st := range c.Channels() {
		fmt.Printf("channel %-12s port=%d listening=%v in=%d out=%d\n",
			st.View.ChannelID, st.LocalPort, st.Listening, st.BytesIn.Load(), st.BytesOut.Load())
	}
	fmt.Println("SELFTEST-CLIENT-OK")
	return 0
}

// runMax 先保持 n 条 TCP 连接,再开第 n+1 条,期望服务端返回 E2003。
func runMax(c *clientcore.Client, ch string, n int, rec *eventRecorder) int {
	if n <= 0 {
		n = 2
	}
	port, err := c.ConnectChannel(ch)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect channel:", err)
		return 1
	}
	var held []net.Conn
	for i := 0; i < n; i++ {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, "hold conn %d: %v\n", i, err)
			for _, c := range held {
				c.Close()
			}
			return 1
		}
		held = append(held, conn)
		time.Sleep(300 * time.Millisecond)
	}
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()

	third, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err == nil {
		time.Sleep(1200 * time.Millisecond)
		third.Close()
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !rec.has(proto.E2003) {
		time.Sleep(100 * time.Millisecond)
	}
	if !rec.has(proto.E2003) {
		fmt.Fprintf(os.Stderr, "FAIL max_sessions: 未观察到 E2003 (held=%d port=%d)\n", n, port)
		return 1
	}
	fmt.Printf("PASS E2003 max_sessions (held=%d port=%d)\n", n, port)
	return 0
}

// runHold 建立 n 条 TCP 连接并保持,连接被服务端/agent 关闭时打印 HOLD_CLOSED。
func runHold(c *clientcore.Client, ch string, n int, d time.Duration) int {
	if n <= 0 {
		n = 1
	}
	if d <= 0 {
		d = 30 * time.Second
	}
	port, err := c.ConnectChannel(ch)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect channel:", err)
		return 1
	}
	closed := make(chan int, n)
	for i := 0; i < n; i++ {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, "hold conn %d: %v\n", i, err)
			return 1
		}
		fmt.Printf("HOLD_CONN %d port=%d\n", i, port)
		go func(idx int, conn net.Conn) {
			defer conn.Close()
			buf := make([]byte, 256)
			for {
				if _, err := conn.Read(buf); err != nil {
					fmt.Printf("HOLD_CLOSED %d %v\n", idx, err)
					closed <- idx
					return
				}
			}
		}(i, conn)
		time.Sleep(150 * time.Millisecond)
	}
	fmt.Printf("HOLD_READY port=%d conns=%d\n", port, n)
	select {
	case <-closed:
		return 0
	case <-time.After(d):
		fmt.Println("HOLD_TIMEOUT")
		return 2
	}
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
