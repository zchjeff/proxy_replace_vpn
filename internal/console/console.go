//go:build !agent && !client

// Package console:控制台 SSR(仅管理员,15 分钟空闲锁)。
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

// Hooks 是控制台对服务端的回调。
type Hooks struct {
	// Rebuild 重建并推送某云配置(server.RebuildConfig)。
	Rebuild func(ctx context.Context, cloudID, actor string) (uint64, error)
	// BuildPackage 生成 agent 安装物料(镜像分发),返回 (token, archivePath, manifestSHA, err)。
	// 物料不含 allowed(白名单由 ZZ 在 agent 上线后推送签名配置下发);
	// 白名单只在向导步3 与 白名单 tab 落库,出物料不碰 policy。
	BuildPackage func(cloudID, tag, endpoint string) (string, string, string, error)
	// AgentStatuses 返回各云隧道的在线状态(transport 等)。
	AgentStatuses func() map[string]string
	// AgentStop 云清理时停该云隧道与探测循环(server.tunnels.Stop;可为 nil)。
	AgentStop func(cloudID string)
	// LiveSessions 返回当前正在中继的会话(可为 nil)。
	LiveSessions func() []LiveSession
	// OnlineUsers 返回当前已认证在线的客户端连接(用户名 → 连接数;可为 nil)。
	// 用于 S7 在线列与 S2 在线客户端 KPI,口径为长连接在线(含无通道流量的空闲连接)。
	OnlineUsers func() map[string]int
	// KickSession 断开一条会话(可为 nil)。
	KickSession func(id uint64) bool
	// KickChannel 断开某通道的全部会话(可为 nil)。
	KickChannel func(channelID, reason string) int
	// KickUserChannel 断开某用户在某通道上的会话(撤授权时用;可为 nil)。
	KickUserChannel func(userID int64, channelID, reason string) int
	// KickUser 断开某用户的全部会话(禁用账号时用;可为 nil)。
	KickUser func(userID int64, reason string) int
	// NotifyChannelRemoved 推送 channels_changed 并统计停监听确认数(可为 nil)。
	NotifyChannelRemoved func(channelID string, affected []string, wait time.Duration) (total, confirmed int)
	// NotifyChannelsChanged 向所有在线客户端推送 channels_changed,
	// 让运行中的客户端重新拉取通道列表(新增/启停/授权变化即时生效;可为 nil)。
	NotifyChannelsChanged func()
	// SystemMetrics 返回 ZZ 本体指标(S9;可为 nil)。
	SystemMetrics func() SystemMetrics
	// TestChannel 通道级连接测试:经隧道让 agent 对通道目标做一次校验/拨号(可为 nil)。
	TestChannel func(ctx context.Context, channelID string) (TestResult, error)
	// TestCloud 云级连接测试:对某云隧道 ping 一次(可为 nil)。
	TestCloud func(ctx context.Context, cloudID string) (TestResult, error)
}

// TestResult 是连接测试结果(console 不依赖 proto,服务端负责转译文案)。
type TestResult struct {
	OK    bool
	Code  uint16
	Msg   string
	RTTms int64
}

// LiveSession 是控制台展示的一条实时会话。
type LiveSession struct {
	ID        uint64
	User      string
	ChannelID string
	CloudID   string
	Source    string
	StartedAt time.Time
	Rx, Tx    int64
}

// Console 是控制台 HTTP 服务。
type Console struct {
	st         *store.Store
	sg         *signer.Signer
	hooks      Hooks
	notify     *notify.Notifier
	log        *slog.Logger
	lim        *authn.Limiter
	pkgDir     string
	agentImage string       // 镜像仓库地址(展示用;空 = registry.example 占位)
	agentBuild bool         // 默认出源码自建物料(展示用)
	client     ClientConfig // 员工端接入信息(接入配置与下载页展示用)
	mu         sync.Mutex
	sessions   map[string]*session
	tpl        map[string]*template.Template
}

