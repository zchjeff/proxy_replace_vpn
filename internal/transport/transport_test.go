package transport

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"zz/internal/proto"
)

func testCerts(t *testing.T) (server, client tls.Certificate) {
	t.Helper()
	var err error
	server, err = NewSelfSigned("zz-server", []net.IP{net.ParseIP("127.0.0.1")}, nil, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	client, err = NewSelfSigned("zz-client", nil, nil, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func startListener(t *testing.T) (*DualListener, string, tls.Certificate, tls.Certificate) {
	t.Helper()
	server, client := testCerts(t)
	for i := 0; i < 5; i++ {
		port := freePort(t)
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		ln, err := Listen(addr, ServerConfig{
			ALPN:      "zz-agent/1",
			Cert:      server,
			ClientPin: Fingerprint(client.Certificate[0]),
		})
		if err == nil {
			return ln, addr, server, client
		}
	}
	t.Fatal("cannot bind ephemeral port")
	return nil, "", tls.Certificate{}, tls.Certificate{}
}

func itoa(i int) string { return strconv.Itoa(i) }

func testDialer(addr string, server, client tls.Certificate, force string) *Dialer {
	d := &Dialer{
		ALPN:        "zz-agent/1",
		ServerPin:   Fingerprint(server.Certificate[0]),
		Cert:        &client,
		QUICTimeout: 2 * time.Second,
		TCPConns:    2,
	}
	switch force {
	case "tcp":
		d.ForceTCP = true
	case "quic":
		d.ForceQUIC = true
	}
	return d
}

// 隧道回环:控制流帧 + 数据报双向 + 双向指纹固定。
func roundTrip(t *testing.T, force string) {
	t.Helper()
	ln, addr, server, client := startListener(t)
	defer ln.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := testDialer(addr, server, client, force).Dial(ctx, addr)
	if err != nil {
		t.Fatalf("[%s] dial: %v", force, err)
	}
	defer conn.Close()
	if conn.Transport() != force {
		t.Fatalf("transport = %s, want %s", conn.Transport(), force)
	}

	if got := conn.PeerPin(); got != Fingerprint(server.Certificate[0]) {
		t.Fatalf("client peer pin mismatch: %s", got)
	}

	// 服务端接受隧道
	go func() {
		c, err := ln.Accept(ctx)
		if err != nil {
			t.Errorf("[%s] server accept: %v", force, err)
			return
		}
		defer c.Close()
		if got := c.PeerPin(); got != Fingerprint(client.Certificate[0]) {
			t.Errorf("[%s] server peer pin mismatch: %s", force, got)
		}
		role, s, err := c.AcceptStream(ctx)
		if err != nil {
			t.Errorf("[%s] server accept stream: %v", force, err)
			return
		}
		if role != proto.RoleControl {
			t.Errorf("[%s] role = %v", force, role)
		}
		env, err := proto.ReadControlFrame(s)
		if err != nil {
			t.Errorf("[%s] server read ping: %v", force, err)
			return
		}
		if err := proto.WriteControlFrame(s, env.Reply(proto.TypePong, proto.Pong{SentAt: 99})); err != nil {
			t.Errorf("[%s] server write pong: %v", force, err)
			return
		}
		// 数据报回环;连接关闭/测试收尾时静默退出
		for {
			b, err := c.ReceiveDatagram(ctx)
			if err != nil {
				return
			}
			if err := c.SendDatagram(b); err != nil {
				return
			}
		}
	}()

	// 控制流
	cs, err := conn.OpenStream(ctx, proto.RoleControl)
	if err != nil {
		t.Fatalf("open control: %v", err)
	}
	if err := proto.WriteControlFrame(cs, proto.NewEnvelope(proto.TypePing, proto.Ping{SentAt: 42})); err != nil {
		t.Fatal(err)
	}
	env, err := proto.ReadControlFrame(cs)
	if err != nil {
		t.Fatalf("read pong: %v", err)
	}
	if env.Type != proto.TypePong {
		t.Fatalf("got %s, want pong", env.Type)
	}
	var pong proto.Pong
	if err := env.Decode(&pong); err != nil {
		t.Fatal(err)
	}
	if pong.SentAt != 99 {
		t.Fatalf("pong payload mismatch: %+v", pong)
	}

	// 数据报双向
	frame := proto.EncodeDatagram(nil, 7, []byte("hello-udp"))
	if frame == nil {
		t.Fatal("EncodeDatagram returned nil")
	}
	if err := conn.SendDatagram(frame); err != nil {
		t.Fatalf("send datagram: %v", err)
	}
	got, err := conn.ReceiveDatagram(ctx)
	if err != nil {
		t.Fatalf("recv datagram: %v", err)
	}
	sid, payload, err := proto.DecodeDatagram(got)
	if err != nil {
		t.Fatal(err)
	}
	if sid != 7 || string(payload) != "hello-udp" {
		t.Fatalf("datagram mismatch: sid=%d payload=%q", sid, payload)
	}
}

func TestRoundTripQUIC(t *testing.T) { roundTrip(t, "quic") }
func TestRoundTripTCP(t *testing.T)  { roundTrip(t, "tcp") }

func TestWrongServerPinFails(t *testing.T) {
	ln, addr, server, client := startListener(t)
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	d := testDialer(addr, server, client, "")
	d.ServerPin = Pin("00" + string(Fingerprint(server.Certificate[0]))[:62]) // 错指纹
	if _, err := d.Dial(ctx, addr); err == nil {
		t.Fatal("wrong server pin must fail handshake")
	}
}

func TestWrongClientPinFails(t *testing.T) {
	server, _ := testCerts(t)
	port := freePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	other, err := NewSelfSigned("impostor", nil, nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := Listen(addr, ServerConfig{
		ALPN:      "zz-agent/1",
		Cert:      server,
		ClientPin: Fingerprint(other.Certificate[0]), // 只认 other
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	_, client := testCerts(t) // client 不是 other
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// TLS 1.3:客户端在服务端校验客户端证书前就完成握手,错误指纹的
	// 连接(QUIC 或 TCP)可能 Dial 成功,但服务端已在握手中拒绝,
	// 首次使用必然死亡。两种结局都算防护生效。
	// TCP:Dial 失败,或池在首次使用前判死
	tc, err := testDialer(addr, server, client, "tcp").Dial(ctx, addr)
	if err == nil {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := tc.OpenStream(ctx, proto.RoleData); err != nil {
				break // 池已死,通过
			}
			time.Sleep(50 * time.Millisecond)
		}
		if _, err := tc.OpenStream(ctx, proto.RoleData); err == nil {
			t.Fatal("tcp: wrong client pin must kill the pool")
		}
	}

	// QUIC:Dial 失败,或首次使用失败
	qc, err := testDialer(addr, server, client, "quic").Dial(ctx, addr)
	if err != nil {
		return // 握手即失败,通过
	}
	defer qc.Close()
	s, err := qc.OpenStream(ctx, proto.RoleControl)
	if err != nil {
		return // 连接已死,通过
	}
	buf := make([]byte, 64)
	_ = s.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := s.Read(buf); err == nil {
		t.Fatal("quic: wrong client pin must fail at first use")
	}
}

func TestPoolDeathKillsTunnel(t *testing.T) {
	ln, addr, server, client := startListener(t)
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := testDialer(addr, server, client, "tcp").Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	serverConn, err := ln.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tun := serverConn.(*tcpTunnel)
	// 服务端先接受流,确保控制流已到
	if _, err := conn.OpenStream(ctx, proto.RoleControl); err != nil {
		t.Fatal(err)
	}

	// 掐掉服务端侧一条会话 → 拨号侧整池应判死
	tun.mu.Lock()
	if len(tun.sessions) == 0 {
		tun.mu.Unlock()
		t.Fatal("no sessions")
	}
	victim := tun.sessions[0]
	victim.evicted = false
	tun.mu.Unlock()
	victim.raw.Close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := conn.OpenStream(ctx, proto.RoleData); err != nil {
			return // 池已判死,通过
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("pool should die after a session dies")
}

func TestSingleActiveEviction(t *testing.T) {
	ln, addr, server, client := startListener(t)
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 客户端 A:拨号并打开控制流
	connA, err := testDialer(addr, server, client, "tcp").Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer connA.Close()
	csA, err := connA.OpenStream(ctx, proto.RoleControl)
	if err != nil {
		t.Fatal(err)
	}
	_ = csA

	serverConn, err := ln.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tun := serverConn.(*tcpTunnel)
	_ = tun

	// 客户端 B(同证书):整池重建,控制流落在更新会话上
	connB, err := testDialer(addr, server, client, "tcp").Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer connB.Close()
	csB, err := connB.OpenStream(ctx, proto.RoleControl)
	if err != nil {
		t.Fatal(err)
	}
	_ = csB

	// A 的旧会话应被驱逐 → A 池判死
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := connA.OpenStream(ctx, proto.RoleData); err != nil {
			return // A 已死,单活驱逐生效
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("old pool should be evicted after new control arrives")
}

func TestLastGood(t *testing.T) {
	ln, addr, server, client := startListener(t)
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	lgPath := filepath.Join(t.TempDir(), "lastgood.json")
	d := testDialer(addr, server, client, "")
	d.LastGoodPath = lgPath

	// QUIC 成功 → 记 quic
	c, err := d.Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	lg, err := d.readLastGood()
	if err != nil || lg.Transport != "quic" {
		t.Fatalf("last good = %+v, %v", lg, err)
	}

	// 伪造 tcp 新鲜记录 → 直接走 TCP
	writeLG(t, lgPath, "tcp", time.Now())
	c, err = d.Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	if c.Transport() != "tcp" {
		t.Fatalf("expected tcp via last-good, got %s", c.Transport())
	}
	c.Close()

	// 过期记录 → 回到 QUIC 优先
	writeLG(t, lgPath, "tcp", time.Now().Add(-2*time.Hour))
	c, err = d.Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	if c.Transport() != "quic" {
		t.Fatalf("expected quic after stale last-good, got %s", c.Transport())
	}
	c.Close()
}

func writeLG(t *testing.T, path, tr string, at time.Time) {
	t.Helper()
	b, _ := json.Marshal(lastGood{Transport: tr, At: at})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProbeAgainstListener(t *testing.T) {
	ln, addr, server, _ := startListener(t)
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res := Probe(ctx, addr, "zz-agent/1", 3*time.Second)
	want := Fingerprint(server.Certificate[0])
	if !res.UDP.Reachable || res.UDP.RemotePin != want {
		t.Errorf("udp leg: %+v", res.UDP)
	}
	if !res.TCP.Reachable || res.TCP.RemotePin != want {
		t.Errorf("tcp leg: %+v", res.TCP)
	}
	// 丢弃型证书必须被指纹校验拒绝(TLS 1.3 下拒绝只在首次使用时可见)
	if !res.UDP.Rejected {
		t.Errorf("udp leg: 丢弃型证书应被拒(四层防护②)")
	}
	if !res.TCP.Rejected {
		t.Errorf("tcp leg: 丢弃型证书应被拒(四层防护②)")
	}
}

// 无 pin 监听:匿名连接在握手后被正常关闭,探测不能误报「被拒」。
func TestProbeNoPinNotRejected(t *testing.T) {
	server, _ := testCerts(t)
	for i := 0; i < 5; i++ {
		addr := net.JoinHostPort("127.0.0.1", itoa(freePort(t)))
		ln, err := Listen(addr, ServerConfig{ALPN: "zz-agent/1", Cert: server})
		if err != nil {
			continue
		}
		defer ln.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res := Probe(ctx, addr, "zz-agent/1", 3*time.Second)
		want := Fingerprint(server.Certificate[0])
		for name, leg := range map[string]LegResult{"udp": res.UDP, "tcp": res.TCP} {
			if !leg.Reachable || leg.RemotePin != want {
				t.Errorf("%s leg: %+v", name, leg)
			}
			if leg.Rejected {
				t.Errorf("%s leg: 匿名连接不应误报被拒", name)
			}
		}
		return
	}
	t.Fatal("cannot bind ephemeral port")
}
