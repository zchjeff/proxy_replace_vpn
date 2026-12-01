//go:build !client

// Package integration 做三合一回环测试:进程内启动真 agent + mini-ZZ
// (直接用 transport.Dialer 扮演 ZZ)+ 本地回声后端,覆盖
// {quic, tcp} × {tcp 通道, udp 通道} × {正常, 自举拒绝, 配置拒绝,
// 热加载断流, 重连} 矩阵。
package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"zz/internal/agent"
	"zz/internal/config"
	"zz/internal/proto"
	"zz/internal/transport"
)

// ---- 测试基础设施 ----

func freePort(t *testing.T) int {
	t.Helper()
	// agent 会在同一端口同时监听 TCP 与 UDP,只验证 TCP 空闲不够:
	// 端口可能已被别的 UDP socket 占用(CI 上曾出现 listen udp: bind: address already in use)。
	// 这里循环挑选一个 TCP 与 UDP 都空闲的端口。
	for i := 0; i < 30; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			continue
		}
		port := l.Addr().(*net.TCPAddr).Port
		pc, err := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			_ = pc.Close()
			_ = l.Close()
			return port
		}
		_ = l.Close()
	}
	t.Fatal("freePort: 找不到同时空闲的 TCP/UDP 端口")
	return 0
}

func startTCPEcho(t *testing.T) (string, func()) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return l.Addr().String(), func() { l.Close(); <-done }
}

func startUDPEcho(t *testing.T) (string, func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 65535)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if _, err := pc.WriteTo(buf[:n], addr); err != nil {
				return
			}
		}
	}()
	return pc.LocalAddr().String(), func() { pc.Close(); <-done }
}