type session struct {
	user      string
	expiresAt time.Time
	lastSeen  time.Time
}

// ClientConfig 是员工端接入信息,接入配置文本与 /download 页据此生成。
type ClientConfig struct {
	// Addr 是员工端 ZZ 接入地址(如 10.0.0.8:7000);空 = 由请求主机 + 网关端口推导。
	Addr string
	// GatewayListen 是 ZZ 网关监听地址(如 0.0.0.0:7000),仅用于推导接入地址的端口。
	GatewayListen string
	// DownloadURL 是安装包下载地址(如 GitHub Release 页);空 = 用控制台 /download。
	DownloadURL string
	// ReleaseDir 是控制台托管的安装包发布目录;空 = 不托管。
	ReleaseDir string
	// CertQuota 是每账号设备证书上限(服务端 server.New 已归一;字面量构造
	// 未设置时由 certQuota() 兜底为默认 3)。
	CertQuota int
}

// certQuota 返回每账号设备证书上限,未设置(≤0)时兜底为默认 3。
// 兜底放在读取处而非 New:测试与嵌入方可能用字面量构造 Console。
func (c *Console) certQuota() int {
	if c.client.CertQuota <= 0 {
		return 3
	}
	return c.client.CertQuota
}

// New 构造控制台并解析模板。agentImage 是镜像仓库地址(空 = registry.example
// 占位),agentBuild 表示默认出源码自建物料;两者仅用于 agent 页展示。
// client 是员工端接入信息(地址/下载源/发布目录)。
func New(st *store.Store, sg *signer.Signer, hooks Hooks, nf *notify.Notifier, pkgDir, agentImage string, agentBuild bool, client ClientConfig, logger *slog.Logger) (*Console, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if agentImage == "" {
		agentImage = "registry.example/zz/zz-agent" // 未配置镜像仓库时的占位
	}
	c := &Console{
		st: st, sg: sg, hooks: hooks, notify: nf, log: logger,
		lim: authn.NewLimiter(), pkgDir: pkgDir, agentImage: agentImage, agentBuild: agentBuild,
		client:   client,
		sessions: make(map[string]*session),
		tpl:      make(map[string]*template.Template),
	}
	// flash 分级:success 绿 / error 红 / info 蓝(默认)。见 layout.html。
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
		"statusText": func(s string) string {
			switch s {
			case "online":
				return "在线"
			case "degraded":
				return "异常"
			case "pending":
				return "等待上线"
			case "offline":
				return "离线"
			case "":
				return "等待上线"
			default:
				return s
			}
		},
	}
	pages := []string{"login", "dashboard", "channels", "channelform", "channeldetail",
		"channeldelete", "channelimport", "system", "clouds", "grants", "users", "useredit", "conns",
		"agent", "download", "cloudwizard", "channeltoggle", "clouddelete"}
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

