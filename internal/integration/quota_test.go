//go:build !agent && !client

// quota_test.go:设备证书配额可配性 —— server.Config.ClientCertQuota
// (server.yaml client_cert_quota)在 server.New 归一(≤0 → 默认 3),
// enforce 在 handleCertEnroll;E1004 文案带实际上限;AuthResp / CertResp
// 如实下发配额。
package integration

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"zz/internal/authn"
	"zz/internal/proto"
	"zz/internal/server"
	"zz/internal/signer"
	"zz/internal/store"
	"zz/internal/transport"
)

// startQuotaServer 起一个只关心认证/证书登记的最小服务端(无 agent、无
// 通道);quota 传 0 验证默认归一为 3。返回网关地址、隧道指纹与测试密码。
func startQuotaServer(t *testing.T, quota int) (gwAddr string, pin transport.Pin, pw string) {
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
	pw = "correct-horse"
	hash, err := authn.HashPassword(pw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertUser(context.Background(), "u1", hash); err != nil {
		t.Fatal(err)
	}
	gwAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
	srv, err := server.New(server.Config{
		Listen:          gwAddr,
		TunnelCert:      sg.TunnelCert,
		DeviceCA:        sg.CACert,
		Store:           st,
		Signer:          sg,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		StateDir:        filepath.Join(tmp, "state"),
		ClientCertQuota: quota,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		st.Close()
	})
	return gwAddr, transport.Fingerprint(sg.TunnelCert.Certificate[0]), pw
}

// quotaDial 连网关并完成密码登录,返回控制流客户端与 AuthResp。
func quotaDial(t *testing.T, gwAddr string, pin transport.Pin, user, pw string) (*testClient, proto.AuthResp) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var conn transport.Conn
	for {
		d := &transport.Dialer{
			ALPN:        server.GatewayALPN,
			ServerPin:   pin,
			QUICTimeout: 2 * time.Second,
			TCPConns:    1, // 客户端腿:单会话 yamux(匿名不聚合)
		}
		c, err := d.Dial(context.Background(), gwAddr)
		if err == nil {
			conn = c
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial gateway: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	ctrl, err := conn.OpenStream(context.Background(), proto.RoleControl)
	if err != nil {
		t.Fatal(err)
	}
	tc := &testClient{t: t, conn: conn, ctrl: ctrl}
	return tc, tc.login(user, pw)
}

// genDevicePubPEM 生成一把新的设备公钥(PEM),模拟另一台设备登记。
func genDevicePubPEM(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// enroll 发设备证书登记请求(不带密码,非重签),返回 CertResp。
func (c *testClient) enroll(pubPEM string) proto.CertResp {
	c.t.Helper()
	if err := proto.WriteControlFrame(c.ctrl, proto.NewEnvelope(proto.TypeCertEnroll,
		proto.CertEnrollReq{PublicKeyPEM: pubPEM})); err != nil {
		c.t.Fatal(err)
	}
	env, err := proto.ReadControlFrame(c.ctrl)
	if err != nil {
		c.t.Fatal(err)
	}
	if env.Type != proto.TypeCertResp {
		c.t.Fatalf("want %s, got %s", proto.TypeCertResp, env.Type)
	}
	var resp proto.CertResp
	if err := env.Decode(&resp); err != nil {
		c.t.Fatal(err)
	}
	return resp
}

// TestCertQuotaConfigurable quota=1 时:第一台设备登记成功且 Count/Quota
// 如实下发;第二台设备撞配额,E1004 文案带实际配置值。
func TestCertQuotaConfigurable(t *testing.T) {
	gwAddr, pin, pw := startQuotaServer(t, 1)
	tc, auth := quotaDial(t, gwAddr, pin, "u1", pw)
	defer tc.conn.Close()
	if !auth.OK {
		t.Fatalf("login failed: %+v", auth)
	}
	if auth.CertQuota != 1 {
		t.Fatalf("AuthResp.CertQuota = %d, want 1", auth.CertQuota)
	}
	r1 := tc.enroll(genDevicePubPEM(t))
	if !r1.OK {
		t.Fatalf("first enroll: %+v", r1)
	}
	if r1.Count != 1 || r1.Quota != 1 {
		t.Fatalf("first enroll count/quota = %d/%d, want 1/1", r1.Count, r1.Quota)
	}
	r2 := tc.enroll(genDevicePubPEM(t))
	if r2.OK {
		t.Fatal("second enroll should hit quota")
	}
	if r2.Code != proto.E1004 {
		t.Fatalf("code = %d, want %d", r2.Code, proto.E1004)
	}
	if r2.Msg != "每账号最多 1 张设备证书" {
		t.Fatalf("msg = %q, want 每账号最多 1 张设备证书", r2.Msg)
	}
}

// TestCertQuotaDefault 未配置(quota≤0)时 server.New 归一为默认 3。
func TestCertQuotaDefault(t *testing.T) {
	gwAddr, pin, pw := startQuotaServer(t, 0)
	tc, auth := quotaDial(t, gwAddr, pin, "u1", pw)
	defer tc.conn.Close()
	if !auth.OK {
		t.Fatalf("login failed: %+v", auth)
	}
	if auth.CertQuota != 3 {
		t.Fatalf("AuthResp.CertQuota = %d, want default 3", auth.CertQuota)
	}
}
