//go:build !agent && !client

package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	online := c.onlineUsers()
	kick := c.hooks.KickSession
	_ = kick
	byChannel := map[string]int{}
	for _, ls := range live {
		byChannel[ls.ChannelID]++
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
		{Label: "在线客户端", Value: fmt.Sprintf("%d / %d", len(online), activeUsers), Sub: "已登录长连接 / 启用账号", Tone: "info", Href: "#live"},
		{Label: "活跃会话", Value: fmt.Sprintf("%d", len(live)), Sub: fmt.Sprintf("并发上限合计 %d", capSessions), Tone: "success", Href: "#live"},
		{Label: "通道", Value: fmt.Sprintf("%d / %d", enabled, len(channels)), Sub: "启用 / 全部", Tone: "neutral", Href: "/channels"},
		{Label: "今日告警", Value: fmt.Sprintf("%d", alertsToday), Sub: fmt.Sprintf("未处理 %d", len(openAlerts)), Tone: alertTone(len(openAlerts)), Href: "/conns?tab=alerts"},
	}
	four := []struct{ Layer, Detail, State string }{
		{"① 安全组入向", "仅 ZZ 出口 IP → agent 监听端口(与 endpoint 一致,默认 443);不开放 22/管理端口", "ok"},
		{"② 隧道指纹", "ZZ ↔ agent 双向证书 pin;单活,错指纹握手即拒", "ok"},
		{"③ agent 目标白名单", "allowed_cidrs / allowed_ports ⊆ 本机 cap;目标逐通道校验", "ok"},
		{"④ 安全组出向", "仅后端 IP:端口;新后端需逐条放行", "ok"},
	}
	c.render(w, r, "dashboard", map[string]any{
		"User": user, "KPIs": kpis, "Rows": rows,
		"Channels": channels, "Live": live, "ByChannel": byChannel,
		"Changes": changes, "Alerts": openAlerts, "Four": four,
		"TunnelPin": c.sg.TunnelPin().Colons(), "SignPub": c.sg.ConfigPubHex(),
		"AgentStatusJSON": c.agentStatusSnapshot(ctx),
		"Now":             time.Now(),
	})
}