// clientAddrFor 返回员工端 ZZ 接入地址:显式配置优先;未配置时用管理员/员工
// 实际打开控制台的主机名 + 网关端口推导(如从 192.168.5.40:7001 访问 →
// 192.168.5.40:7000)。经反代部署、控制台与网关不同机时须显式配置
// console.client_addr,推导值只覆盖「同机不同端口」的常见情形。
func (c *Console) clientAddrFor(r *http.Request) string {
	if addr := strings.TrimSpace(c.client.Addr); addr != "" {
		return addr
	}
	host := strings.TrimSpace(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	_, port, err := net.SplitHostPort(strings.TrimSpace(c.client.GatewayListen))
	if host == "" || err != nil || port == "" {
		return ""
	}
	if strings.Contains(host, ":") { // IPv6 字面量须保留方括号
		return "[" + host + "]:" + port
	}
	return host + ":" + port
}

// Handler 挂载全部路由。
func (c *Console) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", c.pageLogin)
	mux.HandleFunc("POST /login", c.doLogin)
	mux.HandleFunc("POST /logout", c.doLogout)

	mux.HandleFunc("GET /{$}", c.auth(c.pageDashboard))
	mux.HandleFunc("GET /system", c.auth(c.pageSystem))
	mux.HandleFunc("POST /system/rebuild-all", c.auth(c.doSystemRebuildAll))
	mux.HandleFunc("POST /system/probe-all", c.auth(c.doSystemProbeAll))
	mux.HandleFunc("GET /channels", c.auth(c.pageChannels))
	mux.HandleFunc("GET /channels/import", c.auth(c.pageChannelImport))
	mux.HandleFunc("POST /channels/import/preview", c.auth(c.doChannelImportPreview))
	mux.HandleFunc("POST /channels/import/apply", c.auth(c.doChannelImportApply))
	mux.HandleFunc("GET /channels/new", c.auth(c.pageChannelNew))
	mux.HandleFunc("POST /channels/new", c.auth(c.doChannelNew))
	mux.HandleFunc("GET /channels/edit", c.auth(c.pageChannelEdit))
	mux.HandleFunc("POST /channels/edit", c.auth(c.doChannelEdit))
	mux.HandleFunc("GET /channel/{cid}", c.auth(c.pageChannelDetail))
	mux.HandleFunc("GET /channel/{cid}/bundle", c.auth(c.channelConfigBundle))
	mux.HandleFunc("POST /channels/toggle", c.auth(c.doChannelToggle))
	mux.HandleFunc("GET /channel/{cid}/toggle", c.auth(c.pageChannelToggle))
	mux.HandleFunc("GET /channel/{cid}/sync.json", c.auth(c.channelSyncJSON))
	mux.HandleFunc("POST /channels/disconnect", c.auth(c.doDisconnect))
	mux.HandleFunc("POST /channels/test", c.auth(c.doChannelTest))
	mux.HandleFunc("GET /channels/delete/{cid}", c.auth(c.pageChannelDelete))
	mux.HandleFunc("POST /channels/delete/{cid}", c.auth(c.doChannelDelete))
	mux.HandleFunc("POST /channels/del", c.auth(c.doChannelDel))
	mux.HandleFunc("POST /policy", c.auth(c.doPolicy))

	mux.HandleFunc("GET /clouds", c.auth(c.pageClouds))
	mux.HandleFunc("GET /clouds/new", c.auth(c.pageCloudWizard))
	mux.HandleFunc("POST /clouds/wizard/identity", c.auth(c.doWizardIdentity))
	mux.HandleFunc("POST /clouds/wizard/network", c.auth(c.doWizardNetwork))
	mux.HandleFunc("POST /clouds/wizard/policy", c.auth(c.doWizardPolicy))
	mux.HandleFunc("GET /clouds/wizard/status", c.auth(c.wizardStatusJSON))
	mux.HandleFunc("GET /clouds/status.json", c.auth(c.agentStatusJSON))
	mux.HandleFunc("GET /clouds/del/{cloud}", c.auth(c.pageCloudDelete))
	mux.HandleFunc("POST /clouds/del", c.auth(c.doCloudDel))
	mux.HandleFunc("POST /clouds/test", c.auth(c.doCloudTest))

	mux.HandleFunc("GET /grants", c.auth(c.pageGrants))
	mux.HandleFunc("POST /grants/matrix", c.auth(c.doGrantMatrix))
	mux.HandleFunc("POST /grants/toggle", c.auth(c.doGrantToggle))
	mux.HandleFunc("POST /grants/new-group", c.auth(c.doGroupNew))
	mux.HandleFunc("POST /grants/group-rename", c.auth(c.doGroupRename))
	mux.HandleFunc("POST /grants/group-delete", c.auth(c.doGroupDelete))
	mux.HandleFunc("POST /grants/grant", c.auth(c.doGrant))
	mux.HandleFunc("POST /grants/revoke", c.auth(c.doRevoke))
	mux.HandleFunc("POST /grants/member", c.auth(c.doMember))

	mux.HandleFunc("GET /users", c.auth(c.pageUsers))
	mux.HandleFunc("GET /users/edit", c.auth(c.pageUserEdit))
	mux.HandleFunc("POST /users/new", c.auth(c.doUserNew))
	mux.HandleFunc("POST /users/toggle", c.auth(c.doUserToggle))
	mux.HandleFunc("POST /users/unlock", c.auth(c.doUserUnlock))
	mux.HandleFunc("POST /users/groups", c.auth(c.doUserGroups))
	mux.HandleFunc("POST /users/grants", c.auth(c.doUserGrants))
	mux.HandleFunc("POST /users/cert/revoke", c.auth(c.doUserCertRevoke))
	mux.HandleFunc("POST /users/password", c.auth(c.doUserPassword))
	mux.HandleFunc("GET /users/bundle", c.auth(c.userBundle))

	mux.HandleFunc("GET /conns", c.auth(c.pageConns))
	mux.HandleFunc("GET /audit", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/conns?tab=audit", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /export/conns.csv", c.auth(c.exportConns))
	mux.HandleFunc("POST /alerts/resolve", c.auth(c.doAlertResolve))

	mux.HandleFunc("GET /agent/{cloud}", c.auth(c.pageAgent))
	mux.HandleFunc("GET /agent/{cloud}/sync.json", c.auth(c.agentSyncJSON))
	mux.HandleFunc("POST /agent/{cloud}/package", c.auth(c.doAgentPackage))
	mux.HandleFunc("POST /agent/{cloud}/probe", c.auth(c.doAgentProbe))
	mux.HandleFunc("POST /agent/{cloud}/rotate", c.auth(c.doAgentRotate))
	mux.HandleFunc("POST /agent/{cloud}/meta", c.auth(c.doAgentMeta))
	mux.HandleFunc("POST /rebuild/{cloud}", c.auth(c.doRebuild))
	mux.HandleFunc("GET /download", c.auth(c.pageDownload))
	mux.HandleFunc("GET /download/client/{file}", c.auth(c.getClientFile))
	// 员工端自更新:公开只读接口(无需管理员登录),只暴露发布目录里的
	// latest.json 与安装包本身;安装包仍需按清单 sha256 校验后才执行。
	mux.HandleFunc("GET /updates/latest.json", c.getUpdateManifest)
	mux.HandleFunc("GET /updates/file/{file}", c.getUpdateFile)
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

func (c *Console) auth(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, user, ok := c.current(r)
		if !ok {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r, user)
	}
}