func writeCertPair(t *testing.T, dir, name string, cert tls.Certificate) (string, string) {
	t.Helper()
	crtPath := filepath.Join(dir, name+".crt")
	keyPath := filepath.Join(dir, name+".key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(crtPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return crtPath, keyPath
}

// miniZZ 扮演 ZZ 服务端的隧道侧:一条隧道 + 控制流 + 配置签发。
type miniZZ struct {
	t        *testing.T
	conn     transport.Conn
	ctrl     transport.Stream
	addr     string
	signPriv ed25519.PrivateKey
	agentPin transport.Pin
	zzCert   tls.Certificate
	force    string
}

func (z *miniZZ) push(pkg *config.Package, mutate func([]byte) []byte) proto.ConfigAck {
	z.t.Helper()
	blob := config.Encode(pkg)
	if mutate != nil {
		blob = mutate(blob)
	}
	sig := config.Sign(z.signPriv, blob)
	return z.pushRaw(pkg.Version, blob, sig)
}

// pushRaw 发送原始 blob+sig(供「签好再篡改」等场景)。
func (z *miniZZ) pushRaw(version uint64, blob, sig []byte) proto.ConfigAck {
	z.t.Helper()
	if err := proto.WriteControlFrame(z.ctrl, proto.NewEnvelope(proto.TypeConfigPush, proto.ConfigPush{
		Version: version, Blob: blob, Sig: sig,
	})); err != nil {
		z.t.Fatal(err)
	}
	env, err := proto.ReadControlFrame(z.ctrl)
	if err != nil {
		z.t.Fatal(err)
	}
	// 告警是旁路通知,可能插在应答之前;丢弃后继续等 ack
	for env.Type == proto.TypeAlarm {
		env, err = proto.ReadControlFrame(z.ctrl)
		if err != nil {
			z.t.Fatal(err)
		}
	}
	if env.Type != proto.TypeConfigAck {
		z.t.Fatalf("want config_ack, got %s", env.Type)
	}
	var ack proto.ConfigAck
	if err := env.Decode(&ack); err != nil {
		z.t.Fatal(err)
	}
	return ack
}

// openData 打开数据流并读应答。res != nil 表示 agent 拒绝(E 码)。
func (z *miniZZ) openData(cid string) (transport.Stream, error) {
	z.t.Helper()
	s, err := z.conn.OpenStream(context.Background(), proto.RoleData)
	if err != nil {
		z.t.Fatal(err)
	}
	if err := proto.WriteDataOpen(s, cid); err != nil {
		z.t.Fatal(err)
	}
	return s, proto.ReadDataResult(s)
}

func (z *miniZZ) udpOpen(cid string, sid uint32) error {
	z.t.Helper()
	if err := proto.WriteControlFrame(z.ctrl, proto.NewEnvelope(proto.TypeUDPOpen, proto.UDPOpen{
		SID: sid, ChannelID: cid,
	})); err != nil {
		z.t.Fatal(err)
	}
	env, err := proto.ReadControlFrame(z.ctrl)
	if err != nil {
		z.t.Fatal(err)
	}
	if env.Type != proto.TypeUDPOpenResp {
		z.t.Fatalf("want udp_open_resp, got %s", env.Type)
	}
	var resp proto.UDPOpenResp
	if err := env.Decode(&resp); err != nil {
		z.t.Fatal(err)
	}
	if !resp.OK {
		return &proto.Error{Code: resp.Code, Msg: resp.Msg}
	}
	return nil
}

// udpEcho 发一个数据报并等回声。
func (z *miniZZ) udpEcho(sid uint32, payload []byte) []byte {
	z.t.Helper()
	frame := proto.EncodeDatagram(nil, sid, payload)
	if frame == nil {
		z.t.Fatal("datagram too large")
	}
	if err := z.conn.SendDatagram(frame); err != nil {
		z.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, err := z.conn.ReceiveDatagram(ctx)
	if err != nil {
		z.t.Fatalf("udp echo: %v", err)
	}
	gotSid, got, err := proto.DecodeDatagram(b)
	if err != nil {
		z.t.Fatal(err)
	}
	if gotSid != sid {
		z.t.Fatalf("sid mismatch: got %d want %d", gotSid, sid)
	}
	return got
}

// dataEcho 在数据流上做一次回声校验。
func dataEcho(t *testing.T, s transport.Stream, msg string) {
	t.Helper()
	_ = s.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := s.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	_ = s.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(s, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != msg {
		t.Fatalf("echo mismatch: got %q want %q", buf, msg)
	}
}

// harness 装配一切。
type harness struct {
	t         *testing.T
	force     string
	addr      string
	signPriv  ed25519.PrivateKey
	zzCert    tls.Certificate
	agentCert tls.Certificate
	cancel    context.CancelFunc
	stopEcho  func()
}

func newHarness(t *testing.T, force string) *harness {
	t.Helper()
	tmp := t.TempDir()

	signPub, signPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	zzCert, err := transport.NewSelfSigned("zz-test", []net.IP{net.ParseIP("127.0.0.1")}, nil, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	agentCert, err := transport.NewSelfSigned("agent-a", []net.IP{net.ParseIP("127.0.0.1")}, nil, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	crt, key := writeCertPair(t, tmp, "agent", agentCert)

	capPath := filepath.Join(tmp, "cap.yaml")
	if err := os.WriteFile(capPath, []byte("cap_cidrs:\n  - 127.0.0.0/8\n  - ::1/128\n  - 10.0.0.0/8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(tmp, "policy.yaml")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// agent 启动时会在同一端口同时监听 TCP/UDP;而 `go test ./...` 各包是并行进程,
	// 选的端口可能在启动瞬间被别的进程占到,导致 "listen udp: bind: address already in use"。
	// 这里在启动时探测:若很快返回该错误就换端口重试,避免竞态导致的偶发失败。
	var (
		addr   string
		cancel context.CancelFunc
		errCh  chan error
	)
	for attempt := 0; ; attempt++ {
		port := freePort(t)
		addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		policyYAML := fmt.Sprintf(`zz:
  sha256: "%s"
  sign_pubkey: "%x"
tunnel:
  listen: "%s"
  cert: %s
  key: %s
state:
  dir: %s
  on_start_without_config: refuse
log:
  level: info
cap: %s
`, transport.Fingerprint(zzCert.Certificate[0]), signPub, addr, crt, key,
			filepath.Join(tmp, "state"), capPath)
		if err := os.WriteFile(policyPath, []byte(policyYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := agent.LoadPolicy(policyPath)
		if err != nil {
			t.Fatal(err)
		}
		a, err := agent.New(cfg, logger)
		if err != nil {
			t.Fatal(err)
		}
		runCtx, runCancel := context.WithCancel(context.Background())
		runErr := make(chan error, 1)
		go func() { runErr <- a.Run(runCtx) }()
		select {
		case err := <-runErr:
			runCancel()
			if attempt < 8 && strings.Contains(err.Error(), "address already in use") {
				continue
			}
			t.Fatalf("agent start: %v", err)
		case <-time.After(300 * time.Millisecond):
			// 300ms 内没有返回错误,视为已成功监听。
		}
		cancel, errCh = runCancel, runErr
		break
	}

	h := &harness{
		t: t, force: force, addr: addr,
		signPriv: signPriv, zzCert: zzCert, agentCert: agentCert,
		cancel: cancel,
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Logf("agent run: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("agent did not stop in 2s")
		}
	})
	return h
}

// connect 拨号并开控制流(带启动重试)。
func (h *harness) connect() *miniZZ {
	h.t.Helper()
	var conn transport.Conn
	deadline := time.Now().Add(12 * time.Second)
	for {
		d := &transport.Dialer{
			ALPN:        agent.ALPN,
			ServerPin:   transport.Fingerprint(h.agentCert.Certificate[0]),
			Cert:        &h.zzCert,
			ForceQUIC:   h.force == "quic",
			ForceTCP:    h.force == "tcp",
			QUICTimeout: 2 * time.Second,
			TCPConns:    2,
		}
		c, err := d.Dial(context.Background(), h.addr)
		if err == nil {
			conn = c
			break
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("dial agent: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	ctrl, err := conn.OpenStream(context.Background(), proto.RoleControl)
	if err != nil {
		h.t.Fatal(err)
	}
	return &miniZZ{
		t: h.t, conn: conn, ctrl: ctrl, addr: h.addr,
		signPriv: h.signPriv,
		agentPin: transport.Fingerprint(h.agentCert.Certificate[0]),
		zzCert:   h.zzCert,
		force:    h.force,
	}
}

// v1Config 构造基础配置包(ch-a-tcp/ch-a-udp/ch-max + 可选附加通道)。
func v1Config(version uint64, tcpAddr, udpAddr string, extra ...config.Channel) *config.Package {
	return &config.Package{
		Cloud:    "a",
		Version:  version,
		IssuedAt: time.Now(),
		Channels: append([]config.Channel{
			{ChannelID: "ch-a-tcp", Proto: "tcp", Target: tcpAddr, MaxSessions: 4, IdleTimeoutS: 300},
			{ChannelID: "ch-a-udp", Proto: "udp", Target: udpAddr, MaxSessions: 4, IdleTimeoutS: 300},
			{ChannelID: "ch-max", Proto: "tcp", Target: tcpAddr, MaxSessions: 1, IdleTimeoutS: 300},
		}, extra...),
		AllowedCIDRs: []string{"127.0.0.0/8", "::1/128"},
		AllowedPorts: nil, // 由 harness 填
	}
}

func portsOf(addrs ...string) []uint16 {
	var ports []uint16
	for _, a := range addrs {
		_, p, _ := net.SplitHostPort(a)
		n, _ := strconv.ParseUint(p, 10, 16)
		ports = append(ports, uint16(n))
	}
	return ports
}

// ---- 矩阵主测试:两种载体 × 正常/自举/拒绝/重连 ----

func TestAgentMatrix(t *testing.T) {
	for _, tc := range []struct{ name, force string }{
		{"quic", "quic"}, {"tcp", "tcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tcpEcho, stopTCP := startTCPEcho(t)
			udpEcho, stopUDP := startUDPEcho(t)
			defer stopTCP()
			defer stopUDP()

			h := newHarness(t, tc.force)
			z := h.connect()

			// 自举期:无配置 → E2010(业务拒,控制面通)
			s, res := z.openData("ch-a-tcp")
			if res == nil || res.(*proto.Error).Code != proto.E2010 {
				t.Fatalf("want E2010 in bootstrap, got %v", res)
			}
			s.Close()

			// 下发 v1
			pkg := v1Config(1, tcpEcho, udpEcho)
			pkg.AllowedPorts = portsOf(tcpEcho, udpEcho)
			ack := z.push(pkg, nil)
			if !ack.OK {
				t.Fatalf("config push v1 rejected: %+v", ack)
			}
			if ack.ConfigSha256 == "" {
				t.Fatal("ack missing config_sha256")
			}

			// TCP 通道回声
			ds, res := z.openData("ch-a-tcp")
			if res != nil {
				t.Fatalf("open ch-a-tcp: %v", res)
			}
			dataEcho(t, ds, "hello over "+tc.name)
			ds.Close()

			// UDP 通道回声
			if err := z.udpOpen("ch-a-udp", 1); err != nil {
				t.Fatalf("udp open: %v", err)
			}
			got := z.udpEcho(1, []byte("udp hello"))
			if !bytes.Equal(got, []byte("udp hello")) {
				t.Fatalf("udp echo mismatch: %q", got)
			}

			// E2002:未知通道
			s, res = z.openData("ch-nope")
			if res == nil || res.(*proto.Error).Code != proto.E2002 {
				t.Fatalf("want E2002, got %v", res)
			}
			s.Close()

			// E2003:并发上限(ch-max max_sessions=1)
			hold, res := z.openData("ch-max")
			if res != nil {
				t.Fatalf("open ch-max: %v", res)
			}
			defer hold.Close()
			s2, res := z.openData("ch-max")
			if res == nil || res.(*proto.Error).Code != proto.E2003 {
				t.Fatalf("want E2003, got %v", res)
			}
			s2.Close()

			// 断链重连:旧连接关闭 → 新连接 → 版本推进下发 → 通道照常
			z.conn.Close()
			time.Sleep(100 * time.Millisecond)
			z2 := h.connect()
			pkg2 := v1Config(2, tcpEcho, udpEcho)
			pkg2.AllowedPorts = portsOf(tcpEcho, udpEcho)
			ack2 := z2.push(pkg2, nil)
			if !ack2.OK {
				t.Fatalf("config push v2 rejected: %+v", ack2)
			}
			ds2, res := z2.openData("ch-a-tcp")
			if res != nil {
				t.Fatalf("open after reconnect: %v", res)
			}
			dataEcho(t, ds2, "hello again")
			ds2.Close()
		})
	}
}

// ---- 配置验签链的拒绝矩阵(单载体即可,链路无关) ----

func TestConfigRejects(t *testing.T) {
	tcpEcho, stopTCP := startTCPEcho(t)
	udpEcho, stopUDP := startUDPEcho(t)
	defer stopTCP()
	defer stopUDP()

	h := newHarness(t, "quic")
	z := h.connect()

	pkg := v1Config(1, tcpEcho, udpEcho)
	pkg.AllowedPorts = portsOf(tcpEcho, udpEcho)
	if ack := z.push(pkg, nil); !ack.OK {
		t.Fatalf("v1 push rejected: %+v", ack)
	}

	// 篡改签名后的字节:验签必失败(签名对精确字节,一字不改才有效)
	p2 := mustBump(pkg, 2)
	blob := config.Encode(p2)
	sig := config.Sign(z.signPriv, blob)
	blob[10] ^= 0x01
	if ack := z.pushRaw(2, blob, sig); ack.OK {
		t.Fatal("tampered blob must be rejected")
	}

	// 同版本同内容重推是幂等的:agent 重启/服务端重连必须 ACK 而不是报回滚
	if ack := z.push(p2, nil); !ack.OK {
		t.Fatalf("same-version replay should ACK: %+v", ack)
	}

	// 版本回滚(v2 之后重放 v1)
	if ack := z.push(pkg, nil); ack.OK {
		t.Fatal("version rollback must be rejected")
	}

	// 未知字段注入(cap_cidrs —— 攻击者试图本地提权)
	if ack := z.push(mustBump(pkg, 2), func(b []byte) []byte {
		return []byte(`{"cap_cidrs":["0.0.0.0/0"],` + string(b[1:]))
	}); ack.OK {
		t.Fatal("cap_cidrs injection must be rejected")
	}

	// allowed 越出 cap
	p3 := mustBump(pkg, 2)
	p3.AllowedCIDRs = []string{"0.0.0.0/0"}
	if ack := z.push(p3, nil); ack.OK {
		t.Fatal("allowed beyond cap must be rejected")
	}

	// 通道 target 越出 allowed
	p4 := mustBump(pkg, 2)
	p4.Channels = append(p4.Channels, config.Channel{ChannelID: "ch-evil", Proto: "tcp", Target: "192.168.1.1:3306"})
	if ack := z.push(p4, nil); ack.OK {
		t.Fatal("target out of allowed must be rejected")
	}

	// 端口未在 allowed_ports
	p5 := mustBump(pkg, 2)
	p5.Channels = append(p5.Channels, config.Channel{ChannelID: "ch-port", Proto: "tcp", Target: "127.0.0.1:65533"})
	if ack := z.push(p5, nil); ack.OK {
		t.Fatal("port not allowed must be rejected")
	}

	// 拒绝之后现状不动:v1 通道照常
	ds, res := z.openData("ch-a-tcp")
	if res != nil {
		t.Fatalf("v1 channel broken after rejects: %v", res)
	}
	dataEcho(t, ds, "still alive")
	ds.Close()
}

func mustBump(p *config.Package, v uint64) *config.Package {
	c := *p
	c.Version = v
	c.IssuedAt = time.Now()
	return &c
}

// ---- 热加载:通道移除断存量 ----

func TestHotReloadRemovesChannel(t *testing.T) {
	tcpEcho, stopTCP := startTCPEcho(t)
	udpEcho, stopUDP := startUDPEcho(t)
	defer stopTCP()
	defer stopUDP()

	h := newHarness(t, "quic")
	z := h.connect()

	v1 := v1Config(1, tcpEcho, udpEcho, config.Channel{ChannelID: "ch-b-tcp", Proto: "tcp", Target: tcpEcho, MaxSessions: 4, IdleTimeoutS: 300})
	v1.AllowedPorts = portsOf(tcpEcho, udpEcho)
	if ack := z.push(v1, nil); !ack.OK {
		t.Fatalf("v1 rejected: %+v", ack)
	}

	// 打开 ch-b-tcp 并保持
	ds, res := z.openData("ch-b-tcp")
	if res != nil {
		t.Fatalf("open ch-b-tcp: %v", res)
	}
	dataEcho(t, ds, "before reload")

	// v2 移除 ch-b-tcp
	v2 := v1Config(2, tcpEcho, udpEcho)
	v2.AllowedPorts = portsOf(tcpEcho, udpEcho)
	if ack := z.push(v2, nil); !ack.OK {
		t.Fatalf("v2 rejected: %+v", ack)
	}

	// 存量被断:读到 EOF/关闭
	_ = ds.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 16)
	if _, err := ds.Read(buf); err == nil {
		t.Fatal("existing stream of removed channel must be closed")
	}

	// 新开 → E2002;其余通道照常
	s2, res2 := z.openData("ch-b-tcp")
	if res2 == nil || res2.(*proto.Error).Code != proto.E2002 {
		t.Fatalf("want E2002 after removal, got %v", res2)
	}
	s2.Close()
	ds3, res3 := z.openData("ch-a-tcp")
	if res3 != nil {
		t.Fatalf("ch-a-tcp broken after reload: %v", res3)
	}
	dataEcho(t, ds3, "after reload")
	ds3.Close()
}

// ---- 错指纹:ZZ 证书不对,agent 握手即拒 ----

func TestWrongZZCertRejected(t *testing.T) {
	h := newHarness(t, "quic")
	impostor, err := transport.NewSelfSigned("fake-zz", []net.IP{net.ParseIP("127.0.0.1")}, nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	d := &transport.Dialer{
		ALPN:        agent.ALPN,
		ServerPin:   transport.Fingerprint(h.agentCert.Certificate[0]),
		Cert:        &impostor,
		ForceQUIC:   true,
		QUICTimeout: 2 * time.Second,
		TCPConns:    2,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	conn, err := d.Dial(ctx, h.addr)
	if err != nil {
		return // 握手即失败,通过
	}
	defer conn.Close()
	s, err := conn.OpenStream(ctx, proto.RoleControl)
	if err != nil {
		return // 连接已死,通过
	}
	_ = s.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := s.Read(make([]byte, 16)); err == nil {
		t.Fatal("wrong ZZ cert must be rejected at first use")
	}
}
