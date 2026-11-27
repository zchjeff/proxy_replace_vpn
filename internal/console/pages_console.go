//go:build !agent && !client

package console

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"zz/internal/authn"
	"zz/internal/buildinfo"
	"zz/internal/config"
	"zz/internal/policy"
	"zz/internal/store"
	"zz/internal/transport"
)

// ---- S2 总览 ----

type kpi struct {
	Label, Value, Sub, Tone, Href string
}

type dashAgentRow struct {
	Cloud       store.Cloud
	Agent       *store.Agent
	Stats       store.AgentStats
	Transport   string
	ExpVer      uint64
	ExpSha      string
	AppliedVer  uint64
	Sync        string
	SyncTone    string
	AgentID     string
	LastStatsAt int64
}

func (c *Console) pageDashboard(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	clouds, _ := c.st.ListClouds(ctx)
	agents, _ := c.st.ListAgents(ctx)
	agentByCloud := map[string]*store.Agent{}
	for i := range agents {
		agentByCloud[agents[i].CloudID] = &agents[i]
	}
	live := c.liveSessions()
	kick := c.hooks.KickSession
	_ = kick
	byChannel := map[string]int{}
	onlineUsers := map[string]bool{}
	for _, ls := range live {
		byChannel[ls.ChannelID]++
		onlineUsers[ls.User] = true
	}
	channels, _ := c.st.ListChannels(ctx)
	enabled, capSessions := 0, 0
	for _, ch := range channels {
		if ch.Enabled {
			enabled++
			capSessions += ch.MaxSessions
		}
	}
	users, _ := c.st.ListUsers(ctx)
	activeUsers := 0
	for _, u := range users {
		if u.Status == "active" {
			activeUsers++
		}
	}
	alerts, _ := c.st.ListAlerts(ctx, 100, true)
	todayStart := time.Now().Truncate(24 * time.Hour).Unix()
	alertsToday := 0
	for _, a := range alerts {
		if a.CreatedAt >= todayStart {
			alertsToday++
		}
	}
	openAlerts, _ := c.st.ListAlerts(ctx, 20, false)
	changes, _ := c.st.ListChangeLogs(ctx, 10)
	statuses := map[string]string{}
	if c.hooks.AgentStatuses != nil {
		statuses = c.hooks.AgentStatuses()
	}
	var rows []dashAgentRow
	for _, cl := range clouds {
		row := dashAgentRow{Cloud: cl, AgentID: cloudAgentID(cl.ID), Transport: statuses[cl.ID]}
		if a := agentByCloud[cl.ID]; a != nil {
			row.Agent = a
			row.AppliedVer = a.AppliedVersion
			row.Stats = a.Stats()
			row.LastStatsAt = a.LastSeen
		}
		_, _, expVer, expSha, _ := c.st.LatestConfig(ctx, cl.ID)
		row.ExpVer, row.ExpSha = expVer, expSha
		row.Sync, row.SyncTone = syncLabel(row.Agent, expVer)
		rows = append(rows, row)
	}

	kpis := []kpi{
		{Label: "在线客户端", Value: fmt.Sprintf("%d / %d", len(onlineUsers), activeUsers), Sub: "当前有活跃会话 / 启用账号", Tone: "info", Href: "#live"},
		{Label: "活跃会话", Value: fmt.Sprintf("%d", len(live)), Sub: fmt.Sprintf("并发上限合计 %d", capSessions), Tone: "success", Href: "#live"},
		{Label: "通道", Value: fmt.Sprintf("%d / %d", enabled, len(channels)), Sub: "启用 / 全部", Tone: "neutral", Href: "/channels"},
		{Label: "今日告警", Value: fmt.Sprintf("%d", alertsToday), Sub: fmt.Sprintf("未处理 %d", len(openAlerts)), Tone: alertTone(len(openAlerts)), Href: "/conns?tab=alerts"},
	}
	four := []struct{ Layer, Detail, State string }{
		{"① 安全组入向", "仅 ZZ 出口 IP → 443;不开放 22/管理端口", "ok"},
		{"② 隧道指纹", "ZZ ↔ agent 双向证书 pin;单活,错指纹握手即拒", "ok"},
		{"③ agent 目标白名单", "allowed_cidrs / allowed_ports ⊆ 本机 cap;目标逐通道校验", "ok"},
		{"④ 安全组出向", "仅后端 IP:端口;新后端需逐条放行", "ok"},
	}
	c.render(w, "dashboard", map[string]any{
		"User": user, "Flash": c.readFlash(r), "KPIs": kpis, "Rows": rows,
		"Channels": channels, "Live": live, "ByChannel": byChannel,
		"Changes": changes, "Alerts": openAlerts, "Four": four,
		"TunnelPin": c.sg.TunnelPin().Colons(), "SignPub": c.sg.ConfigPubHex(),
		"Now": time.Now(),
	})
}

func syncLabel(a *store.Agent, expVer uint64) (string, string) {
	switch {
	case a == nil:
		return "等待 agent 上线", "info"
	case expVer == 0:
		return "尚无已签名配置", "warning"
	case a.AppliedVersion < expVer:
		return fmt.Sprintf("下发中 v%d → v%d", a.AppliedVersion, expVer), "info"
	case a.AppliedVersion > expVer:
		return "配置漂移(agent 版本更高)", "error"
	case a.Status == "degraded":
		return "agent 拒绝过配置", "error"
	default:
		return "已同步", "success"
	}
}

func alertTone(n int) string {
	if n > 0 {
		return "error"
	}
	return "success"
}

func (c *Console) liveSessions() []LiveSession {
	if c.hooks.LiveSessions == nil {
		return nil
	}
	return c.hooks.LiveSessions()
}

// ---- S3 通道列表 ----

type channelRow struct {
	Ch       store.Channel
	Cloud    string
	Status   string
	Tone     string
	Groups   []string
	Personal int
	Sessions int
	ExpVer   uint64
	Applied  uint64
	Idle     string
}

