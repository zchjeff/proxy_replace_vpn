//go:build !agent && !client

// Package console:控制台 SSR(仅管理员,TOTP 强制,15 分钟空闲锁)。
package console

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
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
var templatesFS embed.FS

const (
	sessionTTL = 12 * time.Hour
	idleTTL    = 15 * time.Minute
)

// InstallRequest 是控制台发起的一次 SSH 装机请求。
// 密码/私钥只存在于本次请求内存,不落库、不写日志。
type InstallRequest struct {
	Host, User string
	Port       int
	Password   string
	PrivateKey string
	Passphrase string
	HostKey    string // 可选:OpenSSH SHA256 指纹;留空则不校验(仅建议在云内网使用)
	Dir        string // 远端临时目录
}

// InstallStep 是 SSH 装机的一步结果。
type InstallStep struct {
	Label  string
	Detail string
	OK     bool
}

// Hooks 是控制台对服务端的回调。
type Hooks struct {
	// Rebuild 重建并推送某云配置(server.RebuildConfig)。
	Rebuild func(ctx context.Context, cloudID, actor string) (uint64, error)
	// BuildPackage 生成 agent 安装包,返回 (token, archivePath, manifestSHA, err)。
	BuildPackage func(cloudID, name, listen, endpoint string, cidrs []string, ports []uint16) (string, string, string, error)
	// AgentStatuses 返回各云隧道的在线状态(transport 等)。
	AgentStatuses func() map[string]string
	// AgentStop 云清理时停该云隧道与探测循环(server.tunnels.Stop;可为 nil)。
	AgentStop func(cloudID string)
	// LiveSessions 返回当前正在中继的会话(可为 nil)。
	LiveSessions func() []LiveSession
	// KickSession 断开一条会话(可为 nil)。
	KickSession func(id uint64) bool
	// KickChannel 断开某通道的全部会话(可为 nil)。
	KickChannel func(channelID, reason string) int
	// KickUserChannel 断开某用户在某通道上的会话(撤授权时用;可为 nil)。
	KickUserChannel func(userID int64, channelID, reason string) int
	// KickUser 断开某用户的全部会话(禁用账号时用;可为 nil)。
	KickUser func(userID int64, reason string) int
	// SSHInstall 把已生成的安装包上传到云主机并执行 install.sh(可为 nil)。
	SSHInstall func(req InstallRequest, archive string) ([]InstallStep, error)
}

// LiveSession 是控制台展示的一条实时会话。
type LiveSession struct {
	ID        uint64
	User      string
	ChannelID string
	CloudID   string
	StartedAt time.Time
	Rx, Tx    int64
}

// Console 是控制台 HTTP 服务。
type Console struct {
	st       *store.Store
	sg       *signer.Signer
	hooks    Hooks
	notify   *notify.Notifier
	log      *slog.Logger
	lim      *authn.Limiter
	pkgDir   string
	mu       sync.Mutex
	sessions map[string]*session
	tpl      map[string]*template.Template
}

type session struct {
	user          string
	expiresAt     time.Time
	lastSeen      time.Time
	totpOK        bool
	pendingSecret string // 首次绑定 TOTP 时本会话的临时密钥
}

