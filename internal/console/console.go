//go:build !agent && !client

// Package console:ZZ 控制台(SSR,单二进制内嵌模板)。页面编号同 ui/prototype.html:
// S1 登录、S2 总览(云+agent 状态)、S3 通道列表、S4 新增/编辑通道(预检三分支)、
// S5 通道详情(会话/配置验签/留痕)、S6 删除、S7 授权组、S8 连接日志与操作留痕、
// S9 agent 详情与四层防护(生成安装包)、S10 下载、S11 云登记表、另有用户管理页。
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
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"zz/internal/authn"
	"zz/internal/notify"
	"zz/internal/policy"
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
	lastSeen  time.Time
}

const (
	sessionTTL = 12 * time.Hour
	// idleTTL:PROJECT 约定「控制台 15 分钟无操作锁屏」,超时后需重新登录。
	idleTTL = 15 * time.Minute
)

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
		"fmtSecs":  func(secs int64) string { return fmt.Sprintf("%dm%02ds", secs/60, secs%60) },
	}
	c.tpl = make(map[string]*template.Template)
	for _, page := range []string{"login", "dashboard", "channels", "channeledit", "channeldetail", "clouds", "grants", "users", "conns", "audit", "agent", "download"} {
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
	mux.HandleFunc("GET /channels/edit", c.auth(c.pageChannelEdit))
	mux.HandleFunc("POST /channels/edit", c.auth(c.doChannelEdit))
	mux.HandleFunc("GET /channel/{cid}", c.auth(c.pageChannelDetail))
	mux.HandleFunc("POST /channels/toggle", c.auth(c.doChannelToggle))
	mux.HandleFunc("POST /channels/del", c.auth(c.doChannelDel))
	mux.HandleFunc("POST /policy", c.auth(c.doPolicy))
	mux.HandleFunc("GET /clouds", c.auth(c.pageClouds))
	mux.HandleFunc("POST /clouds/new", c.auth(c.doCloudNew))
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
	c.sessions[tok] = &session{user: user, expiresAt: time.Now().Add(sessionTTL), lastSeen: time.Now()}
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
	now := time.Now()
	valid := ok && now.Before(s.expiresAt) && now.Sub(s.lastSeen) < idleTTL
	if valid {
		s.lastSeen = now
	} else if ok {
		delete(c.sessions, ck.Value) // 绝对过期或空闲超时,立即作废
	}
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
		if c.log != nil {
			c.log.Error("render", "page", page, "err", err)
		} else {
			fmt.Printf("console render %s: %v\n", page, err)
		}
	}
}

func (c *Console) flash(w http.ResponseWriter, msg string) {
	// cookie value 只允许 ASCII,Go 会把中文等非 ASCII 字节整个剥掉导致消息残缺;
	// 写入前 QueryEscape,读回时还原。
	http.SetCookie(w, &http.Cookie{Name: "zzflash", Value: url.QueryEscape(msg), Path: "/", MaxAge: 30})
}