func (c *Console) pageChannels(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	channels, _ := c.st.ListChannels(ctx)
	clouds, _ := c.st.ListClouds(ctx)
	cloudName := map[string]string{}
	for _, cl := range clouds {
		cloudName[cl.ID] = cl.Display
	}
	agents, _ := c.st.ListAgents(ctx)
	agentByCloud := map[string]*store.Agent{}
	for i := range agents {
		agentByCloud[agents[i].CloudID] = &agents[i]
	}
	expVer := map[string]uint64{}
	for _, cl := range clouds {
		_, _, v, _, _ := c.st.LatestConfig(ctx, cl.ID)
		expVer[cl.ID] = v
	}
	groupsByCh := c.groupNamesByChannel(ctx)
	personalByCh := c.personalCountByChannel(ctx)
	liveByCh := map[string]int{}
	for _, ls := range c.liveSessions() {
		liveByCh[ls.ChannelID]++
	}

	q := strings.ToLower(formValue(r, "q"))
	fCloud := formValue(r, "cloud")
	fStatus := formValue(r, "status")
	fGroup := formValue(r, "group")
	groupChannels := map[string]map[string]bool{}
	groupsAll, _ := c.st.ListGroups(ctx)
	for _, g := range groupsAll {
		set := map[string]bool{}
		if ids, err := c.st.GroupGrants(ctx, g.ID); err == nil {
			for _, cid := range ids {
				set[cid] = true
			}
		}
		groupChannels[g.Name] = set
	}
	var rows []channelRow
	for _, ch := range channels {
		label, tone := channelStatus(ch, agentByCloud[ch.CloudID], expVer[ch.CloudID])
		if q != "" && !strings.Contains(strings.ToLower(ch.Name+" "+ch.ChannelID+" "+ch.Target), q) {
			continue
		}
		if fCloud != "" && ch.CloudID != fCloud {
			continue
		}
		if fStatus != "" && label != fStatus {
			continue
		}
		if fGroup != "" && !groupChannels[fGroup][ch.ChannelID] {
			continue
		}
		rows = append(rows, channelRow{
			Ch: ch, Cloud: cloudName[ch.CloudID], Status: label, Tone: tone,
			Groups: groupsByCh[ch.ChannelID], Personal: personalByCh[ch.ChannelID],
			Sessions: liveByCh[ch.ChannelID], ExpVer: expVer[ch.CloudID],
			Applied: appliedVersion(agentByCloud[ch.CloudID]), Idle: channelLimitLabel(ch),
		})
	}
	policies := map[string]store.CloudPolicy{}
	for _, cl := range clouds {
		if p, err := c.st.GetCloudPolicy(ctx, cl.ID); err == nil {
			policies[cl.ID] = p
		}
	}
	c.render(w, "channels", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Rows": rows, "Clouds": clouds,
		"Policies": policies, "Q": q, "FCloud": fCloud, "FStatus": fStatus,
		"Groups": groupsAll, "FGroup": fGroup,
		"Total": len(channels),
	})
}

func appliedVersion(a *store.Agent) uint64 {
	if a == nil {
		return 0
	}
	return a.AppliedVersion
}

func channelStatus(ch store.Channel, a *store.Agent, expVer uint64) (string, string) {
	if !ch.Enabled {
		return "停用", "muted"
	}
	if a == nil || expVer == 0 || a.AppliedVersion < expVer {
		return "下发中", "info"
	}
	if a.AppliedVersion > expVer || a.Status == "degraded" {
		return "配置漂移", "error"
	}
	return "正常", "success"
}

func (c *Console) groupNamesByChannel(ctx context.Context) map[string][]string {
	out := map[string][]string{}
	groups, _ := c.st.ListGroups(ctx)
	for _, g := range groups {
		ids, _ := c.st.GroupGrants(ctx, g.ID)
		for _, cid := range ids {
			out[cid] = append(out[cid], g.Name)
		}
	}
	return out
}

func (c *Console) personalCountByChannel(ctx context.Context) map[string]int {
	out := map[string]int{}
	users, _ := c.st.ListUsers(ctx)
	for _, u := range users {
		ids, _ := c.st.ListUserGrants(ctx, u.ID)
		for _, cid := range ids {
			out[cid]++
		}
	}
	return out
}

// ---- S4 新增 / 编辑 ----

type check struct {
	Label, Detail string
	OK            bool
}

type groupCheck struct {
	ID, Name string
	Checked  bool
}

func (c *Console) pageChannelNew(w http.ResponseWriter, r *http.Request, user string) {
	clouds, _ := c.st.ListClouds(r.Context())
	cloud := formValue(r, "cloud")
	if cloud == "" && len(clouds) > 0 {
		cloud = clouds[0].ID
	}
	ch := store.Channel{CloudID: cloud, Proto: "tcp", MaxSessions: 4, IdleTimeoutS: 1800, Enabled: true}
	c.render(w, "channelform", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Ch": ch, "IsNew": true,
		"Clouds": clouds, "Groups": c.groupChecks(r.Context(), nil, cloud),
		"Checks": c.channelChecks(r.Context(), &ch, nil), "AutoCID": c.autoCID(cloud),
	})
}

