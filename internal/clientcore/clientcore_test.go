//go:build !agent

package clientcore

import (
	"net"
	"strings"
	"testing"
	"time"

	"zz/internal/transport"
)

func testClient(t *testing.T, portMin, portMax int) *Client {
	t.Helper()
	pin, err := transport.ParsePin(strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{
		ServerAddr: "127.0.0.1:1", ServerPin: pin,
		StateDir: t.TempDir(), PortMin: portMin, PortMax: portMax,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestLocalPortRange(t *testing.T) {
	c := testClient(t, 14000, 14050)
	ln, err := c.listenLocalTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	if port < 14000 || port > 14050 {
		t.Fatalf("port %d outside configured range", port)
	}
}

func TestLocalPortRangeFallback(t *testing.T) {
	// 占满唯一的候选端口后,应回退到系统随机端口而不是报错。
	busy, err := net.Listen("tcp", "127.0.0.1:14060")
	if err != nil {
		t.Skipf("port 14060 busy: %v", err)
	}
	defer busy.Close()
	c := testClient(t, 14060, 14060)
	ln, err := c.listenLocalTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if got := ln.Addr().(*net.TCPAddr).Port; got == 14060 {
		t.Fatal("should fall back to random port when range is exhausted")
	}
}

// 回归:DisconnectChannel 曾在持 listenersMu 时调 localUDP.close,
// 而 close→sendUDPClose 会再拿 listenersMu 删 udpRefs,UDP 通道有已建立
// 会话( sid≠0)时同 goroutine 重入,永久死锁。
func TestDisconnectUDPChannelWithFlowNoDeadlock(t *testing.T) {
	c := testClient(t, 0, 0)
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	lu := &localUDP{
		channelID: "ch-udp-deadlock",
		pc:        pc,
		client:    c,
		flows:     map[string]*udpFlow{"127.0.0.1:1": {sid: 7}},
	}
	c.listenersMu.Lock()
	c.udps["ch-udp-deadlock"] = lu
	c.listenersMu.Unlock()

	done := make(chan struct{})
	go func() {
		c.DisconnectChannel("ch-udp-deadlock")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("DisconnectChannel 死锁:sendUDPClose 在持锁路径内重入 listenersMu")
	}
	if _, still := c.udps["ch-udp-deadlock"]; still {
		t.Fatal("通道应已从 udps 摘除")
	}
}

func TestReconnectAndRTTDefaults(t *testing.T) {
	c := testClient(t, 0, 0)
	if got := c.RTT(); got != 0 {
		t.Fatalf("initial rtt = %v", got)
	}
	attempt, next, reason := c.ReconnectInfo()
	if attempt != 0 || !next.IsZero() || reason != "" {
		t.Fatalf("initial reconnect info = %d %v %q", attempt, next, reason)
	}
	c.SetPortRange(15000, 15010)
	if c.opts.PortMin != 15000 || c.opts.PortMax != 15010 {
		t.Fatalf("SetPortRange not applied: %+v", c.opts)
	}
}

func TestCertInfoAndLogoutReason(t *testing.T) {
	c := testClient(t, 0, 0)
	c.setCertInfo(2, 2)
	if n, q := c.CertInfo(); n != 2 || q != 2 {
		t.Fatalf("CertInfo = %d/%d", n, q)
	}
	// 服务端未给配额时按 2 张兜底;负数计数归零。
	c.setCertInfo(-1, 0)
	if n, q := c.CertInfo(); n != 0 || q != 2 {
		t.Fatalf("CertInfo fallback = %d/%d", n, q)
	}
	c.recMu.Lock()
	c.logoutReason = "测试原因"
	c.recMu.Unlock()
	if got := c.LogoutReason(); got != "测试原因" {
		t.Fatalf("LogoutReason = %q", got)
	}
}
