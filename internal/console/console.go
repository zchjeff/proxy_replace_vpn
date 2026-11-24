//go:build !agent && !client

// Package console:ZZ 控制台(SSR,单二进制内嵌模板)。页面:S1 登录、
// S2 总览(云+agent 状态)、S3 agent 详情/安装包、S4 通道、S5 授权组、
// S6 用户、S10 连接日志、S11 操作留痕、下载页。
package console

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"zz/internal/authn"
	"zz/internal/notify"
	"zz/internal/signer"
	"zz/internal/store"
)

//go:embed templates/*.html
var tmplFS embed.FS

// Hooks 是控制台对服务端的回调。
type Hooks struct {
	// Rebuild 重建并推送某云配置(server.RebuildConfig)。
	Rebuild func(ctx context.Context, cloudID, actor string) (uint64, error)
	// BuildPackage 生成 agent 安装包,返回 (token, archivePath, manifestSHA, err)。
	BuildPackage func(cloudID, name, listen string) (string, string, string, error)
	// AgentStatuses 返回各云隧道的在线状态(transport 等)。
	AgentStatuses func() map[string]string
}

// Console 是控制台 HTTP 服务。
type Console struct {
	st     *store.Store
	sg     *signer.Signer
	hooks  Hooks
	notify *notify.Notifier
	log    *slog.Logger
	lim    *authn.Limiter
	pkgDir string

	mu       sync.Mutex
	sessions map[string]*session
	tpl      map[string]*template.Template
}

type session struct {
	user      string
	expiresAt time.Time
}

const sessionTTL = 12 * time.Hour

// New 构造控制台。
func New(st *store.Store, sg *signer.Signer, hooks Hooks, nf *notify.Notifier, pkgDir string, logger *slog.Logger) (*Console, error) {
	c := &Console{
		st: st, sg: sg, hooks: hooks, notify: nf,
		log:    logger,
		lim:    authn.NewLimiter(),
		pkgDir: pkgDir,
		sessions: make(map[string]*session),
	}
	funcs := template.FuncMap{
		"fmtTime":  func(ts int64) string { return time.Unix(ts, 0).Format("01-02 15:04:05") },
		"fmtDur":   fmtDuration,
		"fmtBytes": fmtBytes,
		"add":      func(a, b int) int { return a + b },
	}
	c.tpl = make(map[string]*template.Template)
	for _, page := range []string{"login", "dashboard", "channels", "grants", "users", "conns", "audit", "agent", "download"} {
		t, err := template.New("layout").Funcs(funcs).ParseFS(tmplFS, "templates/layout.html", "templates/"+page+".html")
		if err != nil {
			return nil, err
		}
		c.tpl[page] = t
	}
	return c, nil
}

// Handler 挂载全部路由。
func (c *Console) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", c.pageLogin)
	mux.HandleFunc("POST /login", c.doLogin)
	mux.HandleFunc("POST /logout", c.doLogout)
	mux.HandleFunc("GET /{$}", c.auth(c.pageDashboard))
	mux.HandleFunc("GET /channels", c.auth(c.pageChannels))
	mux.HandleFunc("POST /channels/new", c.auth(c.doChannelNew))
	mux.HandleFunc("POST /channels/toggle", c.auth(c.doChannelToggle))
	mux.HandleFunc("POST /channels/del", c.auth(c.doChannelDel))
	mux.HandleFunc("POST /policy", c.auth(c.doPolicy))
	mux.HandleFunc("GET /grants", c.auth(c.pageGrants))
	mux.HandleFunc("POST /grants/new-group", c.auth(c.doGroupNew))
	mux.HandleFunc("POST /grants/grant", c.auth(c.doGrant))
	mux.HandleFunc("POST /grants/revoke", c.auth(c.doRevoke))
	mux.HandleFunc("POST /grants/member", c.auth(c.doMember))
	mux.HandleFunc("GET /users", c.auth(c.pageUsers))
	mux.HandleFunc("POST /users/new", c.auth(c.doUserNew))
	mux.HandleFunc("POST /users/toggle", c.auth(c.doUserToggle))
	mux.HandleFunc("POST /users/totp", c.auth(c.doUserTOTP))
	mux.HandleFunc("GET /conns", c.auth(c.pageConns))
	mux.HandleFunc("GET /audit", c.auth(c.pageAudit))
	mux.HandleFunc("GET /agent/{cloud}", c.auth(c.pageAgent))
	mux.HandleFunc("POST /agent/{cloud}/package", c.auth(c.doAgentPackage))
	mux.HandleFunc("POST /rebuild/{cloud}", c.auth(c.doRebuild))
	mux.HandleFunc("GET /download", c.auth(c.pageDownload))
	mux.HandleFunc("GET /package/{token}", c.getPackage)
	return mux
}