func (c *Console) pageChannelEdit(w http.ResponseWriter, r *http.Request, user string) {
	ch, err := c.st.GetChannel(r.Context(), r.URL.Query().Get("cid"))
	if err != nil || ch == nil {
		c.flash(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	clouds, _ := c.st.ListClouds(r.Context())
	groups := c.groupNamesByChannel(r.Context())[ch.ChannelID]
	c.render(w, "channelform", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Ch": *ch, "IsNew": false,
		"Clouds": clouds, "Groups": c.groupChecks(r.Context(), groups, ch.CloudID),
		"Checks": c.channelChecks(r.Context(), ch, groups), "AutoCID": ch.ChannelID,
	})
}

func channelLimitLabel(ch store.Channel) string {
	s := fmtSecs(ch.IdleTimeoutS)
	if ch.TimeFrom != "" {
		s += " · " + ch.TimeFrom + "-" + ch.TimeTo
	}
	if ch.BandwidthKBps > 0 {
		s += fmt.Sprintf(" · %dKB/s", ch.BandwidthKBps)
	}
	return s
}

func (c *Console) autoCID(cloud string) string {
	if cloud == "" {
		return ""
	}
	all, _ := c.st.ListChannelsAll(context.Background())
	return nextChannelID(all, cloud)
}

func (c *Console) groupChecks(ctx context.Context, selected []string, cloud string) []groupCheck {
	groups, _ := c.st.ListGroups(ctx)
	sel := map[string]bool{}
	for _, s := range selected {
		sel[s] = true
	}
	var out []groupCheck
	for _, g := range groups {
		out = append(out, groupCheck{ID: fmt.Sprint(g.ID), Name: g.Name, Checked: sel[g.Name]})
	}
	return out
}

func (c *Console) channelChecks(ctx context.Context, ch *store.Channel, groups []string) []check {
	var out []check
	clouds, _ := c.st.ListClouds(ctx)
	var cloud *store.Cloud
	for i := range clouds {
		if clouds[i].ID == ch.CloudID {
			cloud = &clouds[i]
			break
		}
	}
	out = append(out, check{"通道名 = 云标识前缀且全局唯一", ch.Name, ch.Name != "" && strings.HasPrefix(ch.Name, ch.CloudID+"-")})
	out = append(out, check{"channel_id = ch-" + ch.CloudID + "-NN", ch.ChannelID, ch.ChannelID == "" || strings.HasPrefix(ch.ChannelID, "ch-"+ch.CloudID+"-")})
	if cloud == nil {
		out = append(out, check{"云已登记", "未登记", false})
		return out
	}
	pol, _ := c.st.GetCloudPolicy(ctx, ch.CloudID)
	allowed, _ := policy.New(pol.AllowedCIDRs, pol.AllowedPorts)
	capSet, _ := policy.New(cloud.CapCIDRs, nil)
	host, port, err := policy.ParseTarget(ch.Target)
	if err != nil {
		out = append(out, check{"target 格式 host:port", err.Error(), false})
	} else {
		ip := net.ParseIP(host)
		ipOK := ip == nil || allowed.ContainsIP(ip)
		capOK := ip == nil || capSet.Empty() || capSet.ContainsIP(ip)
		out = append(out, check{"target 在 allowed_cidrs 内", ch.Target, ipOK})
		out = append(out, check{"target 在云 cap 内", strings.Join(cloud.CapCIDRs, ","), capOK})
		out = append(out, check{"端口在 allowed_ports 内", fmt.Sprintf("%d", port), allowed.ContainsPort(port)})
	}
	out = append(out, check{"至少授权一个组或个人", fmt.Sprintf("%d 个组", len(groups)), len(groups) > 0 || c.personalCountByChannel(ctx)[ch.ChannelID] > 0})
	if _, _, err := config.ParseWindow(ch.TimeFrom, ch.TimeTo); err != nil {
		out = append(out, check{"时间段格式 HH:MM(可跨零点)", err.Error(), false})
	} else if ch.TimeFrom != "" {
		out = append(out, check{"允许时间段", ch.TimeFrom + "–" + ch.TimeTo, true})
	}
	return out
}

func (c *Console) doChannelNew(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloud := formValue(r, "cloud")
	cid := formValue(r, "channel_id")
	name := formValue(r, "name")
	proto := formValue(r, "proto")
	target := formValue(r, "target")
	maxS, _ := strconvAtoi(formValue(r, "max_sessions"), 4)
	idle, _ := strconvAtoi(formValue(r, "idle_timeout_s"), 1800)
	from, to := formValue(r, "time_from"), formValue(r, "time_to")
	bw, _ := strconvAtoi(formValue(r, "bandwidth_kbps"), 0)
	if _, _, err := config.ParseWindow(from, to); err != nil {
		c.flash(w, "附加约束不合法: "+err.Error())
		http.Redirect(w, r, "/channels/new?cloud="+urlQuery(cloud), http.StatusSeeOther)
		return
	}
	if bw < 0 {
		bw = 0
	}
	if proto != "udp" {
		proto = "tcp"
	}
	if maxS <= 0 {
		maxS = 4
	}
	if idle <= 0 {
		idle = 1800
	}
	all, _ := c.st.ListChannelsAll(ctx)
	if cid == "" {
		cid = nextChannelID(all, cloud)
	}
	if msg := channelPrefixErr(cloud, cid, name); msg != "" {
		c.flash(w, msg)
		http.Redirect(w, r, "/channels/new?cloud="+urlQuery(cloud), http.StatusSeeOther)
		return
	}
	elevate := formValue(r, "elevate") != ""
	notes, deny := c.precheckTarget(ctx, user, cloud, target, elevate)
	if deny != "" {
		c.flash(w, deny)
		http.Redirect(w, r, "/channels/new?cloud="+urlQuery(cloud), http.StatusSeeOther)
		return
	}
	ch := &store.Channel{ChannelID: cid, CloudID: cloud, Name: name, Proto: proto,
		Target: target, MaxSessions: maxS, IdleTimeoutS: idle,
		TimeFrom: from, TimeTo: to, BandwidthKBps: bw,
		Enabled: true, CreatedBy: user}
	if err := c.st.UpsertChannel(ctx, ch); err != nil {
		c.flash(w, "创建通道失败: "+err.Error())
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	c.syncChannelGroups(ctx, ch, r.Form["group"], user)
	_ = c.st.Log(ctx, user, "channel.add", cid, fmt.Sprintf("%s %s max=%d idle=%ds window=%s-%s bw=%dKB/s groups=%v", proto, target, maxS, idle, from, to, bw, r.Form["group"]))
	msgs := append([]string{"通道 " + cid + " 已创建"}, notes...)
	msgs = append(msgs, c.rebuild(ctx, cloud, user)...)
	c.flash(w, strings.Join(msgs, "\n"))
	http.Redirect(w, r, "/channel/"+cid+"?tab=config", http.StatusSeeOther)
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
	name, target := formValue(r, "name"), formValue(r, "target")
	maxS, _ := strconvAtoi(formValue(r, "max_sessions"), ch.MaxSessions)
	idle, _ := strconvAtoi(formValue(r, "idle_timeout_s"), ch.IdleTimeoutS)
	from, to := formValue(r, "time_from"), formValue(r, "time_to")
	bw, _ := strconvAtoi(formValue(r, "bandwidth_kbps"), ch.BandwidthKBps)
	if _, _, err := config.ParseWindow(from, to); err != nil {
		c.flash(w, "附加约束不合法: "+err.Error())
		http.Redirect(w, r, "/channels/edit?cid="+urlQuery(cid), http.StatusSeeOther)
		return
	}
	if bw < 0 {
		bw = 0
	}
	if maxS <= 0 {
		maxS = ch.MaxSessions
	}
	if idle <= 0 {
		idle = ch.IdleTimeoutS
	}
	if msg := channelPrefixErr(ch.CloudID, cid, name); msg != "" {
		c.flash(w, msg)
		http.Redirect(w, r, "/channels/edit?cid="+urlQuery(cid), http.StatusSeeOther)
		return
	}
	var msgs []string
	if target != ch.Target {
		elevate := formValue(r, "elevate") != ""
		notes, deny := c.precheckTarget(ctx, user, ch.CloudID, target, elevate)
		if deny != "" {
			c.flash(w, deny)
			http.Redirect(w, r, "/channels/edit?cid="+urlQuery(cid), http.StatusSeeOther)
			return
		}
		msgs = append(msgs, notes...)
		msgs = append(msgs, fmt.Sprintf("target: %s → %s(存量连接不受影响)", ch.Target, target))
	}
	oldName, oldMax, oldIdle := ch.Name, ch.MaxSessions, ch.IdleTimeoutS
	oldFrom, oldTo, oldBw := ch.TimeFrom, ch.TimeTo, ch.BandwidthKBps
	if name != oldName {
		msgs = append(msgs, fmt.Sprintf("名称: %s → %s", oldName, name))
	}
	if maxS != oldMax {
		msgs = append(msgs, fmt.Sprintf("并发上限: %d → %d", oldMax, maxS))
	}
	if idle != oldIdle {
		msgs = append(msgs, fmt.Sprintf("空闲超时: %ds → %ds", oldIdle, idle))
	}
	if from != oldFrom || to != oldTo {
		msgs = append(msgs, fmt.Sprintf("时间段: %s-%s → %s-%s", oldFrom, oldTo, from, to))
	}
	if bw != oldBw {
		msgs = append(msgs, fmt.Sprintf("单会话限速: %dKB/s → %dKB/s", oldBw, bw))
	}
	ch.Name, ch.Target, ch.MaxSessions, ch.IdleTimeoutS = name, target, maxS, idle
	ch.TimeFrom, ch.TimeTo, ch.BandwidthKBps = from, to, bw
	if err := c.st.UpsertChannel(ctx, ch); err != nil {
		c.flash(w, "保存失败: "+err.Error())
		http.Redirect(w, r, "/channels/edit?cid="+urlQuery(cid), http.StatusSeeOther)
		return
	}
	c.syncChannelGroups(ctx, ch, r.Form["group"], user)
	if err := c.st.Log(ctx, user, "channel.edit", cid, strings.Join(msgs, "; ")); err != nil {
		c.log.Warn("audit channel.edit", "err", err)
	}
	msgs = append([]string{"通道 " + cid + " 已保存"}, msgs...)
	msgs = append(msgs, c.rebuild(ctx, ch.CloudID, user)...)
	c.flash(w, strings.Join(msgs, "\n"))
	http.Redirect(w, r, "/channel/"+cid+"?tab=config", http.StatusSeeOther)
}

func (c *Console) syncChannelGroups(ctx context.Context, ch *store.Channel, names []string, actor string) {
	groups, _ := c.st.ListGroups(ctx)
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for _, g := range groups {
		ids, _ := c.st.GroupGrants(ctx, g.ID)
		has := false
		for _, cid := range ids {
			if cid == ch.ChannelID {
				has = true
			}
		}
		if want[g.Name] && !has {
			_ = c.st.Grant(ctx, g.ID, ch.ID)
			_ = c.st.Log(ctx, actor, "grant.add", ch.ChannelID, "组 "+g.Name)
		}
		if !want[g.Name] && has {
			_ = c.st.Revoke(ctx, g.ID, ch.ID)
			_ = c.st.Log(ctx, actor, "grant.revoke", ch.ChannelID, "组 "+g.Name)
			// 撤授权立即断开该组用户在此通道上的存量会话(S8 结束原因:权限吊销)。
			if members, err := c.st.GroupMembers(ctx, g.ID); err == nil && c.hooks.KickUserChannel != nil {
				for _, name := range members {
					if u, _ := c.st.UserByName(ctx, name); u != nil {
						c.hooks.KickUserChannel(u.ID, ch.ChannelID, "权限吊销")
					}
				}
			}
		}
	}
	// 通道新增授权后立即断开:不在授权内的用户没有存量会话可断,
	// 新授权从下一次连接开始生效。
}

func (c *Console) rebuild(ctx context.Context, cloud, actor string) []string {
	if c.hooks.Rebuild == nil {
		return []string{"未接服务端:仅保存,未下发(启动 server 后需 rebuild)"}
	}
	v, err := c.hooks.Rebuild(ctx, cloud, actor)
	if err != nil {
		return []string{"下发失败: " + err.Error()}
	}
	return []string{fmt.Sprintf("已下发配置 v%d", v)}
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
	agents, _ := c.st.ListAgents(ctx)
	var agent *store.Agent
	for i := range agents {
		if agents[i].CloudID == ch.CloudID {
			agent = &agents[i]
		}
	}
	_, _, expVer, expSha, _ := c.st.LatestConfig(ctx, ch.CloudID)
	conns, _ := c.st.ListConnLogsByChannel(ctx, cid, 50)
	changes, _ := c.st.ListChangeLogsByTarget(ctx, cid, 50)
	synced := agent != nil && expVer > 0 && agent.AppliedVersion == expVer
	syncNote, syncTone := syncLabel(agent, expVer)
	whitelistOK := c.targetWhitelistOK(ctx, ch)
	sigText, sigTone := "待 agent 验签", "info"
	if agent != nil && synced {
		sigText, sigTone = "验签通过", "success"
	} else if agent != nil && agent.Status == "degraded" {
		sigText, sigTone = "验签失败/被拒绝", "error"
	} else if agent != nil && agent.AppliedVersion > 0 {
		sigText, sigTone = fmt.Sprintf("已应用 v%d,尚未对齐 v%d", agent.AppliedVersion, expVer), "warning"
	}
	whitelistText, whitelistTone := "不在白名单内", "error"
	if whitelistOK {
		whitelistText, whitelistTone = "在 allowed_cidrs / ports 内", "success"
	}
	persistText, persistTone := "未确认", "warning"
	if synced {
		persistText, persistTone = "已落盘并热加载", "success"
	}
	var live []LiveSession
	for _, ls := range c.liveSessions() {
		if ls.ChannelID == cid {
			live = append(live, ls)
		}
	}
	groups := c.grantGroups(ctx, cid)
	personal := c.personalUsers(ctx, cid)
	c.render(w, "channeldetail", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Ch": ch, "Cloud": cloud,
		"Agent": agent, "ExpVer": expVer, "ExpSha": expSha, "Synced": synced,
		"SyncNote": syncNote, "SyncTone": syncTone, "Conns": conns, "Changes": changes,
		"SigText": sigText, "SigTone": sigTone, "WhitelistText": whitelistText, "WhitelistTone": whitelistTone,
		"PersistText": persistText, "PersistTone": persistTone,
		"Live": live, "Groups": groups, "Personal": personal,
		"Checks": c.channelChecks(ctx, ch, groupNames(groups)),
		"Tab":    tabOf(r, "sessions"),
	})
}

type grantGroup struct {
	Name    string
	Members []string
}

func (c *Console) grantGroups(ctx context.Context, cid string) []grantGroup {
	groups, _ := c.st.ListGroups(ctx)
	var out []grantGroup
	for _, g := range groups {
		ids, _ := c.st.GroupGrants(ctx, g.ID)
		for _, x := range ids {
			if x == cid {
				members, _ := c.st.GroupMembers(ctx, g.ID)
				out = append(out, grantGroup{Name: g.Name, Members: members})
			}
		}
	}
	return out
}

func groupNames(gs []grantGroup) []string {
	out := make([]string, 0, len(gs))
	for _, g := range gs {
		out = append(out, g.Name)
	}
	return out
}

func (c *Console) personalUsers(ctx context.Context, cid string) []string {
	users, _ := c.st.ListUsers(ctx)
	var out []string
	for _, u := range users {
		ids, _ := c.st.ListUserGrants(ctx, u.ID)
		for _, x := range ids {
			if x == cid {
				out = append(out, u.Name)
			}
		}
	}
	return out
}

func tabOf(r *http.Request, def string) string {
	t := formValue(r, "tab")
	switch t {
	case "sessions", "config", "logs", "history":
		return t
	}
	return def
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
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	act := "channel.disable"
	label := "停用"
	if ch.Enabled {
		act, label = "channel.enable", "启用"
	} else if c.hooks.KickChannel != nil {
		c.hooks.KickChannel(cid, "通道停用")
	}
	_ = c.st.Log(ctx, user, act, cid, "")
	msgs := []string{fmt.Sprintf("通道 %s 已%s", cid, label)}
	msgs = append(msgs, c.rebuild(ctx, ch.CloudID, user)...)
	c.flash(w, strings.Join(msgs, "\n"))
	http.Redirect(w, r, "/channel/"+cid+"?tab=config", http.StatusSeeOther)
}

// doChannelTest 通道级连接测试:经隧道让 agent 对通道目标做一次与业务
// 链路一致的校验/拨号(TCP 真实拨号测 RTT;UDP 只校验白名单,不验证
// 后端监听)。结果语义与业务链路同源:E3001 隧道离线 / E2010 无配置 /
// E2002 通道未下发 / E3002 目标越白名单 / E3003 后端无监听。
func (c *Console) doChannelTest(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cid := formValue(r, "channel_id")
	ch, err := c.st.GetChannel(ctx, cid)
	if err != nil || ch == nil {
		c.flash(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	back := "/channel/" + cid + "?tab=config"
	if ref := r.Referer(); ref != "" {
		if u, perr := url.Parse(ref); perr == nil && u.Path == "/channels" {
			back = "/channels"
		}
	}
	var msg string
	if c.hooks.TestChannel == nil {
		msg = "隧道组件不可用,无法测试"
	} else if res, herr := c.hooks.TestChannel(ctx, cid); herr != nil {
		msg = fmt.Sprintf("连接测试失败:%s:%v", cid, herr)
	} else if res.OK && res.Msg == "" {
		// TCP:agent 真实拨号成功;RTT 不足 1ms 时显示 <1 ms。
		rtt := fmt.Sprintf("RTT %d ms", res.RTTms)
		if res.RTTms <= 0 {
			rtt = "RTT <1 ms"
		}
		msg = fmt.Sprintf("连接测试通过:%s 目标 %s 可达,%s", cid, ch.Target, rtt)
	} else if res.OK {
		msg = fmt.Sprintf("连接测试通过:%s 目标 %s 在白名单内(%s)", cid, ch.Target, res.Msg)
	} else {
		msg = fmt.Sprintf("连接测试失败:%s %s", cid, res.Msg)
	}
	_ = c.st.Log(ctx, user, "channel.test", ch.CloudID, cid+" → "+ch.Target+":"+msg)
	c.flash(w, msg)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (c *Console) doDisconnect(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := strconvParseUint(formValue(r, "sid"))
	ok := false
	if c.hooks.KickSession != nil {
		ok = c.hooks.KickSession(id)
	}
	if ok {
		_ = c.st.Log(r.Context(), user, "session.kick", formValue(r, "channel_id"), fmt.Sprintf("sid=%d", id))
		c.flash(w, "会话已断开")
	} else {
		c.flash(w, "会话不存在或已结束")
	}
	http.Redirect(w, r, "/channel/"+formValue(r, "channel_id")+"?tab=sessions", http.StatusSeeOther)
}

// ---- S6 删除向导 ----

type deleteResult struct {
	Step          int
	Label, Detail string
	Impact        string
	Result, Tone  string
	OK            bool
}

func (c *Console) pageChannelDelete(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	ch, err := c.st.GetChannel(ctx, r.PathValue("cid"))
	if err != nil || ch == nil {
		c.flash(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	live := 0
	for _, ls := range c.liveSessions() {
		if ls.ChannelID == ch.ChannelID {
			live++
		}
	}
	c.render(w, "channeldelete", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Ch": ch,
		"Groups": c.grantGroups(ctx, ch.ChannelID), "Personal": c.personalUsers(ctx, ch.ChannelID),
		"Live": live, "Done": false,
	})
}

func (c *Console) doChannelDelete(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	ch, err := c.st.GetChannel(ctx, r.PathValue("cid"))
	if err != nil || ch == nil {
		c.flash(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	if formValue(r, "confirm") != ch.Name {
		c.flash(w, "请输入完整通道名 "+ch.Name+" 以确认删除")
		http.Redirect(w, r, "/channels/delete/"+ch.ChannelID, http.StatusSeeOther)
		return
	}
	groups := c.grantGroups(ctx, ch.ChannelID)
	personal := c.personalUsers(ctx, ch.ChannelID)
	affectedSet := map[string]bool{}
	for _, g := range groups {
		for _, m := range g.Members {
			affectedSet[m] = true
		}
	}
	for _, n := range personal {
		affectedSet[n] = true
	}
	var affected []string
	for n := range affectedSet {
		affected = append(affected, n)
	}
	var results []deleteResult

	// 1 撤销授权
	revoked := 0
	for _, g := range groups {
		gid, err := c.st.UpsertGroup(ctx, g.Name)
		if err == nil {
			if err := c.st.Revoke(ctx, gid, ch.ID); err == nil {
				revoked++
			}
		}
	}
	for _, name := range personal {
		u, _ := c.st.UserByName(ctx, name)
		if u != nil {
			if err := c.st.RevokeUser(ctx, u.ID, ch.ID); err == nil {
				revoked++
			}
		}
	}
	results = append(results, deleteResult{Step: 1, Label: "撤授权", Impact: "新连接立即被拒(不依赖 agent)",
		Result: fmt.Sprintf("已撤销 %d 项(%d 个组 / %d 个个人)", revoked, len(groups), len(personal)), Tone: "success", OK: true})

	// 2 客户端停监听:推送 channels_changed,等待客户端回 listen_ack。
	if c.hooks.NotifyChannelRemoved != nil {
		total, confirmed := c.hooks.NotifyChannelRemoved(ch.ChannelID, affected, 2500*time.Millisecond)
		tone, result := "success", fmt.Sprintf("%d/%d 已确认", confirmed, total)
		if total == 0 {
			result = "0/0 已确认(无人在线)"
		} else if confirmed < total {
			tone = "warning"
			result = fmt.Sprintf("%d/%d 已确认,%d 台待跟进(离线/旧版本,不阻塞删除)", confirmed, total, total-confirmed)
		}
		results = append(results, deleteResult{Step: 2, Label: "客户端停监听", Impact: "即时推送 + 下一次拉取(≤60s);超时未确认不阻塞",
			Result: result, Tone: tone, OK: true})
	} else {
		results = append(results, deleteResult{Step: 2, Label: "客户端停监听", Impact: "即时推送 + 下一次拉取(≤60s)",
			Result: "服务端未连接,无法统计确认数", Tone: "muted", OK: true})
	}

	// 3 断开存量会话
	if c.hooks.KickChannel != nil {
		n := c.hooks.KickChannel(ch.ChannelID, "通道删除")
		results = append(results, deleteResult{Step: 3, Label: "断开存量会话", Impact: "业务连接立即 RST",
			Result: fmt.Sprintf("断开 %d 条", n), Tone: "success", OK: true})
	} else {
		results = append(results, deleteResult{Step: 3, Label: "断开存量会话", Impact: "业务连接立即 RST",
			Result: "服务端未连接,无法统计", Tone: "warning", OK: true})
	}

	// 4 下发删除配置:停用+软删+重建签名配置
	ch.Enabled = false
	_ = c.st.UpsertChannel(ctx, ch)
	delDetail := "软删除通道,通道名永久占用,历史日志保留"
	delOK := true
	if err := c.st.SoftDeleteChannel(ctx, ch.ChannelID); err != nil {
		delDetail, delOK = err.Error(), false
	}
	pushMsgs := c.rebuild(ctx, ch.CloudID, user)
	pushOK := true
	for _, m := range pushMsgs {
		if strings.Contains(m, "失败") || strings.Contains(m, "未接服务端") {
			pushOK = false
		}
	}
	tone := "success"
	if !delOK || !pushOK {
		tone = "error"
	}
	results = append(results, deleteResult{Step: 4, Label: "下发删除配置", Impact: "agent 拒绝新 stream;版本递增",
		Result: delDetail + "; " + strings.Join(pushMsgs, "; "), Tone: tone, OK: delOK && pushOK})
	_ = c.st.Log(ctx, user, "channel.delete", ch.ChannelID, "四步删除向导;通道名永久占用")
	c.render(w, "channeldelete", map[string]any{
		"User": user, "Ch": ch, "Done": true, "Results": results,
	})
}

// doChannelDel 兼容旧入口:无向导,直接软删。
func (c *Console) doChannelDel(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cid := formValue(r, "channel_id")
	ch, _ := c.st.GetChannel(ctx, cid)
	if ch == nil {
		c.flash(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	if c.hooks.KickChannel != nil {
		c.hooks.KickChannel(cid, "通道删除")
	}
	if err := c.st.SoftDeleteChannel(ctx, cid); err != nil {
		c.flash(w, "删除失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "channel.delete", cid, "通道名永久占用")
		c.flash(w, "通道 "+cid+" 已软删(名称永久占用)")
	}
	http.Redirect(w, r, "/channels", http.StatusSeeOther)
}

// ---- 白名单 ----

func (c *Console) doPolicy(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloud := formValue(r, "cloud")
	clouds, _ := c.st.ListClouds(ctx)
	var cloudRow *store.Cloud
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
	cidrs := splitList(formValue(r, "cidrs"))
	ports := parsePorts(formValue(r, "ports"))
	cur, _ := c.st.GetCloudPolicy(ctx, cloud)
	if len(cidrs) == 0 && len(ports) == 0 && formValue(r, "confirm_clear") == "" {
		if len(cur.AllowedCIDRs) > 0 || len(cur.AllowedPorts) > 0 {
			c.flash(w, "检测到空提交且当前白名单非空:为防误清空未保存;确认要清空请勾选「确认清空」后再保存")
			http.Redirect(w, r, "/channels", http.StatusSeeOther)
			return
		}
	}
	next := store.CloudPolicy{AllowedCIDRs: cidrs, AllowedPorts: ports}
	if capSet, err := policy.New(cloudRow.CapCIDRs, nil); err == nil && !capSet.Empty() {
		if allowed, err := policy.New(cidrs, ports); err == nil && !policy.CIDRSubset(allowed, capSet) {
			c.flash(w, "allowed_cidrs 超出云 "+cloud+" 的 cap 网段 "+strings.Join(cloudRow.CapCIDRs, ",")+":allowed 只能是 cap 的子集(cap 只能上机改)")
			http.Redirect(w, r, "/channels", http.StatusSeeOther)
			return
		}
	}
	if err := c.st.SetCloudPolicy(ctx, cloud, next); err != nil {
		c.flash(w, "保存失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "policy.set", cloud, fmt.Sprintf("cidrs=%v ports=%v", cidrs, ports))
		c.flash(w, "云 "+cloud+" 白名单已更新(记得下发)")
	}
	http.Redirect(w, r, "/channels", http.StatusSeeOther)
}

func splitList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func parsePorts(s string) []uint16 {
	var out []uint16
	for _, x := range strings.Split(s, ",") {
		x = strings.TrimSpace(x)
		if x == "" {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(x, "%d", &n); err == nil && n > 0 && n < 65536 {
			out = append(out, uint16(n))
		}
	}
	return out
}

func strconvAtoi(s string, def int) (int, error) {
	if s == "" {
		return def, nil
	}
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

func strconvParseUint(s string) (uint64, error) {
	var n uint64
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

func urlQuery(s string) string {
	return url.QueryEscape(s)
}

// ---- S11 云登记表 ----

type cloudRow struct {
	Cloud   store.Cloud
	Agent   *store.Agent
	Status  string
	AgentID string
	Allowed string
	Ports   string
	Enabled int
	Total   int
}

func (c *Console) pageClouds(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	clouds, _ := c.st.ListClouds(ctx)
	agents, _ := c.st.ListAgents(ctx)
	agentByCloud := map[string]*store.Agent{}
	for i := range agents {
		agentByCloud[agents[i].CloudID] = &agents[i]
	}
	channels, _ := c.st.ListChannels(ctx)
	var rows []cloudRow
	for _, cl := range clouds {
		pol, _ := c.st.GetCloudPolicy(ctx, cl.ID)
		row := cloudRow{Cloud: cl, Agent: agentByCloud[cl.ID], AgentID: cloudAgentID(cl.ID),
			Allowed: strings.Join(pol.AllowedCIDRs, ","), Ports: joinPorts(pol.AllowedPorts)}
		if row.Agent != nil {
			row.Status = row.Agent.Status
		}
		for _, ch := range channels {
			if ch.CloudID == cl.ID {
				row.Total++
				if ch.Enabled {
					row.Enabled++
				}
			}
		}
		rows = append(rows, row)
	}
	c.render(w, "clouds", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Rows": rows,
	})
}

func joinPorts(ps []uint16) string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, fmt.Sprint(p))
	}
	return strings.Join(out, ",")
}

func (c *Console) doCloudNew(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "id")
	display := formValue(r, "display")
	capRaw := formValue(r, "cap")
	account := formValue(r, "account")
	endpoint := formValue(r, "endpoint")
	if !cloudIDRe.MatchString(id) {
		c.flash(w, "云标识必须小写字母开头、1-8 位字母数字(如 a、b、c1)")
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	clouds, _ := c.st.ListClouds(ctx)
	for _, cl := range clouds {
		if cl.ID == id {
			c.flash(w, "云 "+id+" 已登记,拒绝重复登记(重复会覆盖显示名与 cap);如需重来,先用本页「清理」删除该云,再换新标识重登记")
			http.Redirect(w, r, "/clouds", http.StatusSeeOther)
			return
		}
	}
	if display == "" {
		display = id
	}
	var caps []string
	for _, s := range splitList(capRaw) {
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
	if endpoint != "" {
		if host, port, err := net.SplitHostPort(endpoint); err != nil || host == "" || port == "0" {
			c.flash(w, "endpoint 格式应为 公网IP:端口")
			http.Redirect(w, r, "/clouds", http.StatusSeeOther)
			return
		}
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
	_ = c.st.SetCloudMeta(ctx, id, account, endpoint)
	_ = c.st.Log(ctx, user, "cloud.add", id, fmt.Sprintf("display=%q account=%q endpoint=%q cap=%v", display, account, endpoint, caps))
	c.flash(w, "云 "+id+"("+display+")已登记。下一步:进入该云页面生成安装物料,装机后 ZZ 拨号命中(≤15s)自动上线;通道名前缀 "+id+"-、channel_id 前缀 ch-"+id+"-")
	http.Redirect(w, r, "/agent/"+id, http.StatusSeeOther)
}

func (c *Console) doAgentMeta(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := r.PathValue("cloud")
	account, endpoint := formValue(r, "account"), formValue(r, "endpoint")
	if endpoint != "" {
		if host, port, err := net.SplitHostPort(endpoint); err != nil || host == "" || port == "0" {
			c.flash(w, "endpoint 格式应为 公网IP:端口")
			http.Redirect(w, r, "/agent/"+id, http.StatusSeeOther)
			return
		}
	}
	// cap 编辑:登记 cap 是控制台侧上界(allowed ⊆ cap);agent 本地 cap.yaml 仍只能上机改。
	var newCaps, capNote []string
	var capChanged bool
	if capRaw := formValue(r, "cap"); strings.TrimSpace(capRaw) != "" {
		newCaps = splitList(capRaw)
		if len(newCaps) == 0 {
			c.flash(w, "cap 不能为空:allowed 白名单只能是它的子集")
			http.Redirect(w, r, "/agent/"+id, http.StatusSeeOther)
			return
		}
		for _, s := range newCaps {
			if _, _, err := net.ParseCIDR(s); err != nil {
				c.flash(w, "cap 网段不是合法 CIDR: " + s)
				http.Redirect(w, r, "/agent/"+id, http.StatusSeeOther)
				return
			}
		}
		clouds, _ := c.st.ListClouds(ctx)
		var cloudRow *store.Cloud
		for i := range clouds {
			if clouds[i].ID == id {
				cloudRow = &clouds[i]
				break
			}
		}
		if cloudRow == nil {
			c.flash(w, "云不存在: "+id)
			http.Redirect(w, r, "/clouds", http.StatusSeeOther)
			return
		}
		if sameCIDRList(newCaps, cloudRow.CapCIDRs) {
			newCaps = nil // 未变化,跳过保存
		} else {
			newSet, err := policy.New(newCaps, nil)
			if err != nil {
				c.flash(w, "cap 网段不是合法 CIDR: " + err.Error())
				http.Redirect(w, r, "/agent/"+id, http.StatusSeeOther)
				return
			}
			// 收窄校验:当前 allowed 必须仍 ⊆ 新 cap,否则先去通道页收窄白名单。
			if cur, err := c.st.GetCloudPolicy(ctx, id); err == nil && len(cur.AllowedCIDRs) > 0 {
				if allowed, err := policy.New(cur.AllowedCIDRs, nil); err == nil && !policy.CIDRSubset(allowed, newSet) {
					c.flash(w, "收窄 cap 被拒:当前 allowed("+strings.Join(cur.AllowedCIDRs, ",")+")超出新 cap("+strings.Join(newCaps, ",")+");请先在通道页收窄该云白名单")
					http.Redirect(w, r, "/agent/"+id, http.StatusSeeOther)
					return
				}
			}
			capChanged = true
			if oldSet, err := policy.New(cloudRow.CapCIDRs, nil); err == nil && policy.CIDRSubset(newSet, oldSet) {
				capNote = []string{"cap 已收窄为 " + strings.Join(newCaps, ",") + ";当前白名单均已在新 cap 内"}
			} else {
				capNote = []string{"cap 已更新为 " + strings.Join(newCaps, ",") + ";agent 本地 cap.yaml 需上机同步(docker compose exec zz-agent zz-agent agent cap set … + docker compose restart)后再扩 allowed 下发,否则会被 agent 拒收"}
			}
		}
	}
	if err := c.st.SetCloudMeta(ctx, id, account, endpoint); err != nil {
		c.flash(w, "保存失败: "+err.Error())
	} else {
		detail := fmt.Sprintf("account=%q endpoint=%q", account, endpoint)
		if capChanged {
			if err := c.st.SetCloudCap(ctx, id, newCaps); err != nil {
				c.flash(w, "保存失败: "+err.Error())
				http.Redirect(w, r, "/agent/"+id, http.StatusSeeOther)
				return
			}
			detail += fmt.Sprintf(" cap=%v", newCaps)
		}
		_ = c.st.Log(ctx, user, "cloud.meta", id, detail)
		msg := "云 " + id + " 登记信息已更新"
		for _, n := range capNote {
			msg += ";" + n
		}
		c.flash(w, msg)
	}
	http.Redirect(w, r, "/agent/"+id, http.StatusSeeOther)
}

// sameCIDRList 判断两组 CIDR 字符串(顺序敏感)是否完全一致,用于跳过无变化的 cap 保存。
func sameCIDRList(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (c *Console) doCloudDel(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "id")
	hadAgent, err := c.st.SoftDeleteCloud(ctx, id)
	if err != nil {
		c.flash(w, "清理失败: "+err.Error())
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	if hadAgent && c.hooks.AgentStop != nil {
		c.hooks.AgentStop(id)
	}
	_ = c.st.Log(ctx, user, "cloud.del", id, "软删;标识永久占用不可复用;agent 随云清理;历史日志保留")
	if hadAgent {
		c.flash(w, "云 "+id+" 已清理(软删):标识永久占用不可复用;该云 agent 登记一并移除;历史日志仍按标识保留")
	} else {
		c.flash(w, "云 "+id+" 已清理(软删):标识永久占用不可复用;历史日志仍按标识保留")
	}
	http.Redirect(w, r, "/clouds", http.StatusSeeOther)
}

// doCloudTest 云级连接测试:对某云隧道 ping 一次,测在线与 RTT。
func (c *Console) doCloudTest(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "cloud")
	if c.findCloud(ctx, id) == nil {
		c.flash(w, "云不存在")
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	var msg string
	if c.hooks.TestCloud == nil {
		msg = "隧道组件不可用,无法测试"
	} else if res, err := c.hooks.TestCloud(ctx, id); err != nil {
		msg = fmt.Sprintf("连接测试失败:云 %s:%v", id, err)
	} else if res.OK {
		rtt := fmt.Sprintf("RTT %d ms", res.RTTms)
		if res.RTTms <= 0 {
			rtt = "RTT <1 ms"
		}
		msg = fmt.Sprintf("连接测试通过:云 %s 隧道在线,%s", id, rtt)
	} else {
		msg = fmt.Sprintf("连接测试失败:云 %s %s", id, res.Msg)
	}
	_ = c.st.Log(ctx, user, "cloud.test", id, msg)
	c.flash(w, msg)
	http.Redirect(w, r, "/clouds", http.StatusSeeOther)
}

// ---- S9/S10 agent 与安装物料 ----

type packageResult struct {
	Token, Archive, Manifest, Link string
	AgentID, Fingerprint           string
	Expires                        string
}

func (c *Console) pageAgent(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloudID := r.PathValue("cloud")
	clouds, _ := c.st.ListClouds(ctx)
	var cloud *store.Cloud
	for i := range clouds {
		if clouds[i].ID == cloudID {
			cloud = &clouds[i]
		}
	}
	if cloud == nil {
		c.flash(w, "云不存在: "+cloudID)
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	agents, _ := c.st.ListAgents(ctx)
	var agentsOf []store.Agent
	var agent *store.Agent
	for i := range agents {
		if agents[i].CloudID == cloudID {
			agentsOf = append(agentsOf, agents[i])
			if agent == nil {
				agent = &agents[i]
			}
		}
	}
	pol, _ := c.st.GetCloudPolicy(ctx, cloudID)
	alerts, _ := c.st.ListAlerts(ctx, 20, false)
	var cloudAlerts []store.Alert
	for _, a := range alerts {
		if a.CloudID == cloudID || a.CloudID == "" {
			cloudAlerts = append(cloudAlerts, a)
		}
	}
	var pkg *packageResult
	if tok := formValue(r, "token"); tok != "" {
		pkg = &packageResult{Token: tok, Archive: formValue(r, "archive"),
			Manifest: formValue(r, "manifest"), Link: "/package/" + tok, Expires: "24 小时"}
		if agent != nil {
			pkg.AgentID = cloudAgentID(cloudID)
			pkg.Fingerprint = agent.CertFP
		}
	}
	c.render(w, "agent", map[string]any{
		"User": user, "Flash": c.readFlash(r), "Cloud": cloud, "Agent": agent,
		"Stats": statsOf(agent), "Policy": pol, "Cap": cloud.CapCIDRs,
		"Agents": agentsOf, "Alerts": cloudAlerts, "Pkg": pkg,
		"TunnelPin": c.sg.TunnelPin().Colons(), "SignPub": c.sg.ConfigPubHex(),
		"AgentID": cloudAgentID(cloudID), "AgentVersion": buildinfo.Version,
		"Image": c.agentImage,
	})
}

func statsOf(a *store.Agent) store.AgentStats {
	if a == nil {
		return store.AgentStats{}
	}
	return a.Stats()
}

func (c *Console) doAgentPackage(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloudID := r.PathValue("cloud")
	tag := formValue(r, "tag")
	endpoint := formValue(r, "endpoint")
	recipient := formValue(r, "recipient")
	cidrs := splitList(formValue(r, "cidrs"))
	ports := parsePorts(formValue(r, "ports"))
	if c.hooks.BuildPackage == nil {
		c.flash(w, "服务端未接入安装物料生成")
		http.Redirect(w, r, "/agent/"+cloudID, http.StatusSeeOther)
		return
	}
	token, archive, manifest, err := c.hooks.BuildPackage(cloudID, tag, endpoint, cidrs, ports)
	if err != nil {
		c.flash(w, "生成安装物料失败: "+err.Error())
		http.Redirect(w, r, "/agent/"+cloudID, http.StatusSeeOther)
		return
	}
	_ = c.st.Log(ctx, user, "agent.package", cloudID, fmt.Sprintf("tag=%s endpoint=%s recipient=%q cidrs=%v ports=%v", tag, endpoint, recipient, cidrs, ports))
	c.flash(w, "安装物料已生成:一次性下载链接 24 小时内有效;私钥打包后已销毁。装机后无需回控制台,ZZ 下一轮拨号(≤15s)命中即自动上线。")
	q := url.QueryEscape(token)
	http.Redirect(w, r, "/agent/"+cloudID+"?token="+q+"&archive="+url.QueryEscape(archive)+"&manifest="+url.QueryEscape(manifest), http.StatusSeeOther)
}

// doAgentProbe 是 S10 的「探测可达」:不等安装完成,先从 ZZ 拨一次,
// 确认端口开放、TLS 有应答,并核对抓到指纹是否等于登记指纹。
func (c *Console) doAgentProbe(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloudID := r.PathValue("cloud")
	endpoint := formValue(r, "endpoint")
	if endpoint == "" {
		if cloud := c.findCloud(ctx, cloudID); cloud != nil {
			endpoint = cloud.Endpoint
		}
	}
	if endpoint == "" {
		c.flash(w, "请先填写 endpoint(公网 IP:端口)")
		http.Redirect(w, r, "/agent/"+cloudID, http.StatusSeeOther)
		return
	}
	if _, _, err := net.SplitHostPort(endpoint); err != nil {
		c.flash(w, "endpoint 格式应为 公网IP:端口: "+err.Error())
		http.Redirect(w, r, "/agent/"+cloudID, http.StatusSeeOther)
		return
	}
	res := transport.Probe(ctx, endpoint, "zz-agent/1", 3*time.Second)
	var want transport.Pin
	agents, _ := c.st.ListAgents(ctx)
	for i := range agents {
		if agents[i].CloudID == cloudID {
			want, _ = transport.ParsePin(agents[i].CertFP)
			break
		}
	}
	leg := func(name string, l transport.LegResult) string {
		state := "不可达"
		if l.Reachable {
			state = "可达"
		}
		pin := ""
		if l.RemotePin != "" {
			match := "未登记"
			if want != "" {
				if l.RemotePin == want {
					match = "指纹匹配"
				} else {
					match = "指纹不匹配"
				}
			}
			pin = " 指纹 " + l.RemotePin.Colons() + "(" + match + ")"
		}
		if l.Rejected {
			state += "/认证层拒绝(预期)"
		}
		if l.Err != "" {
			state += "(" + l.Err + ")"
		}
		return fmt.Sprintf("%s %s %s%s", name, state, l.RTT.Round(time.Millisecond), pin)
	}
	msg := fmt.Sprintf("探测 %s: %s; %s", endpoint, leg("UDP/QUIC", res.UDP), leg("TCP/TLS", res.TCP))
	_ = c.st.Log(ctx, user, "agent.probe", cloudID, msg)
	c.flash(w, msg)
	http.Redirect(w, r, "/agent/"+cloudID, http.StatusSeeOther)
}

func (c *Console) findCloud(ctx context.Context, id string) *store.Cloud {
	clouds, _ := c.st.ListClouds(ctx)
	for i := range clouds {
		if clouds[i].ID == id {
			return &clouds[i]
		}
	}
	return nil
}

func (c *Console) doRebuild(w http.ResponseWriter, r *http.Request, user string) {
	cloud := r.PathValue("cloud")
	msgs := c.rebuild(r.Context(), cloud, user)
	c.flash(w, strings.Join(msgs, "\n"))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (c *Console) pageDownload(w http.ResponseWriter, r *http.Request, user string) {
	c.render(w, "download", map[string]any{"User": user, "Flash": c.readFlash(r)})
}

func (c *Console) getPackage(w http.ResponseWriter, r *http.Request) {
	token := authn.HashToken(r.PathValue("token"))
	path, err := c.st.ConsumePackage(r.Context(), token)
	if err != nil || path == "" {
		http.Error(w, "链接无效或已使用(安装物料一次性,24 小时有效)", http.StatusGone)
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		http.Error(w, "安装物料已不可用", http.StatusGone)
		return
	}
	_ = os.Remove(path)
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filepathBase(path)+`"`)
	http.ServeContent(w, r, filepathBase(path), time.Now(), bytes.NewReader(data))
}

func filepathBase(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}
