//go:build !agent && !client

// server_test.go:三合一全链路 —— 真客户端(transport.Dialer 扮演)
// → 真 ZZ 服务端(网关+隧道管理器+中继) → 真 agent → 回声后端。
// 覆盖:登录、通道授权(E2001)、TCP/UDP 中继、错密码(E1001)、
// 未登录业务流(E1003)、配置热加载(E2002)。
package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"zz/internal/agent"
	"zz/internal/authn"
	"zz/internal/proto"
	"zz/internal/server"
	"zz/internal/signer"
	"zz/internal/store"
	"zz/internal/transport"
)

type serverHarness struct {
	t           *testing.T
	st          *store.Store
	sg          *signer.Signer
	srv         *server.Server
	gwAddr      string
	agentCancel context.CancelFunc
	agentErrCh  chan error
	stopEcho    func()
	echoAddr    string
	udpEchoAddr string
	userPW      string
}

func newServerHarness(t *testing.T) *serverHarness {
	t.Helper()
	tmp := t.TempDir()

	st, err := store.Open(filepath.Join(tmp, "db"))
	if err != nil {
		t.Fatal(err)
	}
	sg, err := signer.Init(filepath.Join(tmp, "keys"))
	if err != nil {
		t.Fatal(err)
	}

	echoAddr, stopEcho1 := startTCPEcho(t)
	udpEchoAddr, stopEcho2 := startUDPEcho(t)
	stopBoth := func() { stopEcho1(); stopEcho2() }

	ctx, cancel := context.WithCancel(context.Background())

	// 真 agent:监听 ephemeral 端口,policy 指向本 ZZ
	agentCert, err := transport.NewSelfSigned("agent-a", []net.IP{net.ParseIP("127.0.0.1")}, nil, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(tmp, "agent")
	os.MkdirAll(agentDir, 0o700)
	crt, key := writeCertPair(t, agentDir, "agent", agentCert)
	agentPort := freePort(t)
	agentAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(agentPort))
	capPath := filepath.Join(agentDir, "cap.yaml")
	policyYAML := fmt.Sprintf(`zz:
  sha256: "%s"
  sign_pubkey: "%s"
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
`, sg.TunnelPin(), sg.ConfigPubHex(), agentAddr, crt, key,
		filepath.Join(agentDir, "state"), capPath)
	if err := os.WriteFile(filepath.Join(agentDir, "policy.yaml"), []byte(policyYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(capPath, []byte("cap_cidrs:\n  - 127.0.0.0/8\n  - ::1/128\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agCfg, err := agent.LoadPolicy(filepath.Join(agentDir, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(agCfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	agentErrCh := make(chan error, 1)
	go func() { agentErrCh <- ag.Run(ctx) }()

	// 种子数据:云 / agent / 通道 / 白名单 / 用户 / 组 / 授权
	sctx := context.Background()
	if err := st.UpsertCloud(sctx, "a", "A 云"); err != nil {
		t.Fatal(err)
	}
	agentFP := string(transport.Fingerprint(agentCert.Certificate[0]))
	if _, err := st.UpsertAgent(sctx, "a", "agent-a", agentAddr, agentFP); err != nil {
		t.Fatal(err)
	}
	upsertCh := func(cid, name, proto, target string, enabled bool) {
		ch := &store.Channel{ChannelID: cid, CloudID: "a", Name: name, Proto: proto,
			Target: target, MaxSessions: 4, IdleTimeoutS: 300, Enabled: enabled}
		if err := st.UpsertChannel(sctx, ch); err != nil {
			t.Fatal(err)
		}
	}
	upsertCh("ch-a-tcp", "A 云 MySQL", "tcp", echoAddr, true)
	upsertCh("ch-a-udp", "A 云 DNS", "udp", udpEchoAddr, true)
	upsertCh("ch-b-tcp", "未授权通道", "tcp", echoAddr, true) // 存在但没人有授权
	var echoPort, udpPort uint16
	_, p, _ := net.SplitHostPort(echoAddr)
	n, _ := strconv.ParseUint(p, 10, 16)
	echoPort = uint16(n)
	_, p, _ = net.SplitHostPort(udpEchoAddr)
	n, _ = strconv.ParseUint(p, 10, 16)
	udpPort = uint16(n)
	if err := st.SetCloudPolicy(sctx, "a", store.CloudPolicy{
		AllowedCIDRs: []string{"127.0.0.0/8", "::1/128"},
		AllowedPorts: []uint16{echoPort, udpPort},
	}); err != nil {
		t.Fatal(err)
	}
	userPW := "correct-horse"
	hash, err := authn.HashPassword(userPW)
	if err != nil {
		t.Fatal(err)
	}
	uid, err := st.UpsertUser(sctx, "u1", hash)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := st.UpsertGroup(sctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddUserToGroup(sctx, uid, gid); err != nil {
		t.Fatal(err)
	}
	for _, cid := range []string{"ch-a-tcp", "ch-a-udp"} {
		ch, err := st.GetChannel(sctx, cid)
		if err != nil || ch == nil {
			t.Fatalf("channel %s: %v %v", cid, ch, err)
		}
		if err := st.Grant(sctx, gid, ch.ID); err != nil {
			t.Fatal(err)
		}
	}
	// 先构建 v1 配置(running server 连上 agent 即推)
	if _, err := server.BuildConfig(sctx, st, sg, "a"); err != nil {
		t.Fatal(err)
	}

	// 真 ZZ 服务端
	gwPort := freePort(t)
	gwAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(gwPort))
	srv, err := server.New(server.Config{
		Listen:     gwAddr,
		TunnelCert: sg.TunnelCert,
		DeviceCA:   sg.CACert,
		Store:      st,
		Signer:     sg,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		StateDir:   filepath.Join(tmp, "state"),
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Run(ctx) }()

	h := &serverHarness{
		t: t, st: st, sg: sg, srv: srv, gwAddr: gwAddr,
		agentCancel: cancel, agentErrCh: agentErrCh,
		stopEcho: stopBoth, echoAddr: echoAddr, udpEchoAddr: udpEchoAddr,
		userPW: userPW,
	}
	t.Cleanup(func() {
		cancel()
		stopBoth()
		select {
		case err := <-agentErrCh:
			if err != nil {
				t.Logf("agent run: %v", err)
			}
		case <-time.After(2 * time.Second):
		}
		st.Close()
	})

	// 等隧道建立
	deadline := time.Now().Add(8 * time.Second)
	for {
		if h.srv.Tunnels().Get("a") != nil {
			break
		}
		select {
		case err := <-agentErrCh:
			t.Fatalf("agent exited: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("tunnel to agent did not come up in 8s")
		}
		time.Sleep(50 * time.Millisecond)
	}
	return h
}

// client 连上网关并完成登录。
type testClient struct {
	t    *testing.T
	conn transport.Conn
	ctrl transport.Stream
}

func (h *serverHarness) dialClient(force string) *testClient {
	h.t.Helper()
	var conn transport.Conn
	deadline := time.Now().Add(5 * time.Second)
	for {
		d := &transport.Dialer{
			ALPN:        server.GatewayALPN,
			ServerPin:   transport.Fingerprint(h.sg.TunnelCert.Certificate[0]),
			ForceQUIC:   force == "quic",
			ForceTCP:    force == "tcp",
			QUICTimeout: 2 * time.Second,
			TCPConns:    1, // 客户端腿:单会话 yamux(匿名不聚合)
		}
		c, err := d.Dial(context.Background(), h.gwAddr)
		if err == nil {
			conn = c
			break
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("dial gateway: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	ctrl, err := conn.OpenStream(context.Background(), proto.RoleControl)
	if err != nil {
		h.t.Fatal(err)
	}
	return &testClient{t: h.t, conn: conn, ctrl: ctrl}
}

// login 密码登录,返回 AuthResp。
func (c *testClient) login(user, password string) proto.AuthResp {
	c.t.Helper()
	if err := proto.WriteControlFrame(c.ctrl, proto.NewEnvelope(proto.TypeAuthPassword,
		proto.AuthPasswordReq{User: user, Password: password})); err != nil {
		c.t.Fatal(err)
	}
	env, err := proto.ReadControlFrame(c.ctrl)
	if err != nil {
		c.t.Fatal(err)
	}
	if env.Type != proto.TypeAuthResp {
		c.t.Fatalf("want auth_resp, got %s", env.Type)
	}
	var resp proto.AuthResp
	if err := env.Decode(&resp); err != nil {
		c.t.Fatal(err)
	}
	return resp
}

func (c *testClient) udpOpen(cid string, sid uint32) error {
	c.t.Helper()
	if err := proto.WriteControlFrame(c.ctrl, proto.NewEnvelope(proto.TypeUDPOpen,
		proto.UDPOpen{SID: sid, ChannelID: cid})); err != nil {
		c.t.Fatal(err)
	}
	env, err := proto.ReadControlFrame(c.ctrl)
	if err != nil {
		c.t.Fatal(err)
	}
	if env.Type != proto.TypeUDPOpenResp {
		c.t.Fatalf("want udp_open_resp, got %s", env.Type)
	}
	var resp proto.UDPOpenResp
	if err := env.Decode(&resp); err != nil {
		c.t.Fatal(err)
	}
	if !resp.OK {
		return &proto.Error{Code: resp.Code, Msg: resp.Msg}
	}
	return nil
}

func (c *testClient) openData(cid string) error {
	c.t.Helper()
	s, err := c.conn.OpenStream(context.Background(), proto.RoleData)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := proto.WriteDataOpen(s, cid); err != nil {
		c.t.Fatal(err)
	}
	return proto.ReadDataResult(s)
}

// openDataLive 返回保持打开的数据流(成功时)。
func (c *testClient) openDataLive(cid string) transport.Stream {
	c.t.Helper()
	s, err := c.conn.OpenStream(context.Background(), proto.RoleData)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := proto.WriteDataOpen(s, cid); err != nil {
		c.t.Fatal(err)
	}
	if res := proto.ReadDataResult(s); res != nil {
		c.t.Fatalf("open %s: %v", cid, res)
	}
	return s
}

func TestServerEndToEnd(t *testing.T) {
	for _, tc := range []struct{ name, force string }{
		{"quic", "quic"}, {"tcp", "tcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newServerHarness(t)
			c := h.dialClient(tc.force)

			// 错密码 → E1001
			if resp := c.login("u1", "wrong"); resp.OK || resp.Code != proto.E1001 {
				t.Fatalf("want E1001, got %+v", resp)
			}

			// 未登录业务流 → E1003
			if err := c.openData("ch-a-tcp"); err == nil {
				t.Fatal("unauthenticated data stream must be rejected")
			} else if pe, ok := err.(*proto.Error); !ok || pe.Code != proto.E1003 {
				t.Fatalf("want E1003, got %v", err)
			}

			// 登录成功,带通道视图
			resp := c.login("u1", h.userPW)
			if !resp.OK || resp.AccessToken == "" {
				t.Fatalf("login failed: %+v", resp)
			}
			var sawTCP, sawUDP bool
			for _, ch := range resp.Channels {
				switch ch.ChannelID {
				case "ch-a-tcp":
					sawTCP = true
				case "ch-a-udp":
					sawUDP = true
				case "ch-b-tcp":
					t.Fatal("未授权通道出现在视图里")
				}
			}
			if !sawTCP || !sawUDP {
				t.Fatalf("channels view incomplete: %+v", resp.Channels)
			}

			// 未授权通道 → E2001
			if err := c.openData("ch-b-tcp"); err == nil {
				t.Fatal("ungranted channel must be rejected")
			} else if pe, ok := err.(*proto.Error); !ok || pe.Code != proto.E2001 {
				t.Fatalf("want E2001, got %v", err)
			}

			// TCP 中继:客户端 → ZZ → agent → echo 后端
			ds := c.openDataLive("ch-a-tcp")
			dataEcho(t, ds, "through two tunnels")
			ds.Close()

			// UDP 中继:数据报经两腿到 agent 再回来
			if err := c.udpOpen("ch-a-udp", 7); err != nil {
				t.Fatalf("udp open: %v", err)
			}
			frame := proto.EncodeDatagram(nil, 7, []byte("dns query"))
			if err := c.conn.SendDatagram(frame); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			b, err := c.conn.ReceiveDatagram(ctx)
			if err != nil {
				t.Fatalf("udp relay reply: %v", err)
			}
			sid, payload, err := proto.DecodeDatagram(b)
			if err != nil || sid != 7 || string(payload) != "dns query" {
				t.Fatalf("udp relay mismatch: sid=%d payload=%q err=%v", sid, payload, err)
			}

			// 留痕:conn_logs 有记录
			n, err := h.st.CountConnLogs(context.Background(), "ch-a-tcp")
			if err != nil {
				t.Fatalf("conn_logs: %v", err)
			}
			if n < 1 {
				t.Fatal("conn_logs 没有记录")
			}
		})
	}
}

// TestServerHotReload:停用通道 → rebuild → agent 热加载 → E2002。
func TestServerHotReload(t *testing.T) {
	h := newServerHarness(t)
	c := h.dialClient("quic")
	if resp := c.login("u1", h.userPW); !resp.OK {
		t.Fatalf("login failed: %+v", resp)
	}
	ds := c.openDataLive("ch-a-tcp")
	dataEcho(t, ds, "before disable")

	// 停用并重建推送
	ctx := context.Background()
	ch, err := h.st.GetChannel(ctx, "ch-a-tcp")
	if err != nil || ch == nil {
		t.Fatal(err)
	}
	ch.Enabled = false
	if err := h.st.UpsertChannel(ctx, ch); err != nil {
		t.Fatal(err)
	}
	if _, err := h.srv.RebuildConfig(ctx, "a", "test"); err != nil {
		t.Fatal(err)
	}

	// 存量被 agent 断
	_ = ds.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := ds.Read(make([]byte, 16)); err == nil {
		t.Fatal("existing session must be cut after channel disabled")
	}

	// 新开 → E2002(通道不在配置包里)
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := c.openData("ch-a-tcp")
		if pe, ok := err.(*proto.Error); ok && pe.Code == proto.E2002 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("want E2002 after hot reload, got %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