// New 构造控制台并解析模板。
func New(st *store.Store, sg *signer.Signer, hooks Hooks, nf *notify.Notifier, pkgDir string, logger *slog.Logger) (*Console, error) {
	if logger == nil {
		logger = slog.Default()
	}
	c := &Console{
		st: st, sg: sg, hooks: hooks, notify: nf, log: logger,
		lim: authn.NewLimiter(), pkgDir: pkgDir,
		sessions: make(map[string]*session),
		tpl:      make(map[string]*template.Template),
	}
	funcs := template.FuncMap{
		"fmtTime":  fmtTime,
		"fmtDur":   fmtDuration,
		"fmtBytes": fmtBytes,
		"fmtSecs":  fmtSecs,
		"add":      func(a, b int) int { return a + b },
		"join":     func(v []string, sep string) string { return strings.Join(v, sep) },
		"has": func(v []string, s string) bool {
			for _, x := range v {
				if x == s {
					return true
				}
			}
			return false
		},
		"pct": func(a, b int) int {
			if b == 0 {
				return 0
			}
			return a * 100 / b
		},
	}
	pages := []string{"login", "totp", "dashboard", "channels", "channelform", "channeldetail",
		"channeldelete", "clouds", "grants", "users", "useredit", "conns", "agent", "agentinstall", "download"}
	for _, page := range pages {
		t, err := template.New("layout").Funcs(funcs).ParseFS(templatesFS,
			"templates/layout.html", "templates/"+page+".html")
		if err != nil {
			return nil, fmt.Errorf("console: parse template %s: %w", page, err)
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
	mux.HandleFunc("GET /totp/setup", c.pageTOTPSetup)
	mux.HandleFunc("POST /totp/setup", c.doTOTPSetup)
	mux.HandleFunc("GET /totp/verify", c.pageTOTPVerify)
	mux.HandleFunc("POST /totp/verify", c.doTOTPVerify)

	mux.HandleFunc("GET /{$}", c.auth(c.pageDashboard))
	mux.HandleFunc("GET /channels", c.auth(c.pageChannels))
	mux.HandleFunc("GET /channels/new", c.auth(c.pageChannelNew))
	mux.HandleFunc("POST /channels/new", c.auth(c.doChannelNew))
	mux.HandleFunc("GET /channels/edit", c.auth(c.pageChannelEdit))
	mux.HandleFunc("POST /channels/edit", c.auth(c.doChannelEdit))
	mux.HandleFunc("GET /channel/{cid}", c.auth(c.pageChannelDetail))
	mux.HandleFunc("POST /channels/toggle", c.auth(c.doChannelToggle))
	mux.HandleFunc("POST /channels/disconnect", c.auth(c.doDisconnect))
	mux.HandleFunc("GET /channels/delete/{cid}", c.auth(c.pageChannelDelete))
	mux.HandleFunc("POST /channels/delete/{cid}", c.auth(c.doChannelDelete))
	mux.HandleFunc("POST /channels/del", c.auth(c.doChannelDel))
	mux.HandleFunc("POST /policy", c.auth(c.doPolicy))

	mux.HandleFunc("GET /clouds", c.auth(c.pageClouds))
	mux.HandleFunc("POST /clouds/new", c.auth(c.doCloudNew))
	mux.HandleFunc("POST /clouds/meta", c.auth(c.doCloudMeta))
	mux.HandleFunc("POST /clouds/del", c.auth(c.doCloudDel))

	mux.HandleFunc("GET /grants", c.auth(c.pageGrants))
	mux.HandleFunc("POST /grants/matrix", c.auth(c.doGrantMatrix))
	mux.HandleFunc("POST /grants/new-group", c.auth(c.doGroupNew))
	mux.HandleFunc("POST /grants/grant", c.auth(c.doGrant))
	mux.HandleFunc("POST /grants/revoke", c.auth(c.doRevoke))
	mux.HandleFunc("POST /grants/member", c.auth(c.doMember))

	mux.HandleFunc("GET /users", c.auth(c.pageUsers))
	mux.HandleFunc("GET /users/edit", c.auth(c.pageUserEdit))
	mux.HandleFunc("POST /users/new", c.auth(c.doUserNew))
	mux.HandleFunc("POST /users/toggle", c.auth(c.doUserToggle))
	mux.HandleFunc("POST /users/totp", c.auth(c.doUserTOTP))
	mux.HandleFunc("POST /users/unlock", c.auth(c.doUserUnlock))
	mux.HandleFunc("POST /users/groups", c.auth(c.doUserGroups))
	mux.HandleFunc("POST /users/grants", c.auth(c.doUserGrants))
	mux.HandleFunc("POST /users/cert/revoke", c.auth(c.doUserCertRevoke))

	mux.HandleFunc("GET /conns", c.auth(c.pageConns))
	mux.HandleFunc("GET /audit", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/conns?tab=audit", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /export/conns.csv", c.auth(c.exportConns))
	mux.HandleFunc("POST /alerts/resolve", c.auth(c.doAlertResolve))

	mux.HandleFunc("GET /agent/{cloud}", c.auth(c.pageAgent))
	mux.HandleFunc("GET /agent/{cloud}/install", c.auth(c.pageAgentInstall))
	mux.HandleFunc("POST /agent/{cloud}/install", c.auth(c.doAgentInstall))
	mux.HandleFunc("POST /agent/{cloud}/package", c.auth(c.doAgentPackage))
	mux.HandleFunc("POST /rebuild/{cloud}", c.auth(c.doRebuild))
	mux.HandleFunc("GET /download", c.auth(c.pageDownload))
	mux.HandleFunc("GET /package/{token}", c.getPackage)
	return mux
}

// ---- 会话 ----

func (c *Console) newSession(user string, totpOK bool) (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	c.mu.Lock()
	c.sessions[tok] = &session{user: user, expiresAt: time.Now().Add(sessionTTL), lastSeen: time.Now(), totpOK: totpOK}
	for k, s := range c.sessions {
		if time.Now().After(s.expiresAt) {
			delete(c.sessions, k)
		}
	}
	c.mu.Unlock()
	return tok, nil
}

// current 返回请求对应的会话;过期或空闲 15 分钟即失效。
func (c *Console) current(r *http.Request) (*session, string, bool) {
	ck, err := r.Cookie("zzsess")
	if err != nil || ck.Value == "" {
		return nil, "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[ck.Value]
	if s == nil {
		return nil, "", false
	}
	now := time.Now()
	if now.After(s.expiresAt) || now.Sub(s.lastSeen) > idleTTL {
		delete(c.sessions, ck.Value)
		return nil, "", false
	}
	s.lastSeen = now
	return s, s.user, true
}

// sessionUser 兼容旧调用:已通过 TOTP 的会话才算登录。
func (c *Console) sessionUser(r *http.Request) (string, bool) {
	s, u, ok := c.current(r)
	if !ok || !s.totpOK {
		return "", false
	}
	return u, true
}

func (c *Console) auth(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, user, ok := c.current(r)
		if !ok {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if !s.totpOK {
			u, _ := c.st.UserByName(r.Context(), user)
			if u == nil || u.TOTPSecret == "" {
				http.Redirect(w, r, "/totp/setup", http.StatusSeeOther)
			} else {
				http.Redirect(w, r, "/totp/verify", http.StatusSeeOther)
			}
			return
		}
		next(w, r, user)
	}
}

func (c *Console) render(w http.ResponseWriter, page string, data map[string]any) {
	t, ok := c.tpl[page]
	if !ok {
		http.Error(w, "console: unknown page "+page, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", data); err != nil {
		c.log.Error("render", "page", page, "err", err)
		http.Error(w, "console: render "+page+": "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func (c *Console) flash(w http.ResponseWriter, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name: "zzflash", Value: url.QueryEscape(msg), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func (c *Console) readFlash(r *http.Request) string {
	ck, err := r.Cookie("zzflash")
	if err != nil {
		return ""
	}
	msg, _ := url.QueryUnescape(ck.Value)
	return msg
}

func formValue(r *http.Request, key string) string {
	return strings.TrimSpace(r.FormValue(key))
}

// ---- 登录 / TOTP ----

func (c *Console) pageLogin(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := c.current(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	c.render(w, "login", map[string]any{"Flash": c.readFlash(r)})
}

func (c *Console) doLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name, password := formValue(r, "user"), r.FormValue("password")
	u, err := authn.PasswordLogin(ctx, c.st, c.lim, name, password)
	switch {
	case err == authn.ErrLocked:
		c.flash(w, "登录失败次数过多,已锁定 10 分钟")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case err != nil:
		c.flash(w, "登录失败: "+err.Error())
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case u == nil:
		c.flash(w, "账号或密码错误")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case !u.IsAdmin:
		c.flash(w, "控制台仅限管理员账号;员工请使用 ZZ 客户端")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	_ = c.st.SetUserLastLogin(ctx, u.ID)
	_ = c.st.Log(ctx, u.Name, "console.login", "console", "")
	code := formValue(r, "totp")
	switch {
	case u.TOTPSecret == "":
		tok, _ := c.newSession(u.Name, false)
		c.setSessionCookie(w, tok)
		http.Redirect(w, r, "/totp/setup", http.StatusSeeOther)
	case authn.ValidateTOTP(u.TOTPSecret, code):
		tok, _ := c.newSession(u.Name, true)
		c.setSessionCookie(w, tok)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	default:
		tok, _ := c.newSession(u.Name, false)
		c.setSessionCookie(w, tok)
		if code != "" {
			c.flash(w, "动态码错误")
		}
		http.Redirect(w, r, "/totp/verify", http.StatusSeeOther)
	}
}

func (c *Console) setSessionCookie(w http.ResponseWriter, tok string) {
	if tok == "" {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: "zzsess", Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func (c *Console) doLogout(w http.ResponseWriter, r *http.Request) {
	if ck, err := r.Cookie("zzsess"); err == nil {
		c.mu.Lock()
		delete(c.sessions, ck.Value)
		c.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: "zzsess", Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (c *Console) pageTOTPSetup(w http.ResponseWriter, r *http.Request) {
	s, user, ok := c.current(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	u, _ := c.st.UserByName(r.Context(), user)
	if u == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if u.TOTPSecret != "" {
		http.Redirect(w, r, "/totp/verify", http.StatusSeeOther)
		return
	}
	if s.pendingSecret == "" {
		secret, err := authn.GenerateTOTP()
		if err != nil {
			http.Error(w, "生成 TOTP 失败", http.StatusInternalServerError)
			return
		}
		c.mu.Lock()
		s.pendingSecret = secret
		c.mu.Unlock()
	}
	c.mu.Lock()
	secret := s.pendingSecret
	c.mu.Unlock()
	c.render(w, "totp", map[string]any{
		"User": user, "Mode": "setup", "Secret": secret,
		"Otpauth": "otpauth://totp/zz:" + user + "?secret=" + secret + "&issuer=zz",
		"Flash":   c.readFlash(r),
	})
}

func (c *Console) doTOTPSetup(w http.ResponseWriter, r *http.Request) {
	s, user, ok := c.current(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	c.mu.Lock()
	secret := s.pendingSecret
	c.mu.Unlock()
	if secret == "" || !authn.ValidateTOTP(secret, formValue(r, "code")) {
		c.flash(w, "动态码不正确,请用认证器 App 重新输入")
		http.Redirect(w, r, "/totp/setup", http.StatusSeeOther)
		return
	}
	u, _ := c.st.UserByName(r.Context(), user)
	if u == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err := c.st.SetTOTP(r.Context(), u.ID, secret); err != nil {
		c.flash(w, "保存 TOTP 失败: "+err.Error())
		http.Redirect(w, r, "/totp/setup", http.StatusSeeOther)
		return
	}
	c.mu.Lock()
	s.totpOK = true
	s.pendingSecret = ""
	c.mu.Unlock()
	_ = c.st.Log(r.Context(), user, "console.totp.setup", "console", "")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (c *Console) pageTOTPVerify(w http.ResponseWriter, r *http.Request) {
	_, user, ok := c.current(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	u, _ := c.st.UserByName(r.Context(), user)
	if u == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if u.TOTPSecret == "" {
		http.Redirect(w, r, "/totp/setup", http.StatusSeeOther)
		return
	}
	c.render(w, "totp", map[string]any{"User": user, "Mode": "verify", "Flash": c.readFlash(r)})
}

func (c *Console) doTOTPVerify(w http.ResponseWriter, r *http.Request) {
	s, user, ok := c.current(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	u, _ := c.st.UserByName(r.Context(), user)
	if u == nil || u.TOTPSecret == "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if !authn.ValidateTOTP(u.TOTPSecret, formValue(r, "code")) {
		c.flash(w, "动态码不正确")
		http.Redirect(w, r, "/totp/verify", http.StatusSeeOther)
		return
	}
	c.mu.Lock()
	s.totpOK = true
	c.mu.Unlock()
	_ = c.st.Log(r.Context(), user, "console.totp.verify", "console", "")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// elevationOK 校验提权白名单所需的 TOTP。
func (c *Console) elevationOK(r *http.Request, user string) bool {
	u, _ := c.st.UserByName(r.Context(), user)
	if u == nil || u.TOTPSecret == "" {
		return false
	}
	return authn.ValidateTOTP(u.TOTPSecret, formValue(r, "totp"))
}

// ---- 通用辅助 ----

var cloudIDRe = regexp.MustCompile(`^[a-z][a-z0-9]{0,7}$`)

func cloudAgentID(cloudID string) string { return "zz-" + cloudID + "-01" }

// channelPrefixErr 校验通道名前缀 = 云标识、channel_id 前缀 = ch-<cloud>-。
func channelPrefixErr(cloudID, cid, name string) string {
	if !strings.HasPrefix(cid, "ch-"+cloudID+"-") {
		return fmt.Sprintf("channel_id 必须以 ch-%s- 开头(留空可自动分配)", cloudID)
	}
	if !strings.HasPrefix(name, cloudID+"-") {
		return fmt.Sprintf("通道名必须以云标识 %s- 为前缀,且全局唯一(跨云同名是连错事故的根源)", cloudID)
	}
	return ""
}

// nextChannelID 为某云分配下一个 ch-<cloud>-NN(含已软删编号,永久不复用)。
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
// ② 端口/ IP 不在 allowed 但在 cap 内 → 勾选「一键提升」+ TOTP 后保存
// ③ IP 超出云登记表 cap → 只能上机改(zz agent cap set),拒绝
func (c *Console) precheckTarget(ctx context.Context, actor, cloudID, target string, elevate bool) (notes []string, deny string) {
	host, port, err := policy.ParseTarget(target)
	if err != nil {
		return nil, "target 格式不对(应为 host:port): " + err.Error()
	}
	clouds, _ := c.st.ListClouds(ctx)
	var cloud *store.Cloud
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
				return nil, fmt.Sprintf("target IP %s 不在 allowed_cidrs 内:勾选「一键提升白名单」并输入 TOTP 后将把 %s/32 加入该云白名单", host, host)
			}
			pol.AllowedCIDRs = append(pol.AllowedCIDRs, host+"/32")
			notes = append(notes, "已把 "+host+"/32 加入 allowed_cidrs")
		}
	}
	if !allowed.ContainsPort(port) {
		if !elevate {
			return nil, fmt.Sprintf("端口 %d 不在 allowed_ports 内:勾选「一键提升白名单」并输入 TOTP 后将把端口加入该云白名单", port)
		}
		pol.AllowedPorts = append(pol.AllowedPorts, port)
		notes = append(notes, fmt.Sprintf("已把端口 %d 加入 allowed_ports(新后端还需在安全组出方向放行该 IP:端口)", port))
	}
	if len(notes) > 0 {
		if err := c.st.SetCloudPolicy(ctx, cloudID, pol); err != nil {
			return nil, "提升白名单失败: " + err.Error()
		}
		_ = c.st.Log(ctx, actor, "policy.elevate", cloudID, strings.Join(notes, ";"))
	}
	return notes, ""
}

// fmtTime 支持 int64 秒 / time.Time。
func fmtTime(v any) string {
	switch t := v.(type) {
	case time.Time:
		if t.IsZero() {
			return "-"
		}
		return t.Local().Format("01-02 15:04:05")
	case int64:
		if t <= 0 {
			return "-"
		}
		return time.Unix(t, 0).Local().Format("01-02 15:04:05")
	case int:
		return fmtTime(int64(t))
	default:
		return "-"
	}
}

func fmtDuration(ts int64) string { return fmtTime(ts) }

func fmtSecs(v int) string {
	if v <= 0 {
		return "-"
	}
	if v%3600 == 0 {
		return fmt.Sprintf("%dh", v/3600)
	}
	if v%60 == 0 {
		return fmt.Sprintf("%dm", v/60)
	}
	return fmt.Sprintf("%ds", v)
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

// sortedChannelIDs 仅用于稳定展示。
func sortedChannelIDs(chs []store.Channel) []string {
	ids := make([]string, 0, len(chs))
	for _, ch := range chs {
		ids = append(ids, ch.ChannelID)
	}
	sort.Strings(ids)
	return ids
}