// ---- 会话 ----

func (c *Console) newSession(user string) (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	c.mu.Lock()
	c.sessions[tok] = &session{user: user, expiresAt: time.Now().Add(sessionTTL)}
	// 顺手清理过期
	for k, s := range c.sessions {
		if time.Now().After(s.expiresAt) {
			delete(c.sessions, k)
		}
	}
	c.mu.Unlock()
	return tok, nil
}

func (c *Console) sessionUser(r *http.Request) (string, bool) {
	ck, err := r.Cookie("zzsess")
	if err != nil {
		return "", false
	}
	c.mu.Lock()
	s, ok := c.sessions[ck.Value]
	valid := ok && time.Now().Before(s.expiresAt)
	c.mu.Unlock()
	if !valid {
		return "", false
	}
	return s.user, true
}

func (c *Console) auth(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := c.sessionUser(r)
		if !ok {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r, user)
	}
}

// ---- 渲染辅助 ----

func (c *Console) render(w http.ResponseWriter, page string, data map[string]any) {
	t, ok := c.tpl[page]
	if !ok {
		http.Error(w, "no page", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout", data); err != nil {
		c.log.Error("render", "page", page, "err", err)
	}
}

func (c *Console) flash(w http.ResponseWriter, msg string) {
	http.SetCookie(w, &http.Cookie{Name: "zzflash", Value: msg, Path: "/", MaxAge: 30})
}

func (c *Console) readFlash(r *http.Request) string {
	ck, err := r.Cookie("zzflash")
	if err != nil {
		return ""
	}
	return ck.Value
}

func formValue(r *http.Request, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(r.FormValue(k)); v != "" {
			return v
		}
	}
	return ""
}

// ---- S1 登录 ----

func (c *Console) pageLogin(w http.ResponseWriter, r *http.Request) {
	c.render(w, "login", map[string]any{"Flash": c.readFlash(r)})
}

