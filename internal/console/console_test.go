//go:build !agent && !client

// console 冒烟测试:登录、通道页、鉴权 303。
package console

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zz/internal/authn"
	"zz/internal/notify"
	"zz/internal/signer"
	"zz/internal/store"
)

func newTestConsole(t *testing.T) (*Console, *store.Store, string, string) {
	return newTestConsoleWithHooks(t, Hooks{})
}

func newTestConsoleWithHooks(t *testing.T, hooks Hooks) (*Console, *store.Store, string, string) {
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
		ChannelID: "ch-a-01", CloudID: "a", Name: "a-RDS", Proto: "tcp",
		Target: "10.0.0.5:3306", MaxSessions: 4, IdleTimeoutS: 1800, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	c, err := New(st, sg, hooks, notify.New(""), t.TempDir(), "", false, ClientConfig{}, nil)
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

func TestConsoleAllPagesRender(t *testing.T) {
	c, _, user, pass := newTestConsole(t)
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)
	for _, path := range []string{
		"/", "/channels", "/channels?q=rds&cloud=a&status=已生效",
		"/channels/new", "/channels/edit?cid=ch-a-01",
		"/channel/ch-a-01", "/channel/ch-a-01?tab=config",
		"/channel/ch-a-01?tab=logs", "/channel/ch-a-01?tab=history",
		"/channels/delete/ch-a-01",
		"/clouds", "/clouds/new", "/clouds/new?cloud=a",
		"/grants", "/users", "/users?tab=matrix",
		"/users?tab=derive&target=boss", "/users/edit?name=boss",
		"/conns", "/conns?tab=audit", "/conns?tab=alerts",
		"/agent/a", "/agent/a?tab=whitelist", "/agent/a?tab=package", "/agent/a?tab=naming",
		"/channel/ch-a-01/toggle", "/clouds/del/a", "/download",
	} {
		status, body := getWith(t, ts, sess, path)
		if status != http.StatusOK {
			t.Errorf("%s: status %d", path, status)
		}
		if body == "" || strings.Contains(body, "console: render") {
			t.Errorf("%s: bad render: %s", path, body)
		}
	}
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
	for _, path := range []string{"/", "/channels", "/grants", "/users", "/conns", "/conns?tab=audit"} {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.AddCookie(sess)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: want 200, got %d", path, resp.StatusCode)
		}
		if path == "/channels" && !strings.Contains(string(body), "ch-a-01") {
			t.Fatalf("/channels page missing channel: %s", body)
		}
	}
}

// ---- S11 云登记表 / S5 通道详情 / S4 编辑+预检 ----