func (c *Console) render(w http.ResponseWriter, r *http.Request, page string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	// flash 读后即清:提示只显示一次。
	msg, kind := c.readFlash(r), c.readFlashKind(r)
	if msg != "" {
		http.SetCookie(w, &http.Cookie{Name: "zzflash", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
		http.SetCookie(w, &http.Cookie{Name: "zzflashkind", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	}
	data["Flash"], data["FlashKind"] = msg, kind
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
	c.flashKind(w, msg, "info")
}

// flashOK 成功提示(绿);flashErr 失败提示(红)。
func (c *Console) flashOK(w http.ResponseWriter, msg string) {
	c.flashKind(w, msg, "success")
}

func (c *Console) flashErr(w http.ResponseWriter, msg string) {
	c.flashKind(w, msg, "error")
}

func (c *Console) flashKind(w http.ResponseWriter, msg, kind string) {
	http.SetCookie(w, &http.Cookie{
		Name: "zzflash", Value: url.QueryEscape(msg), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name: "zzflashkind", Value: kind, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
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

func (c *Console) readFlashKind(r *http.Request) string {
	ck, err := r.Cookie("zzflashkind")
	if err != nil || ck.Value == "" {
		return "info"
	}
	switch ck.Value {
	case "success", "error", "info":
		return ck.Value
	}
	return "info"
}

func formValue(r *http.Request, key string) string {
	return strings.TrimSpace(r.FormValue(key))
}

// ---- 登录 ----

func (c *Console) pageLogin(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := c.current(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	c.render(w, r, "login", nil)
}

func (c *Console) doLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name, password := formValue(r, "user"), r.FormValue("password")
	u, err := authn.PasswordLogin(ctx, c.st, c.lim, name, password)
	switch {
	case err == authn.ErrLocked:
		c.flashErr(w, "登录失败次数过多,已锁定 10 分钟")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case err != nil:
		c.flashErr(w, "登录失败: "+err.Error())
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case u == nil:
		c.flashErr(w, "账号或密码错误")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case !u.IsAdmin:
		c.flashErr(w, "控制台仅限管理员账号;员工请使用 ZZ 客户端")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	_ = c.st.SetUserLastLogin(ctx, u.ID)
	_ = c.st.Log(ctx, u.Name, "console.login", "console", "")
	tok, _ := c.newSession(u.Name)
	c.setSessionCookie(w, tok)
	http.Redirect(w, r, "/", http.StatusSeeOther)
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
// ② 端口/ IP 不在 allowed 但在 cap 内 → 勾选「一键提升」后保存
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
				return nil, fmt.Sprintf("target IP %s 不在 allowed_cidrs 内:勾选「一键提升白名单」后将把 %s/32 加入该云白名单", host, host)
			}
			pol.AllowedCIDRs = append(pol.AllowedCIDRs, host+"/32")
			notes = append(notes, "已把 "+host+"/32 加入 allowed_cidrs")
		}
	}
	if !allowed.ContainsPort(port) {
		if !elevate {
			return nil, fmt.Sprintf("端口 %d 不在 allowed_ports 内:勾选「一键提升白名单」后将把端口加入该云白名单", port)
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

// targetState 无副作用地判定 target 相对该云 allowed / cap 的位置:
//   - InAllowed:IP 与端口都已在白名单内 → 直接保存
//   - !InAllowed 且在 cap 内:Adds 列出将提升并入白名单的条目 → 需确认后保存
//   - IP 超出 cap:deny 带指引 → 只能上机扩 cap
type targetState struct {
	Host      string
	Port      uint16
	CapCIDRs  []string
	InAllowed bool
	Adds      []string // 确认提升时将并入白名单的条目描述
}

func (c *Console) targetState(ctx context.Context, cloudID, target string) (targetState, string) {
	host, port, err := policy.ParseTarget(target)
	if err != nil {
		return targetState{}, "target 格式不对(应为 host:port): " + err.Error()
	}
	cloud := c.findCloud(ctx, cloudID)
	if cloud == nil {
		return targetState{}, "所属云不存在(先在云登记表登记)"
	}
	pol, _ := c.st.GetCloudPolicy(ctx, cloudID)
	allowed, _ := policy.New(pol.AllowedCIDRs, pol.AllowedPorts)
	capSet, _ := policy.New(cloud.CapCIDRs, nil)
	st := targetState{Host: host, Port: port, CapCIDRs: cloud.CapCIDRs}
	if ip := net.ParseIP(host); ip != nil && !capSet.Empty() && !capSet.ContainsIP(ip) {
		return st, fmt.Sprintf("target IP %s 超出云 %s 的 cap 网段 %v:cap 只能在 agent 机器上改(zz agent cap set),控制台无法提升", host, cloudID, cloud.CapCIDRs)
	}
	if ip := net.ParseIP(host); ip != nil && !allowed.ContainsIP(ip) {
		st.Adds = append(st.Adds, host+"/32")
	}
	if !allowed.ContainsPort(port) {
		st.Adds = append(st.Adds, fmt.Sprintf("端口 %d", port))
	}
	st.InAllowed = len(st.Adds) == 0
	return st, ""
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