func (c *Console) doLogin(w http.ResponseWriter, r *http.Request) {
	user := formValue(r, "user")
	password := formValue(r, "password")
	totpCode := formValue(r, "totp")
	if !c.lim.Allowed(user + "|console") {
		c.flash(w, "尝试过多,已临时锁定")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	u, err := c.st.UserByName(r.Context(), user)
	if err != nil || u == nil || !u.IsAdmin || u.Status != "active" || !authn.VerifyPassword(u.PasswordHash, password) {
		c.lim.Fail(user + "|console")
		_ = c.st.Log(r.Context(), user, "console.login.fail", "console", "")
		c.flash(w, "账号或密码错误")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if u.TOTPSecret != "" && !authn.ValidateTOTP(u.TOTPSecret, totpCode) {
		c.lim.Fail(user + "|console")
		c.flash(w, "动态口令错误")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	c.lim.Success(user + "|console")
	tok, err := c.newSession(user)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	_ = c.st.Log(r.Context(), user, "console.login", "console", "")
	http.SetCookie(w, &http.Cookie{Name: "zzsess", Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (c *Console) doLogout(w http.ResponseWriter, r *http.Request) {
	if ck, err := r.Cookie("zzsess"); err == nil {
		c.mu.Lock()
		delete(c.sessions, ck.Value)
		c.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: "zzsess", Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- S2 总览 ----

func (c *Console) pageDashboard(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	clouds, _ := c.st.ListClouds(ctx)
	agents, _ := c.st.ListAgents(ctx)
	agentByCloud := map[string]store.Agent{}
	for _, a := range agents {
		agentByCloud[a.CloudID] = a
	}
	type cloudRow struct {
		Cloud   store.Cloud
		Agent   *store.Agent
		TunStat string
		Version uint64
	}
	var rows []cloudRow
	for _, cl := range clouds {
		row := cloudRow{Cloud: cl}
		if a, ok := agentByCloud[cl.ID]; ok {
			row.Agent = &a
			row.Version = a.AppliedVersion
		}
		if c.hooks.AgentStatuses != nil {
			row.TunStat = c.hooks.AgentStatuses()[cl.ID]
		}
		rows = append(rows, row)
	}
	channels, _ := c.st.ListChannels(ctx)
	c.render(w, "dashboard", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Rows": rows,
		"TunnelPin": c.sg.TunnelPin().Colons(), "SignPub": c.sg.ConfigPubHex(),
		"Channels": channels,
	})
}

// ---- S4 通道 ----

func (c *Console) pageChannels(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	channels, _ := c.st.ListChannels(ctx)
	clouds, _ := c.st.ListClouds(ctx)
	policies := map[string]store.CloudPolicy{}
	for _, cl := range clouds {
		if p, err := c.st.GetCloudPolicy(ctx, cl.ID); err == nil {
			policies[cl.ID] = p
		}
	}
	c.render(w, "channels", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Channels": channels, "Clouds": clouds, "Policies": policies,
	})
}

func (c *Console) doChannelNew(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloud := formValue(r, "cloud")
	cid := formValue(r, "channel_id")
	name := formValue(r, "name")
	proto := formValue(r, "proto")
	target := formValue(r, "target")
	maxS, _ := strconv.Atoi(formValue(r, "max_sessions"))
	idle, _ := strconv.Atoi(formValue(r, "idle_timeout_s"))
	if proto != "tcp" && proto != "udp" {
		proto = "tcp"
	}
	if maxS <= 0 {
		maxS = 4
	}
	if idle <= 0 {
		idle = 1800
	}
	ch := &store.Channel{ChannelID: cid, CloudID: cloud, Name: name, Proto: proto,
		Target: target, MaxSessions: maxS, IdleTimeoutS: idle, Enabled: true}
	if err := c.st.UpsertChannel(ctx, ch); err != nil {
		c.flash(w, "创建通道失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "channel.add", cid, target)
		c.flash(w, "通道 "+cid+" 已创建(记得 rebuild 下发)")
	}
	http.Redirect(w, r, "/channels", http.StatusSeeOther)
}

func (c *Console) doChannelToggle(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cid := formValue(r, "channel_id")
	ch, err := c.st.GetChannel(ctx, cid)
	if err != nil || ch == nil {
		c.flash(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	ch.Enabled = !ch.Enabled
	if err := c.st.UpsertChannel(ctx, ch); err != nil {
		c.flash(w, "操作失败: "+err.Error())
	} else {
		act := "channel.disable"
		if ch.Enabled {
			act = "channel.enable"
		}
		_ = c.st.Log(ctx, user, act, cid, "")
		c.flash(w, "通道 "+cid+" 已"+map[bool]string{true: "启用", false: "停用"}[ch.Enabled]+"(记得 rebuild 下发)")
	}
	http.Redirect(w, r, "/channels", http.StatusSeeOther)
}

func (c *Console) doChannelDel(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cid := formValue(r, "channel_id")
	if err := c.st.SoftDeleteChannel(ctx, cid); err != nil {
		c.flash(w, "删除失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "channel.delete", cid, "通道名永久占用")
		c.flash(w, "通道 "+cid+" 已软删(名称永久占用)")
	}
	http.Redirect(w, r, "/channels", http.StatusSeeOther)
}

// doPolicy 设置云级 allowed 白名单。
func (c *Console) doPolicy(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloud := formValue(r, "cloud")
	var cidrs []string
	for _, s := range strings.Split(formValue(r, "cidrs"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			cidrs = append(cidrs, s)
		}
	}
	var ports []uint16
	for _, s := range strings.Split(formValue(r, "ports"), ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		if n, err := strconv.ParseUint(s, 10, 16); err == nil {
			ports = append(ports, uint16(n))
		}
	}
	if err := c.st.SetCloudPolicy(ctx, cloud, store.CloudPolicy{AllowedCIDRs: cidrs, AllowedPorts: ports}); err != nil {
		c.flash(w, "保存失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "policy.set", cloud, fmt.Sprintf("cidrs=%v ports=%v", cidrs, ports))
		c.flash(w, "云 "+cloud+" 白名单已保存(记得 rebuild 下发)")
	}
	http.Redirect(w, r, "/channels", http.StatusSeeOther)
}

// ---- S5 授权 ----

type grantRow struct {
	Group   store.Group
	Grants  []string
	Members []string
}

func (c *Console) pageGrants(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	groups, _ := c.st.ListGroups(ctx)
	var rows []grantRow
	for _, g := range groups {
		grants, _ := c.st.GroupGrants(ctx, g.ID)
		members, _ := c.st.GroupMembers(ctx, g.ID)
		rows = append(rows, grantRow{Group: g, Grants: grants, Members: members})
	}
	channels, _ := c.st.ListChannels(ctx)
	users, _ := c.st.ListUsers(ctx)
	c.render(w, "grants", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Rows": rows,
		"Channels": channels, "Users": users,
	})
}

func (c *Console) doGroupNew(w http.ResponseWriter, r *http.Request, user string) {
	name := formValue(r, "name")
	if _, err := c.st.UpsertGroup(r.Context(), name); err != nil {
		c.flash(w, "建组失败: "+err.Error())
	} else {
		_ = c.st.Log(r.Context(), user, "group.add", name, "")
		c.flash(w, "组 "+name+" 已创建")
	}
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

func (c *Console) doGrant(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	group := formValue(r, "group")
	cid := formValue(r, "channel_id")
	gid, err := c.st.UpsertGroup(ctx, group)
	if err != nil {
		c.flash(w, "失败: "+err.Error())
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	ch, err := c.st.GetChannel(ctx, cid)
	if err != nil || ch == nil {
		c.flash(w, "通道不存在: "+cid)
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if err := c.st.Grant(ctx, gid, ch.ID); err != nil {
		c.flash(w, "授权失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "grant.add", group, cid)
		c.flash(w, "组 "+group+" 已授权 "+cid)
	}
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

func (c *Console) doRevoke(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	group := formValue(r, "group")
	cid := formValue(r, "channel_id")
	gid, err := c.st.UpsertGroup(ctx, group)
	if err != nil {
		c.flash(w, "失败: "+err.Error())
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	ch, _ := c.st.GetChannel(ctx, cid)
	if ch == nil {
		c.flash(w, "通道不存在")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if err := c.st.Revoke(ctx, gid, ch.ID); err != nil {
		c.flash(w, "取消失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "grant.revoke", group, cid)
		c.flash(w, "组 "+group+" 已取消 "+cid)
	}
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

func (c *Console) doMember(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	group := formValue(r, "group")
	userName := formValue(r, "user")
	u, err := c.st.UserByName(ctx, userName)
	if err != nil || u == nil {
		c.flash(w, "用户不存在: "+userName)
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	gid, err := c.st.UpsertGroup(ctx, group)
	if err != nil {
		c.flash(w, "失败: "+err.Error())
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if err := c.st.AddUserToGroup(ctx, u.ID, gid); err != nil {
		c.flash(w, "入组失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "group.member", group, userName)
		c.flash(w, userName+" 已入组 "+group)
	}
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

// ---- S6 用户 ----

func (c *Console) pageUsers(w http.ResponseWriter, r *http.Request, user string) {
	users, _ := c.st.ListUsers(r.Context())
	c.render(w, "users", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Users": users,
	})
}

func (c *Console) doUserNew(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	name := formValue(r, "name")
	password := formValue(r, "password")
	if password == "" {
		tok, _, err := authn.NewToken()
		if err != nil {
			c.flash(w, "生成密码失败")
			http.Redirect(w, r, "/users", http.StatusSeeOther)
			return
		}
		password = tok
	}
	hash, err := authn.HashPassword(password)
	if err != nil {
		c.flash(w, "失败: "+err.Error())
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	uid, err := c.st.UpsertUser(ctx, name, hash)
	if err != nil {
		c.flash(w, "建用户失败: "+err.Error())
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	_ = c.st.Log(ctx, user, "user.add", name, "")
	if formValue(r, "is_admin") != "" {
		_ = c.st.SetAdmin(ctx, uid, true)
	}
	c.flash(w, "用户 "+name+" 已创建,初始密码(只显示一次): "+password)
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

func (c *Console) doUserToggle(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	name := formValue(r, "name")
	u, err := c.st.UserByName(ctx, name)
	if err != nil || u == nil {
		c.flash(w, "用户不存在")
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	status := "disabled"
	if u.Status != "active" {
		status = "active"
	}
	if err := c.st.SetUserStatus(ctx, u.ID, status); err != nil {
		c.flash(w, "失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "user.status", name, status)
		c.flash(w, name+" 状态: "+status)
	}
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

func (c *Console) doUserTOTP(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	name := formValue(r, "name")
	u, err := c.st.UserByName(ctx, name)
	if err != nil || u == nil {
		c.flash(w, "用户不存在")
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	if u.TOTPSecret != "" {
		// 清除即视为关闭
		if err := c.st.SetTOTP(ctx, u.ID, ""); err == nil {
			_ = c.st.Log(ctx, user, "user.totp.off", name, "")
			c.flash(w, name+" 的 TOTP 已关闭")
		}
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	secret, err := authn.GenerateTOTP()
	if err != nil {
		c.flash(w, "失败: "+err.Error())
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	if err := c.st.SetTOTP(ctx, u.ID, secret); err != nil {
		c.flash(w, "失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "user.totp.on", name, "")
		c.flash(w, name+" 的 TOTP 密钥(只显示一次,请立即录入验证器): "+secret)
	}
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

// ---- S10/S11 日志 ----

func (c *Console) pageConns(w http.ResponseWriter, r *http.Request, user string) {
	logs, err := c.st.ListConnLogs(r.Context(), 200)
	if err != nil {
		c.flash(w, err.Error())
	}
	c.render(w, "conns", map[string]any{"User": user, "Flash": c.readFlash(r), "Logs": logs})
}

func (c *Console) pageAudit(w http.ResponseWriter, r *http.Request, user string) {
	logs, err := c.st.ListChangeLogs(r.Context(), 200)
	if err != nil {
		c.flash(w, err.Error())
	}
	c.render(w, "audit", map[string]any{"User": user, "Flash": c.readFlash(r), "Logs": logs})
}

// ---- S3 agent 详情 / 安装包 ----

func (c *Console) pageAgent(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloud := r.PathValue("cloud")
	agents, _ := c.st.ListAgents(ctx)
	var ag *store.Agent
	for i := range agents {
		if agents[i].CloudID == cloud {
			ag = &agents[i]
			break
		}
	}
	c.render(w, "agent", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Cloud": cloud, "Agent": ag,
	})
}

func (c *Console) doAgentPackage(w http.ResponseWriter, r *http.Request, user string) {
	cloud := r.PathValue("cloud")
	name := formValue(r, "name")
	if name == "" {
		name = "agent-" + cloud
	}
	listen := formValue(r, "listen")
	if listen == "" {
		listen = "0.0.0.0:443"
	}
	if c.hooks.BuildPackage == nil {
		c.flash(w, "此进程不支持生成安装包")
		http.Redirect(w, r, "/agent/"+cloud, http.StatusSeeOther)
		return
	}
	token, archivePath, manifestSHA, err := c.hooks.BuildPackage(cloud, name, listen)
	if err != nil {
		c.flash(w, "生成失败: "+err.Error())
		http.Redirect(w, r, "/agent/"+cloud, http.StatusSeeOther)
		return
	}
	_ = c.st.Log(r.Context(), user, "agent.package", cloud, filepath.Base(archivePath))
	if c.notify.Enabled() {
		c.notify.Info("package", "为云 "+cloud+" 生成了 agent 安装包(manifest "+manifestSHA[:16]+"…)")
	}
	c.flash(w, "安装包已生成。一次性下载链接(24h 内有效,只显示一次): /package/"+token)
	http.Redirect(w, r, "/agent/"+cloud, http.StatusSeeOther)
}

func (c *Console) doRebuild(w http.ResponseWriter, r *http.Request, user string) {
	cloud := r.PathValue("cloud")
	if c.hooks.Rebuild == nil {
		c.flash(w, "此进程不支持 rebuild")
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	version, err := c.hooks.Rebuild(r.Context(), cloud, user)
	if err != nil {
		c.flash(w, "rebuild 失败: "+err.Error())
	} else {
		c.flash(w, "云 "+cloud+" 配置版本 "+fmt.Sprint(version)+" 已构建并推送")
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---- 下载页 / 一次性包下载 ----

func (c *Console) pageDownload(w http.ResponseWriter, r *http.Request, user string) {
	c.render(w, "download", map[string]any{"User": user, "Flash": c.readFlash(r)})
}

func (c *Console) getPackage(w http.ResponseWriter, r *http.Request) {
	// 一次性 token 下载(不经控制台会话,token 本身就是凭证)
	token := r.PathValue("token")
	path, err := c.st.ConsumePackage(r.Context(), authn.HashToken(token))
	if err != nil || path == "" {
		http.Error(w, "链接无效或已过期", http.StatusNotFound)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "包文件缺失", http.StatusGone)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Disposition", "attachment; filename="+filepath.Base(path))
	io.Copy(w, f)
}

// ---- 格式化辅助 ----

func fmtDuration(ts int64) string {
	if ts == 0 {
		return "-"
	}
	return time.Unix(ts, 0).Format("01-02 15:04:05")
}

func fmtBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