func getWith(t *testing.T, ts *httptest.Server, sess *http.Cookie, path string) (int, string) {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("GET", ts.URL+path, nil)
	req.AddCookie(sess)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func getStatusLoc(t *testing.T, ts *httptest.Server, sess *http.Cookie, path string) (int, string) {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("GET", ts.URL+path, nil)
	if sess != nil {
		req.AddCookie(sess)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Location")
}

func postWith(t *testing.T, ts *httptest.Server, sess *http.Cookie, path string, form map[string][]string) *http.Response {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("POST", ts.URL+path, strings.NewReader(url.Values(form).Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sess)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return resp
}

func TestConsoleCloudsPage(t *testing.T) {
	c, _, user, pass := newTestConsole(t)
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	// S11 页面渲染:列表 + 新增表单
	code, body := getWith(t, ts, sess, "/clouds")
	if code != 200 || !strings.Contains(body, "云登记") {
		t.Fatalf("/clouds: want 200 云登记, got %d: %s", code, body)
	}

	// 页面新增一朵云(数据不是枚举):向导步1 身份 → 步2 网络
	resp := postWith(t, ts, sess, "/clouds/wizard/identity", map[string][]string{
		"id": {"b"}, "display": {"上海-B"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("向导步1 应 303 跳步2, got %d", resp.StatusCode)
	}
	_, body = getWith(t, ts, sess, "/clouds/new?cloud=b")
	if !strings.Contains(body, "上海-B") || !strings.Contains(body, "cap 网段上限") {
		t.Fatalf("向导步2 未回显新云: %s", body)
	}
	postWith(t, ts, sess, "/clouds/wizard/network", map[string][]string{
		"cloud": {"b"}, "cap": {"192.168.0.0/16,10.1.0.0/16"},
	})
	_, body = getWith(t, ts, sess, "/clouds")
	if !strings.Contains(body, "上海-B") || !strings.Contains(body, "192.168.0.0/16") {
		t.Fatalf("新增云未出现在云登记表: %s", body)
	}

	// 非法标识被拒:向导步1 200 回渲染字段错误,不落库
	resp = postWith(t, ts, sess, "/clouds/wizard/identity", map[string][]string{
		"id": {"Bad"}, "display": {"x"},
	})
	wizBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(wizBody), "云标识必须小写字母开头") {
		t.Fatalf("非法标识未报字段错误: %d %s", resp.StatusCode, wizBody)
	}
	// 非法 cap 被拒:向导步2 200 回渲染字段错误,不落库
	resp = postWith(t, ts, sess, "/clouds/wizard/network", map[string][]string{
		"cloud": {"b"}, "cap": {"not-a-cidr"},
	})
	wizBody, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(wizBody), "cap 网段不是合法 CIDR") {
		t.Fatalf("非法 cap 未报字段错误: %d %s", resp.StatusCode, wizBody)
	}
	_, body = getWith(t, ts, sess, "/clouds")
	if strings.Contains(body, "not-a-cidr") {
		t.Fatal("非法 cap 不应入表")
	}
}

// /clouds/status.json:云列表/总览/系统页的 5s 状态轮询端点,返回全量 cloudID→agent 状态快照。
func TestCloudsStatusJSON(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()

	// 未登录跳登录页(auth 中间件 303)
	if code, loc := getStatusLoc(t, ts, nil, "/clouds/status.json"); code != 303 || loc != "/login" {
		t.Fatalf("未登录应 303 /login, got %d %s", code, loc)
	}

	sess := login(t, ts, user, pass)
	// 初始:仅种子云 a,无 agent → {"a":""}
	code, body := getWith(t, ts, sess, "/clouds/status.json")
	if code != 200 || !strings.Contains(body, `"a":""`) {
		t.Fatalf("status.json 初始应为 {\"a\":\"\"}, got %d: %s", code, body)
	}

	// 云 b 走向导登记;云 a 注册 agent 并上线 → 快照两键,状态分别为 online/""
	postWith(t, ts, sess, "/clouds/wizard/identity", map[string][]string{
		"id": {"b"}, "display": {"上海-B"},
	})
	postWith(t, ts, sess, "/clouds/wizard/network", map[string][]string{
		"cloud": {"b"}, "cap": {"192.168.0.0/16"},
	})
	id, err := st.UpsertAgent(context.Background(), "a", "a-agent", "a.internal:443", "aa:bb")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateAgentStatus(context.Background(), id, "online"); err != nil {
		t.Fatal(err)
	}
	code, body = getWith(t, ts, sess, "/clouds/status.json")
	var m map[string]string
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("status.json 非法 JSON: %v: %s", err, body)
	}
	if code != 200 || len(m) != 2 || m["a"] != "online" || m["b"] != "" {
		t.Fatalf("status.json 应为 {a:online, b:\"\"}, got %d %v", code, m)
	}
}

func TestConsoleChannelPrefixAndPrecheck(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	// 云 a 的 cap 与 allowed
	if err := st.SetCloudCap(context.Background(), "a", []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCloudPolicy(context.Background(), "a", store.CloudPolicy{
		AllowedCIDRs: []string{"10.0.0.0/8"}, AllowedPorts: []uint16{3306},
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	// 前缀违规:cid 无 ch-a- 前缀 → 拒
	postWith(t, ts, sess, "/channels/new", map[string][]string{
		"cloud": {"a"}, "channel_id": {"ch-b-01"}, "name": {"a-rds"}, "proto": {"tcp"},
		"target": {"10.0.0.5:3306"}, "max_sessions": {"4"}, "idle_timeout_s": {"1800"},
	})
	if ch, _ := st.GetChannel(context.Background(), "ch-b-01"); ch != nil {
		t.Fatal("cid 前缀违规仍被创建")
	}
	// 前缀违规:通道名无 a- 前缀 → 拒
	postWith(t, ts, sess, "/channels/new", map[string][]string{
		"cloud": {"a"}, "channel_id": {}, "name": {"rds"}, "proto": {"tcp"},
		"target": {"10.0.0.5:3306"}, "max_sessions": {"4"}, "idle_timeout_s": {"1800"},
	})

	// 分支③:IP 超出 cap(11.x)→ 即便勾 elevate 也拒
	postWith(t, ts, sess, "/channels/new", map[string][]string{
		"cloud": {"a"}, "channel_id": {}, "name": {"a-rds2"}, "proto": {"tcp"},
		"target": {"11.0.0.5:3306"}, "max_sessions": {"4"}, "idle_timeout_s": {"1800"}, "elevate": {"1"},
	})
	if ch, _ := st.GetChannel(context.Background(), "ch-a-02"); ch != nil {
		t.Fatal("IP 超出 cap 仍被创建")
	}

	// 分支①:IP+端口都在 allowed → 直接创建,cid 自动分配
	gid, _ := st.UpsertGroup(context.Background(), "dev")
	postWith(t, ts, sess, "/channels/new", map[string][]string{
		"cloud": {"a"}, "channel_id": {}, "name": {"a-rds2"}, "proto": {"tcp"},
		"target": {"10.0.0.5:3306"}, "max_sessions": {"4"}, "idle_timeout_s": {"1800"},
		"time_from": {"08:00"}, "time_to": {"20:00"}, "bandwidth_kbps": {"256"},
		"group": {"dev"},
	})
	ch, _ := st.GetChannel(context.Background(), "ch-a-02")
	if ch == nil {
		t.Fatal("合法通道未自动分配 ch-a-02")
	}
	if ch.TimeFrom != "08:00" || ch.TimeTo != "20:00" || ch.BandwidthKBps != 256 {
		t.Fatalf("附加约束未保存: %+v", ch)
	}
	// 表单里的授权组必须真的落到 grants(否则通道建了但没人能用)。
	grants, _ := st.GroupGrants(context.Background(), gid)
	if len(grants) != 1 || grants[0] != "ch-a-02" {
		t.Fatalf("通道授权组未保存: %v", grants)
	}

	// 分支②:端口不在 allowed(6379)→ 不勾 elevate 拒;勾了 → 创建且端口入 allowed
	postWith(t, ts, sess, "/channels/new", map[string][]string{
		"cloud": {"a"}, "channel_id": {}, "name": {"a-redis"}, "proto": {"tcp"},
		"target": {"10.0.0.6:6379"}, "max_sessions": {"4"}, "idle_timeout_s": {"1800"},
	})
	if ch, _ := st.GetChannel(context.Background(), "ch-a-03"); ch != nil {
		t.Fatal("未勾 elevate 仍创建了超范围端口通道")
	}
	postWith(t, ts, sess, "/channels/new", map[string][]string{
		"cloud": {"a"}, "channel_id": {}, "name": {"a-redis"}, "proto": {"tcp"},
		"target": {"10.0.0.6:6379"}, "max_sessions": {"4"}, "idle_timeout_s": {"1800"}, "elevate": {"1"},
	})
	ch, _ = st.GetChannel(context.Background(), "ch-a-03")
	if ch == nil {
		t.Fatal("勾选 elevate 后未创建通道")
	}
	pol, _ := st.GetCloudPolicy(context.Background(), "a")
	found := false
	for _, p := range pol.AllowedPorts {
		if p == 6379 {
			found = true
		}
	}
	if !found {
		t.Fatal("elevate 未把端口加入 allowed_ports")
	}
}

func TestConsoleChannelDetailAndEdit(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	// S5 详情页:基本信息 + 期望/实际 + 同步判定
	code, body := getWith(t, ts, sess, "/channel/ch-a-01")
	if code != 200 || !strings.Contains(body, "ch-a-01") || !strings.Contains(body, "RDS") {
		t.Fatalf("/channel/ch-a-01: got %d", code)
	}
	if !strings.Contains(body, "尚无已签名配置") && !strings.Contains(body, "已同步") && !strings.Contains(body, "未同步") && !strings.Contains(body, "等待 agent 上线") && !strings.Contains(body, "下发中") && !strings.Contains(body, "配置漂移") {
		t.Fatal("详情页缺同步判定")
	}
	// 不存在的通道 → 303
	if code, _ = getWith(t, ts, sess, "/channel/ch-none"); code != http.StatusSeeOther {
		t.Fatalf("未知通道应 303, got %d", code)
	}

	// S4 编辑:改 target 到未放行端口 + elevate → 端口入 allowed,提示存量连接不受影响
	if err := st.SetCloudCap(context.Background(), "a", []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCloudPolicy(context.Background(), "a", store.CloudPolicy{
		AllowedCIDRs: []string{"10.0.0.0/8"}, AllowedPorts: []uint16{3306},
	}); err != nil {
		t.Fatal(err)
	}
	postWith(t, ts, sess, "/channels/edit", map[string][]string{
		"channel_id": {"ch-a-01"}, "name": {"a-RDS2"}, "target": {"10.0.0.7:6380"},
		"max_sessions": {"8"}, "idle_timeout_s": {"900"}, "elevate": {"1"},
	})
	ch, _ := st.GetChannel(context.Background(), "ch-a-01")
	if ch == nil || ch.Target != "10.0.0.7:6380" || ch.MaxSessions != 8 {
		t.Fatalf("编辑未生效: %+v", ch)
	}
	pol, _ := st.GetCloudPolicy(context.Background(), "a")
	found := false
	for _, p := range pol.AllowedPorts {
		if p == 6380 {
			found = true
		}
	}
	if !found {
		t.Fatal("编辑预检未把新端口加入 allowed_ports")
	}
	// 留痕:channel.edit
	logs, _ := st.ListChangeLogs(context.Background(), 20)
	found = false
	for _, l := range logs {
		if l.Action == "channel.edit" && l.Target == "ch-a-01" {
			found = true
		}
	}
	if !found {
		t.Fatal("编辑未留痕 channel.edit")
	}
}

// ---- 回归测试:对应 UI 测试报告 Bug #1–#4 / P7 / P9 ----

// Bug #1:flash cookie 必须转义,中文提示不能被剥掉。
func TestFlashKeepsChinese(t *testing.T) {
	c, _, user, _ := newTestConsole(t)
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm(ts.URL+"/login", map[string][]string{"user": {user}, "password": {"wrong"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var flashHeader string
	for _, h := range resp.Header.Values("Set-Cookie") {
		if strings.HasPrefix(h, "zzflash=") {
			flashHeader = strings.SplitN(h, ";", 2)[0]
		}
	}
	if flashHeader == "" {
		t.Fatal("错误登录未写 flash cookie")
	}
	// 用原始 Set-Cookie 值回放:resp.Cookies() 会先解码中文,再写回会被
	// net/http 的 cookie 清洗剥掉非 ASCII,这是测试自身的回放问题。
	req, _ := http.NewRequest("GET", ts.URL+"/login", nil)
	req.Header.Set("Cookie", flashHeader)
	resp2, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	body, _ := io.ReadAll(resp2.Body)
	if !strings.Contains(string(body), "账号或密码错误") {
		t.Fatalf("flash 丢中文: raw=%q", flashHeader)
	}
}

// Bug #2:白名单表单要回显当前值;空提交无「确认清空」不得静默清空。
func TestPolicyEchoAndEmptyGuard(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ctx := context.Background()
	if err := st.SetCloudCap(ctx, "a", []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCloudPolicy(ctx, "a", store.CloudPolicy{
		AllowedCIDRs: []string{"10.0.0.0/24"}, AllowedPorts: []uint16{3306},
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	// 回显:云详情白名单 tab 的 input 必须带当前值
	_, body := getWith(t, ts, sess, "/agent/a?tab=whitelist")
	if !strings.Contains(body, `value="10.0.0.0/24"`) {
		t.Fatalf("白名单 cidrs 未回显: %s", body)
	}

	// 空提交且未勾「确认清空」→ 拒绝,白名单保持不变
	postWith(t, ts, sess, "/policy", map[string][]string{"cloud": {"a"}})
	pol, _ := st.GetCloudPolicy(ctx, "a")
	if len(pol.AllowedCIDRs) != 1 || pol.AllowedCIDRs[0] != "10.0.0.0/24" {
		t.Fatalf("空提交静默清空了白名单: %+v", pol)
	}

	// 勾「确认清空」→ 允许清空
	postWith(t, ts, sess, "/policy", map[string][]string{"cloud": {"a"}, "confirm_clear": {"1"}})
	pol, _ = st.GetCloudPolicy(ctx, "a")
	if len(pol.AllowedCIDRs) != 0 || len(pol.AllowedPorts) != 0 {
		t.Fatalf("确认清空未生效: %+v", pol)
	}
}

// Bug #3:软删通道的名称永久禁复用;自动分配 ID 不得撞上已删编号。
func TestChannelSoftDeleteReserveAndAutoID(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ctx := context.Background()
	if err := st.SetCloudCap(ctx, "a", []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCloudPolicy(ctx, "a", store.CloudPolicy{
		AllowedCIDRs: []string{"10.0.0.0/8"}, AllowedPorts: []uint16{3306},
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	// 软删唯一的通道 ch-a-01
	if err := st.SoftDeleteChannel(ctx, "ch-a-01"); err != nil {
		t.Fatal(err)
	}
	// 复用已删通道名(换新 ID)→ 必须被拒
	postWith(t, ts, sess, "/channels/new", map[string][]string{
		"cloud": {"a"}, "channel_id": {"ch-a-99"}, "name": {"a-RDS"}, "proto": {"tcp"},
		"target": {"10.0.0.5:3306"}, "max_sessions": {"4"}, "idle_timeout_s": {"1800"},
	})
	if ch, _ := st.GetChannel(ctx, "ch-a-99"); ch != nil {
		t.Fatal("已删除通道的名称被复用")
	}
	// 自动分配:不得再提已删的 ch-a-01,应得 ch-a-02
	postWith(t, ts, sess, "/channels/new", map[string][]string{
		"cloud": {"a"}, "channel_id": {}, "name": {"a-new"}, "proto": {"tcp"},
		"target": {"10.0.0.5:3306"}, "max_sessions": {"4"}, "idle_timeout_s": {"1800"},
	})
	if ch, _ := st.GetChannel(ctx, "ch-a-01"); ch != nil {
		t.Fatal("自动分配复用了已删 ID")
	}
	ch, _ := st.GetChannel(ctx, "ch-a-02")
	if ch == nil {
		t.Fatal("自动分配未得到 ch-a-02")
	}
}

// Bug #4:UpsertGroup 冲突路径不得返回陈旧 LastInsertId;授权/入组/取消全链路要真正落库。
func TestGrantWorkflowRoundtrip(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ctx := context.Background()
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	// 同名建组两次,中间插入别的行 → 两次必须拿到同一个组 id
	id1, err := st.UpsertGroup(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertUser(ctx, "u1", "hash-x"); err != nil {
		t.Fatal(err)
	}
	id2, err := st.UpsertGroup(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if id1 != id2 {
		t.Fatalf("UpsertGroup 冲突路径返回陈旧 id: %d != %d", id1, id2)
	}

	// 渲染出的矩阵单元格必须带真实组 id;否则浏览器提交的 value 全是 "|row",
	// 一次勾选会误改所有组(浏览器 E2E 发现)。
	req, _ := http.NewRequest("GET", ts.URL+"/grants", nil)
	req.AddCookie(sess)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(page), fmt.Sprintf(`name="group_id" value="%d"`, id1)) {
		t.Fatalf("授权矩阵单元格缺少组 id %d: %s", id1, page)
	}
	// 即时勾选接口 → 真正入库并留痕(不再需要“保存矩阵”按钮)
	postWith(t, ts, sess, "/grants/toggle", map[string][]string{"group_id": {fmt.Sprint(id1)}, "channel_row_id": {fmt.Sprint(1)}, "want": {"1"}})
	grantsNow, _ := st.GroupGrants(ctx, id1)
	if len(grantsNow) != 1 || grantsNow[0] != "ch-a-01" {
		t.Fatalf("即时授权未生效: %v", grantsNow)
	}
	postWith(t, ts, sess, "/grants/toggle", map[string][]string{"group_id": {fmt.Sprint(id1)}, "channel_row_id": {fmt.Sprint(1)}, "want": {"0"}})
	grantsNow, _ = st.GroupGrants(ctx, id1)
	if len(grantsNow) != 0 {
		t.Fatalf("即时撤权未生效: %v", grantsNow)
	}

	// 授权 → 真正入库
	postWith(t, ts, sess, "/grants/grant", map[string][]string{"group": {"dev"}, "channel_id": {"ch-a-01"}})
	grants, _ := st.GroupGrants(ctx, id1)
	if len(grants) != 1 || grants[0] != "ch-a-01" {
		t.Fatalf("授权未真正生效: %v", grants)
	}
	// 入组 → 真正入库
	postWith(t, ts, sess, "/grants/member", map[string][]string{"group": {"dev"}, "user": {user}})
	members, _ := st.GroupMembers(ctx, id1)
	if len(members) != 1 || members[0] != user {
		t.Fatalf("入组未真正生效: %v", members)
	}
	// 取消授权 → 真正删除
	postWith(t, ts, sess, "/grants/revoke", map[string][]string{"group": {"dev"}, "channel_id": {"ch-a-01"}})
	grants, _ = st.GroupGrants(ctx, id1)
	if len(grants) != 0 {
		t.Fatalf("取消授权未真正删除: %v", grants)
	}
	// 再取消一次 → 诚实报错,不得新增假成功的审计行
	before := countAction(st, ctx, "grant.revoke")
	postWith(t, ts, sess, "/grants/revoke", map[string][]string{"group": {"dev"}, "channel_id": {"ch-a-01"}})
	if after := countAction(st, ctx, "grant.revoke"); after != before {
		t.Fatalf("revoke 假成功留痕 %d 条(应保持 %d)", after, before)
	}
}

func countAction(st *store.Store, ctx context.Context, action string) int {
	logs, _ := st.ListChangeLogs(ctx, 100)
	n := 0
	for _, l := range logs {
		if l.Action == action {
			n++
		}
	}
	return n
}

// P7:重复登记已存在的云 id 必须被拒,不得静默覆盖显示名与 cap。
func TestCloudReRegisterRejected(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ctx := context.Background()
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	// 向导步1 重复登记已存在的云 id → 200 回渲染字段错误,不覆盖
	resp := postWith(t, ts, sess, "/clouds/wizard/identity", map[string][]string{
		"id": {"a"}, "display": {"冒充覆盖"},
	})
	wizBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(wizBody), "拒绝重复登记") {
		t.Fatalf("重复登记未被向导拒绝: %d %s", resp.StatusCode, wizBody)
	}
	for _, cl := range mustListClouds(t, st, ctx) {
		if cl.ID == "a" && (cl.Display != "上海-A" || len(cl.CapCIDRs) != 0) {
			t.Fatalf("重复登记覆盖了已有云: %+v", cl)
		}
	}
}

// S11 清理入口:守卫(带通道的云拒删)+ 软删 + 标识永久占用 + agent 随云清理。
func TestConsoleCloudDelete(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ctx := context.Background()
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	// 带通道的云必须被守卫拦下(初始云 a 有 1 条通道);L2 输名确认:不输名先被拦
	resp := postWith(t, ts, sess, "/clouds/del", map[string][]string{"id": {"a"}})
	flash := ""
	for _, ck := range resp.Cookies() {
		if ck.Name == "zzflash" {
			if v, err := url.QueryUnescape(ck.Value); err == nil {
				flash = v
			}
		}
	}
	if !strings.Contains(flash, "请输入云标识 a 以确认清理") {
		t.Fatalf("未输名未被拦下,flash=%q", flash)
	}
	// 输名正确但云带通道 → 守卫拦下
	resp = postWith(t, ts, sess, "/clouds/del", map[string][]string{"id": {"a"}, "confirm": {"a"}})
	flash = ""
	for _, ck := range resp.Cookies() {
		if ck.Name == "zzflash" {
			if v, err := url.QueryUnescape(ck.Value); err == nil {
				flash = v
			}
		}
	}
	if !strings.Contains(flash, "1 条未删除通道") {
		t.Fatalf("带通道的云未被守卫拦下,flash=%q", flash)
	}
	found := false
	for _, cl := range mustListClouds(t, st, ctx) {
		if cl.ID == "a" {
			found = true
		}
	}
	if !found {
		t.Fatal("守卫失效:带通道的云 a 被删了")
	}

	// 无通道云:向导登记 → 登记 agent → 输名清理 → 云与 agent 都从列表消失
	postWith(t, ts, sess, "/clouds/wizard/identity", map[string][]string{
		"id": {"t"}, "display": {"测试清理云"},
	})
	postWith(t, ts, sess, "/clouds/wizard/network", map[string][]string{
		"cloud": {"t"}, "cap": {"10.9.0.0/16"},
	})
	if _, err := st.UpsertAgent(ctx, "t", "agent-t", "127.0.0.1:1", "fp"); err != nil {
		t.Fatal(err)
	}
	postWith(t, ts, sess, "/clouds/del", map[string][]string{"id": {"t"}, "confirm": {"t"}})
	_, body := getWith(t, ts, sess, "/clouds")
	if strings.Contains(body, "测试清理云") {
		t.Fatalf("清理后云仍在登记表: %s", body)
	}
	for _, cl := range mustListClouds(t, st, ctx) {
		if cl.ID == "t" {
			t.Fatal("清理后 ListClouds 仍含 t")
		}
	}
	agents, err := st.ListAgents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range agents {
		if a.CloudID == "t" {
			t.Fatalf("agent 未随云清理: %+v", a)
		}
	}

	// 清理后的标识永久占用:向导重登记被拒
	resp = postWith(t, ts, sess, "/clouds/wizard/identity", map[string][]string{
		"id": {"t"}, "display": {"冒充新云"},
	})
	wizBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(wizBody), "永久不可复用") {
		t.Fatalf("已清理标识未被向导拒绝: %d %s", resp.StatusCode, wizBody)
	}
	for _, cl := range mustListClouds(t, st, ctx) {
		if cl.ID == "t" {
			t.Fatalf("已清理标识被重新登记: %+v", cl)
		}
	}
}

func mustListClouds(t *testing.T, st *store.Store, ctx context.Context) []store.Cloud {
	t.Helper()
	clouds, err := st.ListClouds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return clouds
}

// agent 页的元数据编辑(承接原 /clouds 行内编辑):保存后回跳 /agent/<cloud>。
func TestAgentMetaSave(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	if err := st.SetCloudCap(context.Background(), "a", []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	code, body := getWith(t, ts, sess, "/agent/a")
	if code != 200 || !strings.Contains(body, "云信息") {
		t.Fatalf("agent 页应含云信息卡: %d %s", code, body)
	}
	resp := postWith(t, ts, sess, "/agent/a/meta", map[string][]string{
		"account": {"aliyun-main"}, "endpoint": {"10.9.9.9:8443"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("保存元数据应 303: %d", resp.StatusCode)
	}
	clouds := mustListClouds(t, st, context.Background())
	filtered := []store.Cloud{}
	for _, cl := range clouds {
		if cl.ID == "a" {
			filtered = append(filtered, cl)
		}
	}
	if len(filtered) != 1 || filtered[0].Account != "aliyun-main" || filtered[0].Endpoint != "10.9.9.9:8443" {
		t.Fatalf("元数据未生效: %+v", filtered)
	}
	// 非法 endpoint 明确拒绝
	resp = postWith(t, ts, sess, "/agent/a/meta", map[string][]string{
		"account": {"aliyun-main"}, "endpoint": {"not-a-hostport"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("非法 endpoint 也应 303 回跳: %d", resp.StatusCode)
	}
	clouds = mustListClouds(t, st, context.Background())
	for _, cl := range clouds {
		if cl.ID == "a" && cl.Endpoint != "10.9.9.9:8443" {
			t.Fatalf("非法 endpoint 不应生效: %+v", cl)
		}
	}

	flashOf := func(resp *http.Response) string {
		t.Helper()
		raw := ""
		for _, h := range resp.Header.Values("Set-Cookie") {
			if strings.HasPrefix(h, "zzflash=") {
				raw = strings.SplitN(strings.SplitN(h, ";", 2)[0], "=", 2)[1]
			}
		}
		if raw == "" {
			t.Fatal("响应未写 flash cookie")
		}
		v, err := url.QueryUnescape(raw)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	capOf := func() []string {
		t.Helper()
		for _, cl := range mustListClouds(t, st, context.Background()) {
			if cl.ID == "a" {
				return cl.CapCIDRs
			}
		}
		t.Fatal("云 a 不见了")
		return nil
	}
	if got := capOf(); len(got) != 1 || got[0] != "10.0.0.0/8" {
		t.Fatalf("seed 云 a cap 应为 10.0.0.0/8: %v", got)
	}
	// 收窄 cap:10.10.0.0/16 ⊆ 10.0.0.0/8,且 allowed 为空 → 通过
	resp = postWith(t, ts, sess, "/agent/a/meta", map[string][]string{
		"account": {"aliyun-main"}, "endpoint": {"10.9.9.9:8443"}, "cap": {"10.10.0.0/16"},
	})
	if msg := flashOf(resp); !strings.Contains(msg, "cap 已收窄为 10.10.0.0/16") {
		t.Fatalf("收窄 cap 文案不符: %q", msg)
	}
	if got := capOf(); len(got) != 1 || got[0] != "10.10.0.0/16" {
		t.Fatalf("收窄后 cap 应为 10.10.0.0/16: %v", got)
	}
	// 非法 CIDR 拒绝
	resp = postWith(t, ts, sess, "/agent/a/meta", map[string][]string{
		"account": {"aliyun-main"}, "endpoint": {"10.9.9.9:8443"}, "cap": {"notacidr"},
	})
	if msg := flashOf(resp); !strings.Contains(msg, "不是合法 CIDR") {
		t.Fatalf("非法 CIDR 文案不符: %q", msg)
	}
	if got := capOf(); len(got) != 1 || got[0] != "10.10.0.0/16" {
		t.Fatalf("非法 CIDR 不应生效: %v", got)
	}
	// 收窄被拒:先设 allowed=10.10.0.0/24,再把 cap 收到 10.10.1.0/24(allowed ⊄ 新 cap)
	resp = postWith(t, ts, sess, "/policy", map[string][]string{
		"cloud": {"a"}, "cidrs": {"10.10.0.0/24"}, "ports": {"3306"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("设置 allowed 应 303: %d", resp.StatusCode)
	}
	resp = postWith(t, ts, sess, "/agent/a/meta", map[string][]string{
		"account": {"aliyun-main"}, "endpoint": {"10.9.9.9:8443"}, "cap": {"10.10.1.0/24"},
	})
	if msg := flashOf(resp); !strings.Contains(msg, "收窄 cap 被拒") {
		t.Fatalf("收窄被拒文案不符: %q", msg)
	}
	if got := capOf(); len(got) != 1 || got[0] != "10.10.0.0/16" {
		t.Fatalf("被拒的收窄不应生效: %v", got)
	}
	// 扩 cap:加 192.168.0.0/16(有新增网段)→ 提示上机同步 agent 本地
	resp = postWith(t, ts, sess, "/agent/a/meta", map[string][]string{
		"account": {"aliyun-main"}, "endpoint": {"10.9.9.9:8443"}, "cap": {"10.10.0.0/16, 192.168.0.0/16"},
	})
	if msg := flashOf(resp); !strings.Contains(msg, "cap 已更新为") || !strings.Contains(msg, "上机同步") {
		t.Fatalf("扩 cap 文案不符: %q", msg)
	}
	if got := capOf(); len(got) != 2 || got[0] != "10.10.0.0/16" || got[1] != "192.168.0.0/16" {
		t.Fatalf("扩后 cap 应为两段: %v", got)
	}
}

// 连接测试入口:云登记行 ping 一次;通道经 agent 对目标真实校验/拨号。
func TestConnectTestEntryPoints(t *testing.T) {
	c, st, user, pass := newTestConsoleWithHooks(t, Hooks{
		TestChannel: func(ctx context.Context, channelID string) (TestResult, error) {
			if channelID == "ch-a-01" {
				return TestResult{OK: true, RTTms: 12}, nil
			}
			return TestResult{OK: false, Code: 3002, Msg: "E3002 目标不在白名单内,已被 agent 拒绝:10.99.0.5:3306"}, nil
		},
		TestCloud: func(ctx context.Context, cloudID string) (TestResult, error) {
			return TestResult{OK: true, RTTms: 6}, nil
		},
	})
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	flashOf := func(resp *http.Response) string {
		t.Helper()
		raw := ""
		for _, h := range resp.Header.Values("Set-Cookie") {
			if strings.HasPrefix(h, "zzflash=") {
				raw = strings.SplitN(strings.SplitN(h, ";", 2)[0], "=", 2)[1]
			}
		}
		if raw == "" {
			t.Fatal("响应未写 flash cookie")
		}
		v, err := url.QueryUnescape(raw)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// 通道级:通过(TCP 拨号测 RTT)
	resp := postWith(t, ts, sess, "/channels/test", map[string][]string{"channel_id": {"ch-a-01"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("通道连接测试应 303: %d", resp.StatusCode)
	}
	if msg := flashOf(resp); !strings.Contains(msg, "连接测试通过") || !strings.Contains(msg, "RTT 12 ms") {
		t.Fatalf("通道通过文案不符: %q", msg)
	}
	// 通道级:失败(E3002)——先补一条会越界的通道
	if err := st.UpsertChannel(context.Background(), &store.Channel{
		ChannelID: "ch-a-02", CloudID: "a", Name: "a-OOB", Proto: "tcp",
		Target: "10.99.0.5:3306", MaxSessions: 4, IdleTimeoutS: 1800, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	resp = postWith(t, ts, sess, "/channels/test", map[string][]string{"channel_id": {"ch-a-02"}})
	if msg := flashOf(resp); !strings.Contains(msg, "连接测试失败") || !strings.Contains(msg, "E3002") {
		t.Fatalf("通道失败文案不符: %q", msg)
	}
	// 通道不存在
	resp = postWith(t, ts, sess, "/channels/test", map[string][]string{"channel_id": {"ch-a-99"}})
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(flashOf(resp), "通道不存在") {
		t.Fatalf("通道不存在应回 flash: %d", resp.StatusCode)
	}
	// 云级:通过
	resp = postWith(t, ts, sess, "/clouds/test", map[string][]string{"cloud": {"a"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("云连接测试应 303: %d", resp.StatusCode)
	}
	if msg := flashOf(resp); !strings.Contains(msg, "连接测试通过:云 a 隧道在线,RTT 6 ms") {
		t.Fatalf("云通过文案不符: %q", msg)
	}
	// 云不存在
	resp = postWith(t, ts, sess, "/clouds/test", map[string][]string{"cloud": {"x"}})
	if !strings.Contains(flashOf(resp), "云不存在") {
		t.Fatal("云不存在应回 flash")
	}
	// 留痕:channel.test / cloud.test
	logs, _ := st.ListChangeLogs(context.Background(), 50)
	var hasCh, hasCloud bool
	for _, l := range logs {
		if l.Action == "channel.test" && l.Target == "a" {
			hasCh = true
		}
		if l.Action == "cloud.test" && l.Target == "a" {
			hasCloud = true
		}
	}
	if !hasCh || !hasCloud {
		t.Fatalf("连接测试未留痕: channel.test=%v cloud.test=%v", hasCh, hasCloud)
	}

	// 钩子未接:明确提示而非 500
	c2, _, _, _ := newTestConsole(t)
	ts2 := httptest.NewServer(c2.Handler())
	defer ts2.Close()
	sess2 := login(t, ts2, user, pass)
	resp = postWith(t, ts2, sess2, "/channels/test", map[string][]string{"channel_id": {"ch-a-01"}})
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(flashOf(resp), "隧道组件不可用") {
		t.Fatalf("钩子未接应提示不可用: %d", resp.StatusCode)
	}
}

// 一次性下载链接必须用 token 的哈希查库(曾用原文查询导致链接永久 410)。
func TestPackageDownloadUsesTokenHash(t *testing.T) {
	c, st, _, _ := newTestConsole(t)
	ctx := context.Background()
	agentID, err := st.UpsertAgent(ctx, "a", "agent-a", "127.0.0.1:443", strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "pkg.tgz")
	if err := os.WriteFile(archive, []byte("archive-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePackage(ctx, agentID, authn.HashToken("tok-download"), archive, "sha", time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/package/tok-download")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "archive-bytes" {
		t.Fatalf("下载失败: %d %q", resp.StatusCode, b)
	}
	resp2, err := http.Get(ts.URL + "/package/tok-download")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusGone {
		t.Fatalf("一次性链接应 410, got %d", resp2.StatusCode)
	}
}

// endpoint 端口即物料监听端口:装机脚注必须回显该端口,不能写死 443。
func TestAgentPageShowsEndpointPort(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	if err := st.SetCloudMeta(context.Background(), "a", "", "10.1.1.1:4096"); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)
	code, body := getWith(t, ts, sess, "/agent/a?tab=package")
	if code != 200 {
		t.Fatalf("agent 页应 200, got %d", code)
	}
	if !strings.Contains(body, "安全组放行 4096") {
		t.Fatalf("脚注未回显 endpoint 端口 4096: %s", body)
	}
	if strings.Contains(body, "安全组放行 443") {
		t.Fatal("endpoint 端口为 4096 时不应再提示 443")
	}
}

func TestSessionIdleLock(t *testing.T) {
	c, _, user, pass := newTestConsole(t)
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	if code, _ := getWith(t, ts, sess, "/channels"); code != 200 {
		t.Fatalf("活跃会话应 200, got %d", code)
	}
	// 把 lastSeen 拨回 16 分钟前 → 会话必须作废
	c.mu.Lock()
	for _, s := range c.sessions {
		s.lastSeen = time.Now().Add(-16 * time.Minute)
	}
	c.mu.Unlock()
	if code, _ := getWith(t, ts, sess, "/channels"); code != http.StatusSeeOther {
		t.Fatalf("空闲 15 分钟未锁屏: %d", code)
	}
}

// TestAgentCapMismatchCard 概览页直接暴露“allowed 超出 agent 本地 cap”:
// 这种下发必被 agent 拒收,页面要给出上机修复命令,cap 补齐后提示消失。
func TestAgentCapMismatchCard(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ctx := context.Background()
	if err := st.SetCloudCap(ctx, "a", []string{"172.31.11.0/24", "192.168.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCloudPolicy(ctx, "a", store.CloudPolicy{
		AllowedCIDRs: []string{"172.31.11.0/24", "192.168.0.0/16"},
		AllowedPorts: []uint16{9001},
	}); err != nil {
		t.Fatal(err)
	}
	agentID, err := st.UpsertAgent(ctx, "a", "agent-a", "10.0.0.1:443", strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAgentCap(ctx, agentID, []string{"172.31.11.0/24"}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	code, body := getWith(t, ts, sess, "/agent/a")
	if code != 200 || !strings.Contains(body, "agent 本地 cap 覆盖不了") {
		t.Fatalf("概览页应提示 agent 本地 cap 不足: %d", code)
	}
	if !strings.Contains(body, "zz-agent agent cap set 172.31.11.0/24,192.168.0.0/16") {
		t.Fatalf("提示应带上机修复命令(扩到登记 cap): %s", body)
	}
	if !strings.Contains(body, "192.168.0.0/16") {
		t.Fatalf("提示应列出超出条目")
	}

	// agent 本地 cap 补齐后,提示消失。
	if err := st.SetAgentCap(ctx, agentID, []string{"172.31.11.0/24", "192.168.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	code, body = getWith(t, ts, sess, "/agent/a")
	if code != 200 || strings.Contains(body, "agent 本地 cap 覆盖不了") {
		t.Fatalf("cap 补齐后不应再提示: %d", code)
	}
}
