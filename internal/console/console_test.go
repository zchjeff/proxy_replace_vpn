//go:build !agent && !client

// console 冒烟测试:登录(含 TOTP 分支)、通道页、鉴权 303。
package console

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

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
		ChannelID: "ch-a-01", CloudID: "a", Name: "a-RDS", Proto: "tcp",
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
	resp.Body.Close()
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
		t.Fatalf("/clouds: want 200 云登记, got %d", code)
	}

	// 页面新增一朵云(数据不是枚举)
	postWith(t, ts, sess, "/clouds/new", map[string][]string{
		"id": {"b"}, "display": {"上海-B"}, "cap": {"192.168.0.0/16,10.1.0.0/16"},
	})
	_, body = getWith(t, ts, sess, "/clouds")
	if !strings.Contains(body, "上海-B") || !strings.Contains(body, "192.168.0.0/16") {
		t.Fatalf("新增云未出现在云登记表: %s", body)
	}

	// 非法标识被拒(大写/太短)
	postWith(t, ts, sess, "/clouds/new", map[string][]string{
		"id": {"Bad"}, "display": {"x"}, "cap": {"192.168.0.0/16"},
	})
	// 非法 cap 被拒
	postWith(t, ts, sess, "/clouds/new", map[string][]string{
		"id": {"c2"}, "display": {"x"}, "cap": {"not-a-cidr"},
	})
	_, body = getWith(t, ts, sess, "/clouds")
	if strings.Contains(body, "not-a-cidr") {
		t.Fatal("非法 cap 不应入表")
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
	postWith(t, ts, sess, "/channels/new", map[string][]string{
		"cloud": {"a"}, "channel_id": {}, "name": {"a-rds2"}, "proto": {"tcp"},
		"target": {"10.0.0.5:3306"}, "max_sessions": {"4"}, "idle_timeout_s": {"1800"},
	})
	ch, _ := st.GetChannel(context.Background(), "ch-a-02")
	if ch == nil {
		t.Fatal("合法通道未自动分配 ch-a-02")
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
	if !strings.Contains(body, "尚无已签名配置") && !strings.Contains(body, "已同步") && !strings.Contains(body, "未同步") {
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
	var flashVal string
	for _, ck := range resp.Cookies() {
		if ck.Name == "zzflash" {
			flashVal = ck.Value
		}
	}
	if flashVal == "" {
		t.Fatal("错误登录未写 flash cookie")
	}
	// 带 flash cookie 回登录页,提示必须完整(中文不被剥)
	req, _ := http.NewRequest("GET", ts.URL+"/login", nil)
	req.AddCookie(&http.Cookie{Name: "zzflash", Value: flashVal})
	resp2, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	body, _ := io.ReadAll(resp2.Body)
	if !strings.Contains(string(body), "账号或密码错误") {
		t.Fatalf("flash 丢中文: raw=%q", flashVal)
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

	// 回显:input 必须带当前值
	_, body := getWith(t, ts, sess, "/channels")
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
	// 再取消一次 → 诚实报错,不得留下假成功的审计行
	postWith(t, ts, sess, "/grants/revoke", map[string][]string{"group": {"dev"}, "channel_id": {"ch-a-01"}})
	logs, _ := st.ListChangeLogs(ctx, 100)
	n := 0
	for _, l := range logs {
		if l.Action == "grant.revoke" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("revoke 假成功留痕 %d 条(应为 1)", n)
	}
}

// P7:重复登记已存在的云 id 必须被拒,不得静默覆盖显示名与 cap。
func TestCloudReRegisterRejected(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ctx := context.Background()
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	postWith(t, ts, sess, "/clouds/new", map[string][]string{
		"id": {"a"}, "display": {"冒充覆盖"}, "cap": {"10.9.9.0/24"},
	})
	for _, cl := range mustListClouds(t, st, ctx) {
		if cl.ID == "a" && (cl.Display != "上海-A" || len(cl.CapCIDRs) != 0) {
			t.Fatalf("重复登记覆盖了已有云: %+v", cl)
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

// P9:会话 15 分钟无操作必须失效(锁屏重新登录)。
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