func (c *Console) readFlash(r *http.Request) string {
	ck, err := r.Cookie("zzflash")
	if err != nil {
		return ""
	}
	if v, err := url.QueryUnescape(ck.Value); err == nil {
		return v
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
	channels, _ := c.st.ListChannelsAll(ctx)
	if cid == "" {
		cid = nextChannelID(channels, cloud) // 建议由系统分配,不手填;含已删通道,避免分配出被软删占用的 ID
	}
	if msg := channelPrefixErr(cloud, cid, name); msg != "" {
		c.flash(w, msg)
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	// S4 预检三分支:已放行保存 / 一键提升后保存 / 超出 cap 只能上机改
	notes, deny := c.precheckTarget(ctx, cloud, target, formValue(r, "elevate") != "")
	if deny != "" {
		c.flash(w, deny)
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	ch := &store.Channel{ChannelID: cid, CloudID: cloud, Name: name, Proto: proto,
		Target: target, MaxSessions: maxS, IdleTimeoutS: idle, Enabled: true}
	if err := c.st.UpsertChannel(ctx, ch); err != nil {
		c.flash(w, "创建通道失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "channel.add", cid, target)
		msgs := append([]string{"通道 " + cid + " 已创建(记得 rebuild 下发)"}, notes...)
		c.flash(w, strings.Join(msgs, "\n"))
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

// ---- S11 云登记表 ----

var cloudIDRe = regexp.MustCompile(`^[a-z][a-z0-9]{0,7}$`)

func (c *Console) pageClouds(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	clouds, _ := c.st.ListClouds(ctx)
	agents, _ := c.st.ListAgents(ctx)
	agentByCloud := map[string]store.Agent{}
	for _, a := range agents {
		agentByCloud[a.CloudID] = a
	}
	channels, _ := c.st.ListChannels(ctx)
	chCount := map[string]int{}
	for _, ch := range channels {
		if ch.Enabled {
			chCount[ch.CloudID]++
		}
	}
	c.render(w, "clouds", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Clouds": clouds,
		"AgentByCloud": agentByCloud, "ChCount": chCount,
	})
}

func (c *Console) doCloudNew(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "id")
	display := formValue(r, "display")
	capRaw := formValue(r, "cap")
	if !cloudIDRe.MatchString(id) {
		c.flash(w, "云标识必须小写字母开头、1-8 位字母数字(如 a、b、c1)")
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	// 拦截重复登记:否则同 id 再登记会静默覆盖已有显示名与 cap 网段。
	if clouds, cerr := c.st.ListClouds(ctx); cerr == nil {
		for _, cl := range clouds {
			if cl.ID == id {
				c.flash(w, "云 "+id+" 已登记,拒绝重复登记(重复会覆盖显示名与 cap);如需变更请先用 CLI 确认影响")
				http.Redirect(w, r, "/clouds", http.StatusSeeOther)
				return
			}
		}
	}
	if display == "" {
		display = id
	}
	var caps []string
	for _, s := range strings.Split(capRaw, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(s); err != nil {
			c.flash(w, "cap 网段不是合法 CIDR: "+s)
			http.Redirect(w, r, "/clouds", http.StatusSeeOther)
			return
		}
		caps = append(caps, s)
	}
	if len(caps) == 0 {
		c.flash(w, "请填本云 VPC 网段 cap(如 192.168.0.0/16);allowed 白名单只能是它的子集")
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	if err := c.st.UpsertCloud(ctx, id, display); err != nil {
		c.flash(w, "登记失败: "+err.Error())
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	if err := c.st.SetCloudCap(ctx, id, caps); err != nil {
		c.flash(w, "写 cap 失败: "+err.Error())
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	_ = c.st.Log(ctx, user, "cloud.add", id, fmt.Sprintf("display=%q cap=%v", display, caps))
	c.flash(w, "云 "+id+"("+display+")已登记。下一步:到该云页面生成安装包,装机后自动上线;通道名前缀 "+id+"-、channel_id 前缀 ch-"+id+"-")
	http.Redirect(w, r, "/clouds", http.StatusSeeOther)
}

// ---- S4 预检(三分支)与编辑 ----

// channelPrefixErr 校验通道名前缀 = 云标识、channel_id 前缀 = ch-<cloud>-(PROJECT 校验规则)。
func channelPrefixErr(cloudID, cid, name string) string {
	if !strings.HasPrefix(cid, "ch-"+cloudID+"-") {
		return fmt.Sprintf("channel_id 必须以 ch-%s- 开头(留空可自动分配)", cloudID)
	}
	if !strings.HasPrefix(name, cloudID+"-") {
		return fmt.Sprintf("通道名必须以云标识 %s- 为前缀,且全局唯一(跨云同名是连错事故的根源)", cloudID)
	}
	return ""
}

// nextChannelID 为某云分配下一个 ch-<cloud>-NN。
func nextChannelID(channels []store.Channel, cloudID string) string {
	max := 0
	for _, ch := range channels {
		if ch.CloudID != cloudID {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(ch.ChannelID, "ch-"+cloudID+"-%d", &n); err == nil && n > max {
			max = n
		}
	}
	return fmt.Sprintf("ch-%s-%02d", cloudID, max+1)
}

// precheckTarget 落实 S4 预检三分支:
// ① 已放行 → 直接保存
// ② 端口不在 allowed_ports / IP 不在 allowed_cidrs 但在 cap 内 → 勾选「一键提升」后保存
// ③ IP 超出云登记表 cap → 只能上机改(zz agent cap set),拒绝
// 域名 target 跳过 IP 检查(agent 拨号时校验解析 IP)。返回 (提示列表, 拒绝原因)。
func (c *Console) precheckTarget(ctx context.Context, cloudID, target string, elevate bool) (notes []string, deny string) {
	host, port, err := policy.ParseTarget(target)
	if err != nil {
		return nil, "target 格式不对(应为 host:port): " + err.Error()
	}
	var cloud *store.Cloud
	clouds, _ := c.st.ListClouds(ctx)
	for i := range clouds {
		if clouds[i].ID == cloudID {
			cloud = &clouds[i]
			break
		}
	}
	if cloud == nil {
		return nil, "所属云不存在(先在云登记表登记)"
	}
	pol, _ := c.st.GetCloudPolicy(ctx, cloudID)
	allowed, _ := policy.New(pol.AllowedCIDRs, pol.AllowedPorts)
	capSet, _ := policy.New(cloud.CapCIDRs, nil)

	if ip := net.ParseIP(host); ip != nil {
		if !capSet.Empty() && !capSet.ContainsIP(ip) {
			return nil, fmt.Sprintf("target IP %s 超出云 %s 的 cap 网段 %v:cap 只能在 agent 机器上改(zz agent cap set),控制台无法提升", host, cloudID, cloud.CapCIDRs)
		}
		if !allowed.ContainsIP(ip) {
			if !elevate {
				return nil, fmt.Sprintf("target IP %s 不在 allowed_cidrs 内:勾选「一键提升白名单」将把 %s/32 加入该云白名单后保存", host, host)
			}
			pol.AllowedCIDRs = append(pol.AllowedCIDRs, host+"/32")
			notes = append(notes, "已把 "+host+"/32 加入 allowed_cidrs(记得 rebuild 下发)")
		}
	}
	if !allowed.ContainsPort(port) {
		if !elevate {
			return nil, fmt.Sprintf("端口 %d 不在 allowed_ports 内:勾选「一键提升白名单」将把端口加入该云白名单后保存", port)
		}
		pol.AllowedPorts = append(pol.AllowedPorts, port)
		notes = append(notes, fmt.Sprintf("已把端口 %d 加入 allowed_ports(新后端还需在安全组出方向逐条放行该 IP:端口)", port))
	}
	if len(notes) > 0 {
		if err := c.st.SetCloudPolicy(ctx, cloudID, pol); err != nil {
			return nil, "提升白名单失败: " + err.Error()
		}
		_ = c.st.Log(ctx, "console", "policy.elevate", cloudID, strings.Join(notes, ";"))
	}
	return notes, ""
}

func (c *Console) pageChannelEdit(w http.ResponseWriter, r *http.Request, user string) {
	ch, err := c.st.GetChannel(r.Context(), r.URL.Query().Get("cid"))
	if err != nil || ch == nil {
		c.flash(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	c.render(w, "channeledit", map[string]any{"User": user, "Flash": c.readFlash(r), "Ch": ch})
}

func (c *Console) doChannelEdit(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cid := formValue(r, "channel_id")
	ch, err := c.st.GetChannel(ctx, cid)
	if err != nil || ch == nil {
		c.flash(w, "通道不存在: "+cid)
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	name := formValue(r, "name")
	target := formValue(r, "target")
	maxS, _ := strconv.Atoi(formValue(r, "max_sessions"))
	idle, _ := strconv.Atoi(formValue(r, "idle_timeout_s"))
	if maxS <= 0 {
		maxS = ch.MaxSessions
	}
	if idle <= 0 {
		idle = ch.IdleTimeoutS
	}
	if msg := channelPrefixErr(ch.CloudID, cid, name); msg != "" {
		c.flash(w, msg)
		http.Redirect(w, r, "/channels/edit?cid="+url.QueryEscape(cid), http.StatusSeeOther)
		return
	}
	var msgs []string
	if target != ch.Target {
		notes, deny := c.precheckTarget(ctx, ch.CloudID, target, formValue(r, "elevate") != "")
		if deny != "" {
			c.flash(w, deny)
			http.Redirect(w, r, "/channels/edit?cid="+url.QueryEscape(cid), http.StatusSeeOther)
			return
		}
		msgs = append(msgs, notes...)
		msgs = append(msgs, "target 已改:新连接将指向新目标,存量连接不受影响;记得 rebuild 下发")
	}
	ch.Name, ch.Target, ch.MaxSessions, ch.IdleTimeoutS = name, target, maxS, idle
	if err := c.st.UpsertChannel(ctx, ch); err != nil {
		c.flash(w, "保存失败: "+err.Error())
	} else {
		detail := fmt.Sprintf("target=%s max=%d idle=%ds", target, maxS, idle)
		_ = c.st.Log(ctx, user, "channel.edit", cid, detail)
		msgs = append(msgs, "通道 "+cid+" 已保存(记得 rebuild 下发)")
		c.flash(w, strings.Join(msgs, "\n"))
	}
	http.Redirect(w, r, "/channels", http.StatusSeeOther)
}

// ---- S5 通道详情 ----

func (c *Console) pageChannelDetail(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cid := r.PathValue("cid")
	ch, err := c.st.GetChannel(ctx, cid)
	if err != nil || ch == nil {
		c.flash(w, "通道不存在: "+cid)
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	var cloud *store.Cloud
	clouds, _ := c.st.ListClouds(ctx)
	for i := range clouds {
		if clouds[i].ID == ch.CloudID {
			cloud = &clouds[i]
			break
		}
	}
	var agent *store.Agent
	agents, _ := c.st.ListAgents(ctx)
	for i := range agents {
		if agents[i].CloudID == ch.CloudID {
			agent = &agents[i]
			break
		}
	}
	// 期望版本 = 最新已保存的签名配置;实际 = agent 已应用(验签通过并回 ACK)的版本
	_, _, expVer, expSha, _ := c.st.LatestConfig(ctx, ch.CloudID)
	conns, _ := c.st.ListConnLogsByChannel(ctx, cid, 50)
	changes, _ := c.st.ListChangeLogsByTarget(ctx, cid, 50)
	synced := agent != nil && agent.AppliedVersion == expVer && expVer > 0
	var syncNote string
	switch {
	case agent == nil && expVer == 0:
		syncNote = "尚无已签名配置(先 rebuild)"
	case agent == nil:
		syncNote = "未同步:尚无 agent 接入(装机后自动拉取)"
	case expVer == 0:
		syncNote = "尚无已签名配置(先 rebuild)"
	case synced:
		syncNote = "已同步"
	default:
		syncNote = fmt.Sprintf("未同步:期望 v%d > 实际 v%d(等 agent ACK 或先 rebuild 推送)", expVer, agent.AppliedVersion)
	}
	c.render(w, "channeldetail", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Ch": ch, "Cloud": cloud,
		"Agent": agent, "ExpVer": expVer, "ExpSha": expSha, "Synced": synced, "SyncNote": syncNote,
		"Conns": conns, "Changes": changes,
	})
}

// doPolicy 设置云级 allowed 白名单(allowed ⊆ 云登记表 cap,S4 提升入口)。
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
	// allowed ⊆ cap(登记表网段;agent 侧落盘时还会再校验本地 cap)
	var cloudRow *store.Cloud
	clouds, _ := c.st.ListClouds(ctx)
	for i := range clouds {
		if clouds[i].ID == cloud {
			cloudRow = &clouds[i]
			break
		}
	}
	if cloudRow == nil {
		c.flash(w, "云不存在: "+cloud)
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	// 防误清空:非空白名单被空表单静默清空是数据丢失事故,必须显式勾选「确认清空」。
	if len(cidrs) == 0 && len(ports) == 0 && formValue(r, "confirm_clear") == "" {
		if cur, err := c.st.GetCloudPolicy(ctx, cloud); err == nil && (len(cur.AllowedCIDRs) > 0 || len(cur.AllowedPorts) > 0) {
			c.flash(w, "检测到空提交且当前白名单非空:为防误清空未保存;确认要清空请勾选「确认清空」后再保存")
			http.Redirect(w, r, "/channels", http.StatusSeeOther)
			return
		}
	}
	if capSet, err := policy.New(cloudRow.CapCIDRs, nil); err == nil && !capSet.Empty() {
		if allowed, err := policy.New(cidrs, ports); err == nil && !policy.CIDRSubset(allowed, capSet) {
			c.flash(w, "allowed_cidrs 超出云 "+cloud+" 的 cap 网段 "+strings.Join(cloudRow.CapCIDRs, ",")+":allowed 只能是 cap 的子集(cap 只能上机改)")
			http.Redirect(w, r, "/channels", http.StatusSeeOther)
			return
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
	clouds, _ := c.st.ListClouds(ctx)
	var ag *store.Agent
	for i := range agents {
		if agents[i].CloudID == cloud {
			ag = &agents[i]
			break
		}
	}
	c.render(w, "agent", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Cloud": cloud, "Agent": ag,
		"Clouds": clouds,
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
