//go:build !agent && !client

// console 冒烟测试:登录(含 TOTP 分支)、通道页、鉴权 303。
package console

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zz/internal/authn"
	"zz/internal/notify"
	"zz/internal/signer"
	"zz/internal/store"
)

func newTestConsole(t *testing.T) (*Console, *store.Store, string, string) {
	t.Helper()
	dir := t.TempDir()
	sg, err := signer.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	hash, err := authn.HashPassword("test-password-1")
	if err != nil {
		t.Fatal(err)
	}
	uid, err := st.UpsertUser(context.Background(), "boss", hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAdmin(context.Background(), uid, true); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCloud(context.Background(), "a", "上海-A"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChannel(context.Background(), &store.Channel{
		ChannelID: "ch-a-01", CloudID: "a", Name: "RDS", Proto: "tcp",
		Target: "10.0.0.5:3306", MaxSessions: 4, IdleTimeoutS: 1800, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	c, err := New(st, sg, Hooks{}, notify.New(""), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, st, "boss", "test-password-1"
}

func login(t *testing.T, ts *httptest.Server, user, pass string) *http.Cookie {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm(ts.URL+"/login", map[string][]string{
		"user": {user}, "password": {pass},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	for _, ck := range resp.Cookies() {
		if ck.Name == "zzsess" {
			return ck
		}
	}
	return nil
}

func TestConsoleLoginAndPages(t *testing.T) {
	c, _, user, pass := newTestConsole(t)
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()

	// 未登录 → 303(客户端不跟随重定向)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("want 303 for anonymous, got %d", resp.StatusCode)
	}

	// 错密码 → 不发会话 cookie(可能 303 回登录页或 200 回显,都算失败)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ = client.PostForm(ts.URL+"/login", map[string][]string{"user": {user}, "password": {"wrong"}})
	resp.Body.Close()
	for _, ck := range resp.Cookies() {
		if ck.Name == "zzsess" {
			t.Fatal("wrong password must not issue a session cookie")
		}
	}

	// 正确密码 → 会话 cookie
	sess := login(t, ts, user, pass)
	if sess == nil {
		t.Fatal("login did not set session cookie")
	}

	// 各页 200
	for _, path := range []string{"/", "/channels", "/grants", "/users", "/conns", "/audit"} {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.AddCookie(sess)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body := make([]byte, 4096)
		n, _ := resp.Body.Read(body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: want 200, got %d", path, resp.StatusCode)
		}
		if path == "/channels" && !strings.Contains(string(body[:n]), "ch-a-01") {
			t.Fatalf("/channels page missing channel: %s", body[:n])
		}
	}
}

func TestConsoleTOTPRequired(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	// 给管理员开 TOTP
	secret, err := authn.GenerateTOTP()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.UserByName(context.Background(), user)
	_ = st.SetTOTP(context.Background(), u.ID, secret)

	ts := httptest.NewServer(c.Handler())
	defer ts.Close()

	// 不带 code → 不发会话
	if sess := login(t, ts, user, pass); sess != nil {
		t.Fatal("login without TOTP code must fail when secret is set")
	}
}