func syncLabel(a *store.Agent, expVer uint64) (string, string) {
	switch {
	case a == nil:
		return "等待 agent 上线", "info"
	case expVer == 0:
		return "尚无已签名配置", "warning"
	case a.AppliedVersion < expVer:
		return fmt.Sprintf("等待 agent 确认(v%d → v%d)", a.AppliedVersion, expVer), "info"
	case a.AppliedVersion > expVer:
		return "配置漂移(agent 版本更高)", "error"
	case a.Status == "degraded":
		return "agent 拒绝过配置", "error"
	default:
		return "已生效", "success"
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

func (c *Console) onlineUsers() map[string]int {
	if c.hooks.OnlineUsers == nil {
		return nil
	}
	return c.hooks.OnlineUsers()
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
	c.render(w, r, "channels", map[string]any{
		"User": user, "Rows": rows, "Clouds": clouds,
		"Q": q, "FCloud": fCloud, "FStatus": fStatus,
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
		return "已停用", "muted"
	}
	if a == nil || expVer == 0 || a.AppliedVersion < expVer {
		return "等待 agent 确认", "info"
	}
	if a.AppliedVersion > expVer || a.Status == "degraded" {
		return "配置漂移", "error"
	}
	return "已生效", "success"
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
	c.renderChannelForm(w, r, user, &ch, true, nil, nil, nil, "")
}

func (c *Console) pageChannelEdit(w http.ResponseWriter, r *http.Request, user string) {
	ch, err := c.st.GetChannel(r.Context(), r.URL.Query().Get("cid"))
	if err != nil || ch == nil {
		c.flashErr(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	groups := c.groupNamesByChannel(r.Context())[ch.ChannelID]
	c.renderChannelForm(w, r, user, ch, false, groups, nil, nil, "")
}

// renderChannelForm 渲染通道表单(新增/编辑共用):失败不惩罚人 —— 200 回渲染
// 回填全部已填内容,字段级错误(Errors)就地标红;越白名单未确认时就地展开
// 提升确认卡(ElevateAdds);IP 超出 cap 时展开上机指引卡(CapDeny)。
func (c *Console) renderChannelForm(w http.ResponseWriter, r *http.Request, user string, ch *store.Channel,
	isNew bool, selectedGroups []string, errs map[string]string, elevateAdds []string, capDeny string) {
	clouds, _ := c.st.ListClouds(r.Context())
	c.render(w, r, "channelform", map[string]any{
		"User": user, "Ch": *ch, "IsNew": isNew, "Clouds": clouds,
		"Groups": c.groupChecks(r.Context(), selectedGroups, ch.CloudID),
		"Checks": c.channelChecks(r.Context(), ch, selectedGroups), "AutoCID": c.autoCID(ch.CloudID),
		"Errors": errs, "ElevateAdds": elevateAdds, "CapDeny": capDeny,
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

// notifyChannelsChanged 通知所有在线客户端通道集合有变化(创建/启停/授权/导入),
// 让运行中的员工端重新拉取通道视图;未注入时静默跳过。
func (c *Console) notifyChannelsChanged() {
	if c.hooks.NotifyChannelsChanged != nil {
		c.hooks.NotifyChannelsChanged()
	}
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
	elevate := formValue(r, "elevate") != ""
	selected := r.Form["group"]
	if proto != "udp" {
		proto = "tcp"
	}
	if maxS <= 0 {
		maxS = 4
	}
	if idle <= 0 {
		idle = 1800
	}
	if bw < 0 {
		bw = 0
	}
	all, _ := c.st.ListChannelsAll(ctx)
	if cid == "" {
		cid = nextChannelID(all, cloud)
	}
	ch := &store.Channel{ChannelID: cid, CloudID: cloud, Name: name, Proto: proto,
		Target: target, MaxSessions: maxS, IdleTimeoutS: idle,
		TimeFrom: from, TimeTo: to, BandwidthKBps: bw,
		Enabled: false, CreatedBy: user} // 新通道默认不启用,由管理员显式启用

	// 失败不惩罚人:以下任一不通过都以 200 回渲染本表单,保留全部已填内容。
	errs := map[string]string{}
	if _, _, err := config.ParseWindow(from, to); err != nil {
		errs["window"] = "附加约束不合法: " + err.Error()
	}
	if !strings.HasPrefix(cid, "ch-"+cloud+"-") {
		errs["channel_id"] = fmt.Sprintf("channel_id 必须以 ch-%s- 开头(留空可自动分配)", cloud)
	}
	if !strings.HasPrefix(name, cloud+"-") {
		errs["name"] = fmt.Sprintf("通道名必须以云标识 %s- 为前缀,且全局唯一(跨云同名是连错事故的根源)", cloud)
	}
	// target 三态:已放行直接保存;越白名单未确认 → 就地确认卡;IP 超出 cap → 上机指引卡。
	var capDeny string
	var elevateAdds []string
	if len(errs) == 0 {
		ts, deny := c.targetState(ctx, cloud, target)
		switch {
		case deny != "" && strings.Contains(deny, "cap 只能在 agent 机器上改"):
			capDeny = deny
		case deny != "":
			errs["target"] = deny
		case !ts.InAllowed && !elevate:
			elevateAdds = ts.Adds
		}
	}
	if len(errs) > 0 || capDeny != "" || len(elevateAdds) > 0 {
		c.renderChannelForm(w, r, user, ch, true, selected, errs, elevateAdds, capDeny)
		return
	}
	notes, deny := c.precheckTarget(ctx, user, cloud, target, elevate)
	if deny != "" {
		c.renderChannelForm(w, r, user, ch, true, selected,
			map[string]string{"target": deny}, nil, "")
		return
	}
	if err := c.st.UpsertChannel(ctx, ch); err != nil {
		c.flashErr(w, "创建通道失败: "+err.Error())
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	c.syncChannelGroups(ctx, ch, selected, user)
	_ = c.st.Log(ctx, user, "channel.add", cid, fmt.Sprintf("%s %s max=%d idle=%ds window=%s-%s bw=%dKB/s groups=%v", proto, target, maxS, idle, from, to, bw, selected))
	msgs := append([]string{"通道 " + cid + " 已创建"}, notes...)
	msgs = append(msgs, c.rebuild(ctx, cloud, user)...)
	c.notifyChannelsChanged()
	c.flashOK(w, strings.Join(msgs, "\n"))
	http.Redirect(w, r, "/channel/"+cid+"?tab=config", http.StatusSeeOther)
}

func (c *Console) doChannelEdit(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cid := formValue(r, "channel_id")
	ch, err := c.st.GetChannel(ctx, cid)
	if err != nil || ch == nil {
		c.flashErr(w, "通道不存在: "+cid)
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	name, target := formValue(r, "name"), formValue(r, "target")
	maxS, _ := strconvAtoi(formValue(r, "max_sessions"), ch.MaxSessions)
	idle, _ := strconvAtoi(formValue(r, "idle_timeout_s"), ch.IdleTimeoutS)
	from, to := formValue(r, "time_from"), formValue(r, "time_to")
	bw, _ := strconvAtoi(formValue(r, "bandwidth_kbps"), ch.BandwidthKBps)
	elevate := formValue(r, "elevate") != ""
	selected := r.Form["group"]
	if bw < 0 {
		bw = 0
	}
	if maxS <= 0 {
		maxS = ch.MaxSessions
	}
	if idle <= 0 {
		idle = ch.IdleTimeoutS
	}
	if !strings.HasPrefix(cid, "ch-"+ch.CloudID+"-") {
		cid = ch.ChannelID
	}
	edit := *ch
	edit.Name, edit.Target, edit.MaxSessions, edit.IdleTimeoutS = name, target, maxS, idle
	edit.TimeFrom, edit.TimeTo, edit.BandwidthKBps = from, to, bw

	errs := map[string]string{}
	if _, _, err := config.ParseWindow(from, to); err != nil {
		errs["window"] = "附加约束不合法: " + err.Error()
	}
	if !strings.HasPrefix(name, ch.CloudID+"-") {
		errs["name"] = fmt.Sprintf("通道名必须以云标识 %s- 为前缀,且全局唯一(跨云同名是连错事故的根源)", ch.CloudID)
	}
	var capDeny string
	var elevateAdds []string
	if len(errs) == 0 {
		ts, deny := c.targetState(ctx, ch.CloudID, target)
		switch {
		case deny != "" && strings.Contains(deny, "cap 只能在 agent 机器上改"):
			capDeny = deny
		case deny != "":
			errs["target"] = deny
		case !ts.InAllowed && !elevate && target != ch.Target:
			elevateAdds = ts.Adds
		}
	}
	if len(errs) > 0 || capDeny != "" || len(elevateAdds) > 0 {
		c.renderChannelForm(w, r, user, &edit, false, selected, errs, elevateAdds, capDeny)
		return
	}
	var msgs []string
	if target != ch.Target {
		notes, deny := c.precheckTarget(ctx, user, ch.CloudID, target, elevate)
		if deny != "" {
			c.renderChannelForm(w, r, user, &edit, false, selected,
				map[string]string{"target": deny}, nil, "")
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
	if err := c.st.UpsertChannel(ctx, &edit); err != nil {
		c.flashErr(w, "保存失败: "+err.Error())
		http.Redirect(w, r, "/channels/edit?cid="+urlQuery(cid), http.StatusSeeOther)
		return
	}
	c.syncChannelGroups(ctx, &edit, selected, user)
	if err := c.st.Log(ctx, user, "channel.edit", cid, strings.Join(msgs, "; ")); err != nil {
		c.log.Warn("audit channel.edit", "err", err)
	}
	msgs = append([]string{"通道 " + cid + " 已保存"}, msgs...)
	msgs = append(msgs, c.rebuild(ctx, ch.CloudID, user)...)
	c.flashOK(w, strings.Join(msgs, "\n"))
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
	deployPending := expVer > 0 && (agent == nil || agent.AppliedVersion < expVer)
	c.render(w, r, "channeldetail", map[string]any{
		"User": user, "Ch": ch, "Cloud": cloud,
		"Agent": agent, "ExpVer": expVer, "ExpSha": expSha, "Synced": synced,
		"DeployPending": deployPending,
		"SyncNote":      syncNote, "SyncTone": syncTone, "Conns": conns, "Changes": changes,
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
	case "sessions", "config", "logs", "history", "overview", "whitelist", "package", "naming":
		return t
	}
	return def
}

func (c *Console) doChannelToggle(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cid := formValue(r, "channel_id")
	ch, err := c.st.GetChannel(ctx, cid)
	if err != nil || ch == nil {
		c.flashErr(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	ch.Enabled = !ch.Enabled
	if err := c.st.UpsertChannel(ctx, ch); err != nil {
		c.flashErr(w, "操作失败: "+err.Error())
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
	c.notifyChannelsChanged()
	c.flashOK(w, strings.Join(msgs, "\n"))
	http.Redirect(w, r, "/channel/"+cid+"?tab=config", http.StatusSeeOther)
}

// pageChannelToggle 停用/启用确认页:有影响的操作先看影响面再执行。
func (c *Console) pageChannelToggle(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	ch, err := c.st.GetChannel(ctx, r.PathValue("cid"))
	if err != nil || ch == nil {
		c.flashErr(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	live := 0
	for _, ls := range c.liveSessions() {
		if ls.ChannelID == ch.ChannelID {
			live++
		}
	}
	c.render(w, r, "channeltoggle", map[string]any{
		"User": user, "Ch": ch, "Live": live,
	})
}

// ---- 下发进度(sync.json 轮询端点) ----

func (c *Console) agentOfCloud(ctx context.Context, cloudID string) *store.Agent {
	agents, _ := c.st.ListAgents(ctx)
	for i := range agents {
		if agents[i].CloudID == cloudID {
			return &agents[i]
		}
	}
	return nil
}

func (c *Console) writeSyncJSON(w http.ResponseWriter, ctx context.Context, cloudID string) {
	a := c.agentOfCloud(ctx, cloudID)
	_, _, expVer, _, _ := c.st.LatestConfig(ctx, cloudID)
	var applied uint64
	online, hasAgent, status := false, a != nil, ""
	if a != nil {
		applied = a.AppliedVersion
		online = a.Status == "online"
		status = a.Status
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"exp": expVer, "applied": applied, "online": online, "agent": hasAgent, "status": status,
	})
}

// channelSyncJSON 供通道详情「下发进度」轮询。
func (c *Console) channelSyncJSON(w http.ResponseWriter, r *http.Request, user string) {
	ch, err := c.st.GetChannel(r.Context(), r.PathValue("cid"))
	if err != nil || ch == nil {
		http.Error(w, `{"error":"通道不存在"}`, http.StatusNotFound)
		return
	}
	c.writeSyncJSON(w, r.Context(), ch.CloudID)
}

// agentSyncJSON 供云详情「白名单」保存后的下发进度轮询。
func (c *Console) agentSyncJSON(w http.ResponseWriter, r *http.Request, user string) {
	if c.findCloud(r.Context(), r.PathValue("cloud")) == nil {
		http.Error(w, `{"error":"云不存在"}`, http.StatusNotFound)
		return
	}
	c.writeSyncJSON(w, r.Context(), r.PathValue("cloud"))
}

// agentStatusMap 全量 agent 状态快照:cloudID → agent.Status(无 agent 为 "")。
// 页面渲染与 /clouds/status.json 轮询共用同一口径,保证前后可比。
func (c *Console) agentStatusMap(ctx context.Context) map[string]string {
	clouds, _ := c.st.ListClouds(ctx)
	agents, _ := c.st.ListAgents(ctx)
	m := make(map[string]string, len(clouds))
	for _, cl := range clouds {
		m[cl.ID] = ""
	}
	for i := range agents {
		if _, ok := m[agents[i].CloudID]; ok {
			m[agents[i].CloudID] = agents[i].Status
		}
	}
	return m
}

// agentStatusSnapshot 快照序列化为 JSON,渲染进 [data-agents-watch]。
func (c *Console) agentStatusSnapshot(ctx context.Context) string {
	b, _ := json.Marshal(c.agentStatusMap(ctx))
	return string(b)
}

// agentStatusJSON 供云列表/总览/系统页的 [data-agents-watch] 轮询(5s):
// 任一云 agent 状态与渲染快照不同(上下线、异常、云增删)即整页刷新。
func (c *Console) agentStatusJSON(w http.ResponseWriter, r *http.Request, user string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(c.agentStatusMap(r.Context()))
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
	if strings.HasPrefix(msg, "连接测试通过") {
		c.flashOK(w, msg)
	} else {
		c.flashErr(w, msg)
	}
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
		c.flashOK(w, "会话已断开")
	} else {
		c.flashErr(w, "会话不存在或已结束")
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
	c.render(w, r, "channeldelete", map[string]any{
		"User": user, "Ch": ch,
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
	c.render(w, r, "channeldelete", map[string]any{
		"User": user, "Ch": ch, "Done": true, "Results": results,
	})
}

// doChannelDel 兼容旧入口:无向导,直接软删。
func (c *Console) doChannelDel(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cid := formValue(r, "channel_id")
	ch, _ := c.st.GetChannel(ctx, cid)
	if ch == nil {
		c.flashErr(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	if c.hooks.KickChannel != nil {
		c.hooks.KickChannel(cid, "通道删除")
	}
	if err := c.st.SoftDeleteChannel(ctx, cid); err != nil {
		c.flashErr(w, "删除失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "channel.delete", cid, "通道名永久占用")
		c.notifyChannelsChanged()
		c.flashOK(w, "通道 "+cid+" 已软删(名称永久占用)")
	}
	http.Redirect(w, r, "/channels", http.StatusSeeOther)
}

// ---- 白名单(云详情 → 白名单 tab,全平台唯一编辑处) ----

func (c *Console) doPolicy(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloud := formValue(r, "cloud")
	cloudRow := c.findCloud(ctx, cloud)
	if cloudRow == nil {
		c.flashErr(w, "云不存在: "+cloud)
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	cidrs := splitList(formValue(r, "cidrs"))
	ports := parsePorts(formValue(r, "ports"))
	back := "/agent/" + cloud + "?tab=whitelist"
	cur, _ := c.st.GetCloudPolicy(ctx, cloud)
	// 空提交守卫:非空白名单的清空必须显式确认(confirm_clear 字段保留)。
	if len(cidrs) == 0 && len(ports) == 0 && formValue(r, "confirm_clear") == "" {
		if len(cur.AllowedCIDRs) > 0 || len(cur.AllowedPorts) > 0 {
			c.flash(w, "检测到空提交且当前白名单非空:为防误清空未保存;确认要清空请点「确认清空并保存」")
			http.Redirect(w, r, back+"&confirm_empty=1", http.StatusSeeOther)
			return
		}
	}
	// allowed ⊆ cap;违规时回渲染本页,保留提交值并给出超限条目。
	var over []string
	capSet, capErr := policy.New(cloudRow.CapCIDRs, nil)
	if capErr == nil && !capSet.Empty() {
		for _, s := range cidrs {
			one, err := policy.New([]string{s}, nil)
			if err != nil {
				c.flashErr(w, "allowed_cidrs 不是合法 CIDR: "+s)
				http.Redirect(w, r, back, http.StatusSeeOther)
				return
			}
			if !policy.CIDRSubset(one, capSet) {
				over = append(over, s)
			}
		}
	}
	if len(over) > 0 {
		c.renderAgentPage(w, r, user, cloud, map[string]any{
			"Tab":         "whitelist",
			"PolicyErr":   "以下条目超出 cap(" + strings.Join(cloudRow.CapCIDRs, ", ") + "),allowed 只能是 cap 的子集(cap 只能上机改):" + strings.Join(over, "、"),
			"PolicyCIDRs": strings.Join(cidrs, ", "),
			"PolicyPorts": joinPorts(ports),
		})
		return
	}
	next := store.CloudPolicy{AllowedCIDRs: cidrs, AllowedPorts: ports}
	if err := c.st.SetCloudPolicy(ctx, cloud, next); err != nil {
		c.flashErr(w, "保存失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "policy.set", cloud, fmt.Sprintf("cidrs=%v ports=%v", cidrs, ports))
		msgs := []string{"云 " + cloud + " 白名单已保存"}
		msgs = append(msgs, c.rebuild(ctx, cloud, user)...)
		c.flashOK(w, strings.Join(msgs, "\n"))
	}
	http.Redirect(w, r, back+"&deployed=1", http.StatusSeeOther)
}

func splitList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" && !slices.Contains(out, x) {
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
		if _, err := fmt.Sscanf(x, "%d", &n); err == nil && n > 0 && n < 65536 && !slices.Contains(out, uint16(n)) {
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

// ---- S11 云列表 / 接入向导 ----

// cloudRow 是 S11 云列表行:状态徽标(在线/等待上线/未装机)+ cap/白名单计数,机器串退场。
type cloudRow struct {
	Cloud      store.Cloud
	Agent      *store.Agent
	Status     string
	Tone       string
	AgentID    string
	WlCIDRs    int
	WlPorts    int
	Enabled    int
	Total      int
	Incomplete bool // 未完成接入(缺网络/白名单/物料/未上线),行内给「继续接入」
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
		ag := agentByCloud[cl.ID]
		row := cloudRow{Cloud: cl, Agent: ag, AgentID: cloudAgentID(cl.ID),
			WlCIDRs: len(pol.AllowedCIDRs), WlPorts: len(pol.AllowedPorts)}
		switch {
		case ag == nil:
			row.Status, row.Tone = "未装机", "muted"
		case ag.Status == "online":
			row.Status, row.Tone = "在线", "ok"
		case ag.Status == "degraded":
			row.Status, row.Tone = "异常", "error"
		default:
			row.Status, row.Tone = "等待上线", "info"
		}
		row.Incomplete = len(cl.CapCIDRs) == 0 || ag == nil || ag.Status != "online"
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
	c.render(w, r, "clouds", map[string]any{
		"User": user, "Rows": rows,
		"AgentStatusJSON": c.agentStatusSnapshot(ctx),
	})
}

func joinPorts(ps []uint16) string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, fmt.Sprint(p))
	}
	return strings.Join(out, ",")
}

// ---- 接入向导 /clouds/new:五步,每步独立 POST 即时落库,中断后「继续接入」恢复 ----

// wizardStep 依据现有数据判定向导当前步:行存在=步1+2(网络缺失回2)、policy 有值=步3、
// agent 存在=步4、agent 在线=步5 完成。complete 表示接入全部完成。
func wizardStep(cloud *store.Cloud, agent *store.Agent, pol store.CloudPolicy) (int, bool) {
	if cloud == nil {
		return 1, false
	}
	if len(cloud.CapCIDRs) == 0 {
		return 2, false
	}
	if len(pol.AllowedCIDRs) == 0 && len(pol.AllowedPorts) == 0 {
		return 3, false
	}
	if agent == nil {
		return 4, false
	}
	if agent.Status != "online" {
		return 5, false
	}
	return 5, true
}

// renderCloudWizard 渲染向导页;cloudID 为空表示全新登记(步1)。extra 覆盖默认数据。
func (c *Console) renderCloudWizard(w http.ResponseWriter, r *http.Request, user, cloudID string, step int, extra map[string]any) {
	ctx := r.Context()
	var cloud *store.Cloud
	if cloudID != "" {
		cloud = c.findCloud(ctx, cloudID)
	}
	var agent *store.Agent
	var agentsOf []store.Agent
	agents, _ := c.st.ListAgents(ctx)
	for i := range agents {
		if agents[i].CloudID == cloudID {
			agentsOf = append(agentsOf, agents[i])
			if agent == nil {
				agent = &agents[i]
			}
		}
	}
	pol, _ := c.st.GetCloudPolicy(ctx, cloudID)
	var caps []string
	agentID, image := "", c.agentImage
	agentPort := "443"
	if cloud != nil {
		caps = cloud.CapCIDRs
		agentID = cloudAgentID(cloudID)
		agentPort = endpointPort(cloud.Endpoint)
	}
	var pkg *packageResult
	if tok := formValue(r, "token"); tok != "" && cloud != nil {
		pkg = &packageResult{Token: tok, Archive: formValue(r, "archive"),
			Manifest: formValue(r, "manifest"), Link: "/package/" + tok, Expires: "24 小时",
			Listen: "0.0.0.0:" + agentPort}
		if agent != nil {
			pkg.AgentID = cloudAgentID(cloudID)
			pkg.Fingerprint = agent.CertFP
		}
	}
	data := map[string]any{
		"User": user, "Cloud": cloud, "Agent": agent, "Agents": agentsOf,
		"Stats": statsOf(agent), "Policy": pol, "Cap": caps, "Pkg": pkg,
		"Step": step, "AgentID": agentID, "AgentVersion": buildinfo.Version,
		"Image": image, "Errors": map[string]string{}, "AgentBuild": c.agentBuild,
		"AgentPort": agentPort,
	}
	for k, v := range extra {
		data[k] = v
	}
	c.render(w, r, "cloudwizard", data)
}

func (c *Console) pageCloudWizard(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "cloud")
	if id == "" {
		c.renderCloudWizard(w, r, user, "", 1, nil)
		return
	}
	cloud := c.findCloud(ctx, id)
	if cloud == nil {
		c.flashErr(w, "云不存在: "+id)
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	agent := c.agentOfCloud(ctx, id)
	pol, _ := c.st.GetCloudPolicy(ctx, id)
	step, complete := wizardStep(cloud, agent, pol)
	// 物料已生成(token 还在 URL 上)但 agent 未上线时,直接落到步5 等待上线。
	if agent == nil && step <= 4 && formValue(r, "token") != "" {
		step, complete = 5, false
	}
	c.renderCloudWizard(w, r, user, id, step, map[string]any{"Complete": complete})
}

// doWizardIdentity 步1 云身份:登记一行,redirect 进步2;失败 200 回渲染保留输入。
func (c *Console) doWizardIdentity(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "id")
	display := formValue(r, "display")
	account := formValue(r, "account")
	if display == "" {
		display = id
	}
	if !cloudIDRe.MatchString(id) {
		c.renderCloudWizard(w, r, user, "", 1, map[string]any{
			"Errors": map[string]string{"id": "云标识必须小写字母开头、1-8 位字母数字(如 a、b、c1)"},
			"FormID": id, "FormDisplay": display, "FormAccount": account,
		})
		return
	}
	clouds, _ := c.st.ListClouds(ctx)
	for _, cl := range clouds {
		if cl.ID == id {
			c.renderCloudWizard(w, r, user, "", 1, map[string]any{
				"Errors": map[string]string{"id": "云 " + id + " 已登记,拒绝重复登记(重复会覆盖显示名与 cap);如需重来,请先在云列表「清理」该云,再换新标识重登记"},
				"FormID": id, "FormDisplay": display, "FormAccount": account,
			})
			return
		}
	}
	if err := c.st.UpsertCloud(ctx, id, display); err != nil {
		c.renderCloudWizard(w, r, user, "", 1, map[string]any{
			"Errors": map[string]string{"id": "登记失败: " + err.Error() + "(标识清理后永久占用,不可复用)"},
			"FormID": id, "FormDisplay": display, "FormAccount": account,
		})
		return
	}
	_ = c.st.SetCloudMeta(ctx, id, account, "")
	_ = c.st.Log(ctx, user, "cloud.add", id, fmt.Sprintf("display=%q account=%q(向导步1)", display, account))
	http.Redirect(w, r, "/clouds/new?cloud="+urlQuery(id), http.StatusSeeOther)
}

// doWizardNetwork 步2 网络:cap(网段上限)+ endpoint。
func (c *Console) doWizardNetwork(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "cloud")
	cloud := c.findCloud(ctx, id)
	if cloud == nil {
		c.flashErr(w, "云不存在: "+id)
		http.Redirect(w, r, "/clouds/new", http.StatusSeeOther)
		return
	}
	capRaw := formValue(r, "cap")
	endpoint := formValue(r, "endpoint")
	var caps []string
	for _, s := range splitList(capRaw) {
		if _, _, err := net.ParseCIDR(s); err != nil {
			c.renderCloudWizard(w, r, user, id, 2, map[string]any{
				"Errors": map[string]string{"cap": "cap 网段不是合法 CIDR: " + s},
			})
			return
		}
		caps = append(caps, s)
	}
	if len(caps) == 0 {
		c.renderCloudWizard(w, r, user, id, 2, map[string]any{
			"Errors": map[string]string{"cap": "请填本云 VPC 网段 cap(如 192.168.0.0/16);allowed 白名单只能是它的子集"},
		})
		return
	}
	if endpoint != "" {
		if host, _, err := net.SplitHostPort(endpoint); err != nil || host == "" {
			c.renderCloudWizard(w, r, user, id, 2, map[string]any{
				"Errors": map[string]string{"endpoint": "endpoint 格式应为 公网IP:端口"},
			})
			return
		}
		if _, ok := parseEndpointPort(endpoint); !ok {
			c.renderCloudWizard(w, r, user, id, 2, map[string]any{
				"Errors": map[string]string{"endpoint": "endpoint 端口应为 1-65535"},
			})
			return
		}
	}
	if err := c.st.SetCloudCap(ctx, id, caps); err != nil {
		c.flashErr(w, "写 cap 失败: "+err.Error())
		http.Redirect(w, r, "/clouds/new?cloud="+urlQuery(id), http.StatusSeeOther)
		return
	}
	_ = c.st.SetCloudMeta(ctx, id, cloud.Account, endpoint)
	_ = c.st.Log(ctx, user, "cloud.cap", id, fmt.Sprintf("cap=%v endpoint=%q(向导步2)", caps, endpoint))
	http.Redirect(w, r, "/clouds/new?cloud="+urlQuery(id), http.StatusSeeOther)
}

// doWizardPolicy 步3 初始白名单:校验 ⊆ cap 后落库,再进发物料。
func (c *Console) doWizardPolicy(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "cloud")
	cloud := c.findCloud(ctx, id)
	if cloud == nil {
		c.flashErr(w, "云不存在: "+id)
		http.Redirect(w, r, "/clouds/new", http.StatusSeeOther)
		return
	}
	cidrs := splitList(formValue(r, "cidrs"))
	ports := parsePorts(formValue(r, "ports"))
	var over []string
	capSet, capErr := policy.New(cloud.CapCIDRs, nil)
	for _, s := range cidrs {
		one, err := policy.New([]string{s}, nil)
		if err != nil {
			c.renderCloudWizard(w, r, user, id, 3, map[string]any{
				"Errors": map[string]string{"cidrs": "allowed_cidrs 不是合法 CIDR: " + s},
			})
			return
		}
		if capErr == nil && !capSet.Empty() && !policy.CIDRSubset(one, capSet) {
			over = append(over, s)
		}
	}
	if len(over) > 0 {
		c.renderCloudWizard(w, r, user, id, 3, map[string]any{
			"Errors": map[string]string{"cidrs": "以下条目超出 cap(" + strings.Join(cloud.CapCIDRs, ", ") + "),allowed 只能是 cap 的子集:" + strings.Join(over, "、")},
		})
		return
	}
	if err := c.st.SetCloudPolicy(ctx, id, store.CloudPolicy{AllowedCIDRs: cidrs, AllowedPorts: ports}); err != nil {
		c.flashErr(w, "保存失败: "+err.Error())
		http.Redirect(w, r, "/clouds/new?cloud="+urlQuery(id), http.StatusSeeOther)
		return
	}
	_ = c.st.Log(ctx, user, "policy.set", id, fmt.Sprintf("cidrs=%v ports=%v(向导步3 初始白名单)", cidrs, ports))
	http.Redirect(w, r, "/clouds/new?cloud="+urlQuery(id), http.StatusSeeOther)
}

// wizardStatusJSON 步5 等待上线的轮询端点:{exists,agent,online,hasPolicy}。
func (c *Console) wizardStatusJSON(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "cloud")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	cloud := c.findCloud(ctx, id)
	if cloud == nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"exists": false})
		return
	}
	agent := c.agentOfCloud(ctx, id)
	pol, _ := c.st.GetCloudPolicy(ctx, id)
	status := ""
	if agent != nil {
		status = agent.Status
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"exists": true, "agent": agent != nil,
		"online": agent != nil && agent.Status == "online",
		"status": status, "hasPolicy": len(pol.AllowedCIDRs) > 0 || len(pol.AllowedPorts) > 0,
	})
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
				c.flash(w, "cap 网段不是合法 CIDR: "+s)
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
				c.flash(w, "cap 网段不是合法 CIDR: "+err.Error())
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

// pageCloudDelete 清理云 L2 确认页:列出阻断项(未删除通道),需输名确认。
func (c *Console) pageCloudDelete(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := r.PathValue("cloud")
	cloud := c.findCloud(ctx, id)
	if cloud == nil {
		c.flashErr(w, "云不存在: "+id)
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	var blockers []store.Channel
	channels, _ := c.st.ListChannels(ctx)
	for _, ch := range channels {
		if ch.CloudID == id {
			blockers = append(blockers, ch)
		}
	}
	c.render(w, r, "clouddelete", map[string]any{
		"User": user, "Cloud": cloud, "Blockers": blockers,
		"HadAgent": c.agentOfCloud(ctx, id) != nil,
	})
}

func (c *Console) doCloudDel(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id := formValue(r, "id")
	if c.findCloud(ctx, id) == nil {
		c.flashErr(w, "云不存在: "+id)
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	// L2 输名确认:清理不可逆(标识永久占用),必须显式输入云标识。
	if formValue(r, "confirm") != id {
		c.flashErr(w, "请输入云标识 "+id+" 以确认清理")
		http.Redirect(w, r, "/clouds/del/"+urlQuery(id), http.StatusSeeOther)
		return
	}
	hadAgent, err := c.st.SoftDeleteCloud(ctx, id)
	if err != nil {
		c.flashErr(w, "清理失败: "+err.Error())
		http.Redirect(w, r, "/clouds", http.StatusSeeOther)
		return
	}
	if hadAgent && c.hooks.AgentStop != nil {
		c.hooks.AgentStop(id)
	}
	_ = c.st.Log(ctx, user, "cloud.del", id, "软删;标识永久占用不可复用;agent 随云清理;历史日志保留")
	if hadAgent {
		c.flashOK(w, "云 "+id+" 已清理(软删):标识永久占用不可复用;该云 agent 登记一并移除;历史日志仍按标识保留")
	} else {
		c.flashOK(w, "云 "+id+" 已清理(软删):标识永久占用不可复用;历史日志仍按标识保留")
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
	ok := false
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
		ok = true
	} else {
		msg = fmt.Sprintf("连接测试失败:云 %s %s", id, res.Msg)
	}
	_ = c.st.Log(ctx, user, "cloud.test", id, msg)
	if ok {
		c.flashOK(w, msg)
	} else {
		c.flashErr(w, msg)
	}
	http.Redirect(w, r, "/clouds", http.StatusSeeOther)
}

// ---- S9/S10 agent 与安装物料 ----

type packageResult struct {
	Token, Archive, Manifest, Link string
	AgentID, Fingerprint           string
	Listen                         string // agent 监听地址(0.0.0.0:<port>)
	Expires                        string
}

// parseEndpointPort 解析 endpoint 的端口;非法或 0 返回 ok=false。
func parseEndpointPort(endpoint string) (uint16, bool) {
	_, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return 0, false
	}
	return uint16(n), true
}

// endpointPort 返回页面应显示的 agent 监听端口:与 endpoint 一致,缺省 443。
func endpointPort(endpoint string) string {
	if p, ok := parseEndpointPort(endpoint); ok {
		return strconv.Itoa(int(p))
	}
	return "443"
}

// agentChannelRow 云详情页内嵌的该云通道行(白名单影响面 / 命名与清理阻断项)。
type agentChannelRow struct {
	Ch     store.Channel
	Status string
	Tone   string
}

// capMismatchView 描述“allowed 超出 agent 本地 cap”的诊断:这时下发必被
// agent 以 allowed-subset-cap 拒收,概览页直接给出上机修复命令。
type capMismatchView struct {
	AgentCap []string
	Allowed  []string
	Missing  []string
	FixCmd   string
}

// capMismatchOf 计算两端 cap 差异;老 agent 不上报 cap 时返回 nil(不做判断)。
func capMismatchOf(cloud *store.Cloud, pol store.CloudPolicy, agent *store.Agent) *capMismatchView {
	if cloud == nil || agent == nil || len(pol.AllowedCIDRs) == 0 {
		return nil
	}
	agentCap := agent.Stats().CapCIDRs
	if len(agentCap) == 0 {
		return nil
	}
	ac, err := policy.New(agentCap, nil)
	if err != nil {
		return nil
	}
	var missing []string
	for _, s := range pol.AllowedCIDRs {
		one, err := policy.New([]string{s}, nil)
		if err != nil || policy.CIDRSubset(one, ac) {
			continue
		}
		missing = append(missing, s)
	}
	if len(missing) == 0 {
		return nil
	}
	return &capMismatchView{
		AgentCap: agentCap,
		Allowed:  pol.AllowedCIDRs,
		Missing:  missing,
		FixCmd:   "docker compose exec zz-agent zz-agent agent cap set " + strings.Join(cloud.CapCIDRs, ",") + " && docker compose restart zz-agent",
	}
}

// renderAgentPage 渲染云详情 4-tab 页;extra 覆盖默认数据(回填/回显/指定 tab)。
func (c *Console) renderAgentPage(w http.ResponseWriter, r *http.Request, user, cloudID string, extra map[string]any) {
	ctx := r.Context()
	clouds, _ := c.st.ListClouds(ctx)
	var cloud *store.Cloud
	for i := range clouds {
		if clouds[i].ID == cloudID {
			cloud = &clouds[i]
		}
	}
	if cloud == nil {
		c.flashErr(w, "云不存在: "+cloudID)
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
	agentPort := endpointPort(cloud.Endpoint)
	if tok := formValue(r, "token"); tok != "" {
		pkg = &packageResult{Token: tok, Archive: formValue(r, "archive"),
			Manifest: formValue(r, "manifest"), Link: "/package/" + tok, Expires: "24 小时",
			Listen: "0.0.0.0:" + agentPort}
		if agent != nil {
			pkg.AgentID = cloudAgentID(cloudID)
			pkg.Fingerprint = agent.CertFP
		}
	}
	// 该云通道(白名单影响面与清理阻断项共用),状态口径与通道列表一致。
	var chRows []agentChannelRow
	_, _, expVer, _, _ := c.st.LatestConfig(ctx, cloudID)
	channels, _ := c.st.ListChannels(ctx)
	for _, ch := range channels {
		if ch.CloudID == cloudID {
			label, tone := channelStatus(ch, agent, expVer)
			chRows = append(chRows, agentChannelRow{Ch: ch, Status: label, Tone: tone})
		}
	}
	deployPending := expVer > 0 && (agent == nil || agent.AppliedVersion < expVer)
	data := map[string]any{
		"User": user, "Cloud": cloud, "Agent": agent,
		"Stats": statsOf(agent), "Policy": pol, "Cap": cloud.CapCIDRs,
		"Agents": agentsOf, "Alerts": cloudAlerts, "Pkg": pkg,
		"TunnelPin": c.sg.TunnelPin().Colons(), "SignPub": c.sg.ConfigPubHex(),
		"AgentID": cloudAgentID(cloudID), "AgentVersion": buildinfo.Version,
		"Image":        c.agentImage,
		"AgentBuild":   c.agentBuild,
		"AgentPort":    agentPort,
		"Tab":          tabOf(r, "overview"),
		"ChChannels":   chRows,
		"ConfirmEmpty": formValue(r, "confirm_empty") != "",
		"Deployed":     formValue(r, "deployed") != "",
		// agent 非在线时头部状态行挂 data-wait-online,5s 轮询,上线即整页刷新。
		"WaitOnline":    agent == nil || agent.Status != "online",
		"DeployPending": deployPending,
		"CapMismatch":   capMismatchOf(cloud, pol, agent),
	}
	for k, v := range extra {
		data[k] = v
	}
	c.render(w, r, "agent", data)
}

func (c *Console) pageAgent(w http.ResponseWriter, r *http.Request, user string) {
	c.renderAgentPage(w, r, user, r.PathValue("cloud"), nil)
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
	// back=返回页:向导步4 出物料后回到向导;默认回云详情安装与升级 tab。
	// 白名单不在出物料表单里:向导步3 / 白名单 tab 落库,物料不含 allowed。
	back := "/agent/" + cloudID + "?tab=package"
	if b := formValue(r, "back"); b == "/clouds/new" {
		back = "/clouds/new?cloud=" + urlQuery(cloudID)
	}
	if c.hooks.BuildPackage == nil {
		c.flashErr(w, "服务端未接入安装物料生成")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	token, archive, manifest, err := c.hooks.BuildPackage(cloudID, tag, endpoint)
	if err != nil {
		c.flashErr(w, "生成安装物料失败: "+err.Error())
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	_ = c.st.Log(ctx, user, "agent.package", cloudID, fmt.Sprintf("tag=%s endpoint=%s recipient=%q", tag, endpoint, recipient))
	// 结果卡承载(不走 flash):一次性链接在结果卡独立展示、可单独复制。
	q := url.QueryEscape(token)
	http.Redirect(w, r, back+("&token="+q+"&archive="+url.QueryEscape(archive)+"&manifest="+url.QueryEscape(manifest)), http.StatusSeeOther)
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
	joined := strings.Join(msgs, "\n")
	if strings.Contains(joined, "失败") {
		c.flashErr(w, joined)
	} else {
		c.flashOK(w, joined)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// clientPackage 是 /download 列出的一款员工端安装包及其校验值。
type clientPackage struct {
	Name     string
	Platform string
	Size     int64
	SHA256   string
	ModTime  time.Time
}

// listClientPackages 扫描发布目录(client.ReleaseDir),列出可下载的安装包。
// 目录为空/未配置时返回 nil,页面据此显示回退文案。
func (c *Console) listClientPackages() []clientPackage {
	if c.client.ReleaseDir == "" {
		return nil
	}
	ents, err := os.ReadDir(c.client.ReleaseDir)
	if err != nil {
		return nil
	}
	var out []clientPackage
	for _, e := range ents {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		lower := strings.ToLower(e.Name())
		if strings.HasSuffix(lower, ".sha256") || strings.HasSuffix(lower, ".txt") || strings.HasSuffix(lower, ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, clientPackage{
			Name:     e.Name(),
			Platform: platformOf(e.Name()),
			Size:     info.Size(),
			SHA256:   c.packageSHA(e.Name()),
			ModTime:  info.ModTime(),
		})
	}
	slices.SortFunc(out, func(a, b clientPackage) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// packageSHA 优先读同名 .sha256 旁注(发布流程生成为「<hex>  <file>」),
// 没有再流式计算,避免每次渲染都全量读取大安装包。
func (c *Console) packageSHA(name string) string {
	if b, err := os.ReadFile(filepath.Join(c.client.ReleaseDir, name+".sha256")); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			return strings.ToLower(f[0])
		}
	}
	f, err := os.Open(filepath.Join(c.client.ReleaseDir, name))
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func platformOf(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "mac") || strings.Contains(n, "darwin") || strings.HasSuffix(n, ".dmg") || strings.HasSuffix(n, ".pkg"):
		return "macOS"
	case strings.Contains(n, "win") || strings.HasSuffix(n, ".exe") || strings.HasSuffix(n, ".msi"):
		return "Windows"
	case strings.Contains(n, "linux") || strings.HasSuffix(n, ".deb") || strings.HasSuffix(n, ".rpm") || strings.HasSuffix(n, ".appimage"):
		return "Linux"
	default:
		return "其它"
	}
}

func (c *Console) pageDownload(w http.ResponseWriter, r *http.Request, user string) {
	c.render(w, r, "download", map[string]any{
		"User":              user,
		"ClientPackages":    c.listClientPackages(),
		"ClientAddr":        c.clientAddrFor(r),
		"ClientDownloadURL": strings.TrimSpace(c.client.DownloadURL),
		"TunnelPin":         c.sg.TunnelPin().Colons(),
		"CertQuota":         c.certQuota(),
	})
}

// getClientFile 下载发布目录下的单个安装包/校验文件(管理员入口)。
func (c *Console) getClientFile(w http.ResponseWriter, r *http.Request, _ string) {
	c.serveClientFile(w, r, r.PathValue("file"))
}

// getUpdateManifest 公开返回自更新清单 latest.json;未发布则 404。
// 清单与安装包都从 client_release_dir 读出,由发布流程写入。
func (c *Console) getUpdateManifest(w http.ResponseWriter, r *http.Request) {
	if c.client.ReleaseDir == "" {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(filepath.Join(c.client.ReleaseDir, "latest.json"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// getUpdateFile 公开下载发布目录里的安装包(与 /download/client 共用路径防护)。
func (c *Console) getUpdateFile(w http.ResponseWriter, r *http.Request) {
	c.serveClientFile(w, r, r.PathValue("file"))
}

// serveClientFile 校验文件名并输出发布目录下的单个文件(filepath.Base 防路径穿越)。
func (c *Console) serveClientFile(w http.ResponseWriter, r *http.Request, name string) {
	if c.client.ReleaseDir == "" || name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		http.NotFound(w, r)
		return
	}
	lower := strings.ToLower(name)
	okSuffix := false
	for _, s := range []string{".dmg", ".pkg", ".exe", ".msi", ".deb", ".rpm", ".appimage", ".zip", ".tar.gz", ".sha256", ".txt"} {
		if strings.HasSuffix(lower, s) {
			okSuffix = true
			break
		}
	}
	if !okSuffix {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(c.client.ReleaseDir, name)
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeContent(w, r, name, st.ModTime(), f)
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
