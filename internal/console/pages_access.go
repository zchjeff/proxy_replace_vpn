//go:build !agent && !client

package console

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"zz/internal/authn"
	"zz/internal/passpolicy"
	"zz/internal/store"
)

// ---- S7 授权矩阵 ----

type matrixGroup struct {
	ID      int64
	Name    string
	Cells   []matrixCell
	Members []string
	Grants  []string
}

type matrixCell struct {
	ChannelRowID int64
	Checked      bool
}

func (c *Console) matrix(ctx context.Context) ([]matrixGroup, []store.Channel) {
	groups, _ := c.st.ListGroups(ctx)
	channels, _ := c.st.ListChannels(ctx)
	var out []matrixGroup
	for _, g := range groups {
		granted, _ := c.st.GroupGrants(ctx, g.ID)
		set := map[string]bool{}
		for _, cid := range granted {
			set[cid] = true
		}
		members, _ := c.st.GroupMembers(ctx, g.ID)
		mg := matrixGroup{ID: g.ID, Name: g.Name, Members: members, Grants: granted}
		for _, ch := range channels {
			mg.Cells = append(mg.Cells, matrixCell{ChannelRowID: ch.ID, Checked: set[ch.ChannelID]})
		}
		out = append(out, mg)
	}
	return out, channels
}

// grantsGroupView 是授权矩阵页「组」卡片的展示模型:除组名外预生成删除确认文案,
// 让确认框能具体列出受影响的通道名与成员数(模板里拼 JS 字符串不便,故在 Go 侧算好)。
type grantsGroupView struct {
	ID            int64
	Name          string
	Grants        []string // 该组已授权的通道 channel_id
	Members       []string
	DeleteConfirm string
}

func (c *Console) pageGrants(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	mg, channels := c.matrix(ctx)
	nameByCID := map[string]string{}
	for _, ch := range channels {
		nameByCID[ch.ChannelID] = ch.Name
	}
	views := make([]grantsGroupView, 0, len(mg))
	for _, g := range mg {
		names := make([]string, 0, len(g.Grants))
		for _, cid := range g.Grants {
			if n := nameByCID[cid]; n != "" {
				names = append(names, n)
			} else {
				names = append(names, cid)
			}
		}
		confirmMsg := fmt.Sprintf("删除组「%s」将撤销 %d 个通道授权并移出 %d 名成员,且不可恢复。确认?",
			g.Name, len(g.Grants), len(g.Members))
		if len(names) > 0 {
			confirmMsg = fmt.Sprintf("删除组「%s」将撤销以下 %d 个通道的授权:%s;并移出 %d 名成员。若某通道仅靠此组授权,删除后将无人可用。确认?",
				g.Name, len(g.Grants), strings.Join(names, "、"), len(g.Members))
		}
		views = append(views, grantsGroupView{
			ID: g.ID, Name: g.Name, Grants: g.Grants, Members: g.Members, DeleteConfirm: confirmMsg,
		})
	}
	c.render(w, r, "grants", map[string]any{
		"User": user, "Matrix": mg, "Channels": channels, "Groups": views,
	})
}

func (c *Console) doGrantMatrix(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	_ = r.ParseForm()
	selected := map[string]bool{}
	for _, v := range r.Form["cell"] {
		selected[v] = true
	}
	mg, channels := c.matrix(ctx)
	byRow := map[int64]string{}
	for _, ch := range channels {
		byRow[ch.ID] = ch.ChannelID
	}
	for _, g := range mg {
		for _, cell := range g.Cells {
			key := fmt.Sprintf("%d|%d", g.ID, cell.ChannelRowID)
			want := selected[key]
			if want == cell.Checked {
				continue
			}
			cid := byRow[cell.ChannelRowID]
			if want {
				if err := c.st.Grant(ctx, g.ID, cell.ChannelRowID); err == nil {
					_ = c.st.Log(ctx, user, "grant.add", cid, "组 "+g.Name)
				}
			} else {
				if err := c.st.Revoke(ctx, g.ID, cell.ChannelRowID); err == nil {
					_ = c.st.Log(ctx, user, "grant.revoke", cid, "组 "+g.Name)
					// 撤授权立即断开该组成员在此通道上的存量会话。
					if c.hooks.KickUserChannel != nil {
						members, _ := c.st.GroupMembers(ctx, g.ID)
						for _, name := range members {
							if u, _ := c.st.UserByName(ctx, name); u != nil {
								c.hooks.KickUserChannel(u.ID, cid, "权限吊销")
							}
						}
					}
				}
			}
		}
	}
	c.flashOK(w, "授权矩阵已更新(立即生效,已留痕)")
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

func (c *Console) pageUsers(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	tab := formValue(r, "tab")
	if tab != "matrix" && tab != "derive" {
		tab = "users"
	}
	users, _ := c.st.ListUsers(ctx)
	online := c.onlineUsers()
	type userRow struct {
		U      store.User
		Groups []string
		Online bool
		Certs  int
	}
	var rows []userRow
	for _, u := range users {
		groups, _ := c.st.UserGroupNames(ctx, u.ID)
		certs, _ := c.st.CountClientCerts(ctx, u.ID)
		rows = append(rows, userRow{U: u, Groups: groups, Online: online[u.Name] > 0, Certs: certs})
	}
	data := map[string]any{"User": user, "Tab": tab, "Rows": rows}
	switch tab {
	case "matrix":
		mg, channels := c.matrix(ctx)
		data["Matrix"], data["Channels"] = mg, channels
	case "derive":
		target := formValue(r, "target")
		if target == "" && len(users) > 0 {
			target = users[0].Name
		}
		data["Target"] = target
		data["Derive"] = c.derive(ctx, target)
		data["Channels"] = mustChannels(ctx, c.st)
	}
	c.render(w, r, "users", data)
}

type deriveView struct {
	User      string
	Groups    []string
	ViaGroup  []deriveLine
	Personal  []string
	Available []string
}

type deriveLine struct {
	Group   string
	Channel string
}

func (c *Console) derive(ctx context.Context, name string) *deriveView {
	u, _ := c.st.UserByName(ctx, name)
	if u == nil {
		return nil
	}
	dv := &deriveView{User: u.Name}
	dv.Groups, _ = c.st.UserGroupNames(ctx, u.ID)
	groups, _ := c.st.ListGroups(ctx)
	for _, g := range groups {
		if !contains(dv.Groups, g.Name) {
			continue
		}
		ids, _ := c.st.GroupGrants(ctx, g.ID)
		for _, cid := range ids {
			dv.ViaGroup = append(dv.ViaGroup, deriveLine{Group: g.Name, Channel: cid})
			if !contains(dv.Available, cid) {
				dv.Available = append(dv.Available, cid)
			}
		}
	}
	dv.Personal, _ = c.st.ListUserGrants(ctx, u.ID)
	for _, cid := range dv.Personal {
		if !contains(dv.Available, cid) {
			dv.Available = append(dv.Available, cid)
		}
	}
	return dv
}

func (c *Console) pageUserEdit(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	u, _ := c.st.UserByName(ctx, formValue(r, "name"))
	if u == nil {
		c.flashErr(w, "用户不存在")
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	groups, _ := c.st.ListGroups(ctx)
	member, _ := c.st.UserGroupNames(ctx, u.ID)
	channels, _ := c.st.ListChannels(ctx)
	personal, _ := c.st.ListUserGrants(ctx, u.ID)
	certs, _ := c.st.ListClientCerts(ctx, u.ID)
	type gc struct {
		ID      int64
		Name    string
		Checked bool
	}
	type cc struct {
		ChannelID string
		Name      string
		Checked   bool
	}
	var gcs []gc
	for _, g := range groups {
		gcs = append(gcs, gc{ID: g.ID, Name: g.Name, Checked: contains(member, g.Name)})
	}
	var ccs []cc
	for _, ch := range channels {
		ccs = append(ccs, cc{ChannelID: ch.ChannelID, Name: ch.Name, Checked: contains(personal, ch.ChannelID)})
	}
	c.render(w, r, "useredit", map[string]any{
		"User": user, "U": u, "Groups": gcs,
		"Channels": ccs, "Certs": certs,
		"CertQuota": c.certQuota(),
	})
}

// userBundle 生成并下载该员工的接入配置(纯文本:服务器地址、指纹两种形态、
// 可下载安装包与校验值、三步使用说明)。客户端配置不含私钥,故不走一次性 token。
func (c *Console) userBundle(w http.ResponseWriter, r *http.Request, user string) {
	u, _ := c.st.UserByName(r.Context(), formValue(r, "name"))
	if u == nil {
		c.flashErr(w, "用户不存在")
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	pin := c.sg.TunnelPin()
	addr := c.clientAddrFor(r)
	if addr == "" {
		addr = "(未配置:请在 server.yaml 设置 console.client_addr)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ZZ 内网服务接入配置\n\n账号: %s\n服务器地址: %s\n服务器指纹(SHA-256): %s\n服务器指纹(带冒号): %s\n\n",
		u.Name, addr, pin, pin.Colons())
	downloadURL := strings.TrimSpace(c.client.DownloadURL)
	external := downloadURL != ""
	if !external {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		downloadURL = fmt.Sprintf("%s://%s/download", scheme, r.Host)
	}
	fmt.Fprintf(&b, "安装包下载: %s\n", downloadURL)
	// 安装包由外部地址分发(如 GitHub Release)时不再列本地清单:发布目录里的
	// 文件名与 sha256 跟外部仓库无关,列出来只会误导员工。
	if !external {
		pkgs := c.listClientPackages()
		if len(pkgs) == 0 {
			b.WriteString("（尚未上传安装包，请联系管理员获取。）\n")
		} else {
			for _, p := range pkgs {
				fmt.Fprintf(&b, "  - %s（%s，%s）\n    sha256: %s\n", p.Name, p.Platform, fmtBytes(p.Size), p.SHA256)
			}
		}
	}
	b.WriteString("\n使用步骤:\n")
	fmt.Fprintf(&b, "1. 打开 %s 下载对应平台安装包并安装。\n", downloadURL)
	b.WriteString("2. 打开 zz 客户端:核对服务器地址与指纹(预置正确则直接登录),输入账号密码登录。\n")
	fmt.Fprintf(&b, "3. 首次登录自动签发设备证书(每账号最多 %d 台);换机请联系管理员吊销旧证书。\n", c.certQuota())
	_ = c.st.Log(r.Context(), user, "client.bundle", u.Name, "下载接入配置")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="zz-onboarding-`+safeASCII(u.Name)+`.txt"`)
	_, _ = w.Write([]byte(b.String()))
}

// safeASCII 把用户名收敛成 ASCII 文件名(中文用户名会导致 HTTP 头非法)。
func safeASCII(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "user"
	}
	return b.String()
}

func (c *Console) doUserGroups(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	u, _ := c.st.UserByName(ctx, formValue(r, "name"))
	if u == nil {
		c.flashErr(w, "用户不存在")
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	groups, _ := c.st.ListGroups(ctx)
	want := map[string]bool{}
	// 模板字段名是 group(与 /users/groups 表单一致);兼容旧脚本提交 groups。
	names := r.Form["group"]
	if len(names) == 0 {
		names = r.Form["groups"]
	}
	for _, n := range names {
		want[n] = true
	}
	for _, g := range groups {
		members, _ := c.st.GroupMembers(ctx, g.ID)
		has := contains(members, u.Name)
		switch {
		case want[g.Name] && !has:
			_ = c.st.AddUserToGroup(ctx, u.ID, g.ID)
			_ = c.st.Log(ctx, user, "group.member", g.Name, u.Name+" 入组")
		case !want[g.Name] && has:
			if err := c.st.RemoveUserFromGroup(ctx, u.ID, g.ID); err == nil {
				_ = c.st.Log(ctx, user, "group.unmember", g.Name, u.Name+" 离组")
			}
		}
	}
	c.flashOK(w, u.Name+" 的组已更新")
	http.Redirect(w, r, "/users/edit?name="+urlQuery(u.Name), http.StatusSeeOther)
}

func (c *Console) doUserGrants(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	u, _ := c.st.UserByName(ctx, formValue(r, "name"))
	if u == nil {
		c.flashErr(w, "用户不存在")
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	channels, _ := c.st.ListChannels(ctx)
	want := map[string]bool{}
	// 模板字段名是 channel;兼容旧脚本提交 channels。
	ids := r.Form["channel"]
	if len(ids) == 0 {
		ids = r.Form["channels"]
	}
	for _, cid := range ids {
		want[cid] = true
	}
	cur, _ := c.st.ListUserGrants(ctx, u.ID)
	for _, ch := range channels {
		has := contains(cur, ch.ChannelID)
		switch {
		case want[ch.ChannelID] && !has:
			if err := c.st.GrantUser(ctx, u.ID, ch.ID); err == nil {
				_ = c.st.Log(ctx, user, "grant.user.add", ch.ChannelID, u.Name)
			}
		case !want[ch.ChannelID] && has:
			if err := c.st.RevokeUser(ctx, u.ID, ch.ID); err == nil {
				_ = c.st.Log(ctx, user, "grant.user.revoke", ch.ChannelID, u.Name)
				if c.hooks.KickUserChannel != nil {
					c.hooks.KickUserChannel(u.ID, ch.ChannelID, "权限吊销")
				}
			}
		}
	}
	c.flashOK(w, u.Name+" 的个人授权已更新")
	c.notifyChannelsChanged()
	http.Redirect(w, r, "/users/edit?name="+urlQuery(u.Name), http.StatusSeeOther)
}

func (c *Console) doUserNew(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	name := formValue(r, "name")
	password := r.FormValue("password")
	if password == "" {
		tok, _, err := authn.NewToken()
		if err != nil {
			c.flashErr(w, "生成密码失败")
			http.Redirect(w, r, "/users", http.StatusSeeOther)
			return
		}
		password = tok
	}
	hash, err := authn.HashPassword(password)
	if err != nil {
		c.flashErr(w, "失败: "+err.Error())
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	uid, err := c.st.UpsertUser(ctx, name, hash)
	if err != nil {
		c.flashErr(w, "建用户失败: "+err.Error())
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	_ = c.st.Log(ctx, user, "user.add", name, "")
	if formValue(r, "is_admin") != "" {
		_ = c.st.SetAdmin(ctx, uid, true)
	}
	c.flashOK(w, "用户 "+name+" 已创建,初始密码(只显示一次): "+password)
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

// doUserPassword 管理员重置某员工密码(免旧密码)。新密码留空则生成一次性密码
// 并只在 flash 里显示一次;改密后吊销该账号全部登录 token(在线会话不断,
// 断线/重连需用新密码重新登录)。
func (c *Console) doUserPassword(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	name := formValue(r, "name")
	u, err := c.st.UserByName(ctx, name)
	if err != nil || u == nil {
		c.flashErr(w, "用户不存在: "+name)
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	password := r.FormValue("password")
	generated := false
	if password == "" {
		tok, _, gerr := authn.NewToken()
		if gerr != nil {
			c.flashErr(w, "生成密码失败")
			http.Redirect(w, r, "/users/edit?name="+urlQuery(name), http.StatusSeeOther)
			return
		}
		password = tok
		generated = true
	} else if verr := passpolicy.Validate(password); verr != nil {
		c.flashErr(w, "新密码不符合要求: "+verr.Error())
		http.Redirect(w, r, "/users/edit?name="+urlQuery(name), http.StatusSeeOther)
		return
	}
	hash, err := authn.HashPassword(password)
	if err != nil {
		c.flashErr(w, "失败: "+err.Error())
		http.Redirect(w, r, "/users/edit?name="+urlQuery(name), http.StatusSeeOther)
		return
	}
	if err := c.st.SetUserPassword(ctx, u.ID, hash); err != nil {
		c.flashErr(w, "改密失败: "+err.Error())
		http.Redirect(w, r, "/users/edit?name="+urlQuery(name), http.StatusSeeOther)
		return
	}
	_ = c.st.RevokeUserTokens(ctx, u.ID)
	_ = c.st.Log(ctx, user, "user.passwd", name, "")
	if generated {
		c.flashOK(w, name+" 的密码已重置,新密码(只显示一次): "+password)
	} else {
		c.flashOK(w, name+" 的密码已重置;该账号需重新登录。")
	}
	http.Redirect(w, r, "/users/edit?name="+urlQuery(name), http.StatusSeeOther)
}

func (c *Console) doUserToggle(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	name := formValue(r, "name")
	u, err := c.st.UserByName(ctx, name)
	if err != nil || u == nil {
		c.flashErr(w, "用户不存在")
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	status := "disabled"
	if u.Status != "active" {
		status = "active"
	}
	if err := c.st.SetUserStatus(ctx, u.ID, status); err != nil {
		c.flashErr(w, "失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "user.status", name, status)
		if status == "disabled" && c.hooks.KickUser != nil {
			c.hooks.KickUser(u.ID, "账号禁用")
		}
		c.flashOK(w, name+" 状态: "+status)
	}
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

func (c *Console) doUserUnlock(w http.ResponseWriter, r *http.Request, user string) {
	name := formValue(r, "name")
	c.lim.Reset(name)
	_ = c.st.Log(r.Context(), user, "user.unlock", name, "")
	c.flashOK(w, name+" 的登录锁已解除")
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

// doUserCertRevoke 吊销某员工的设备证书:吊销后该设备下次重连失败,
// 现有会话立即断开(管理员操作留痕)。
func (c *Console) doUserCertRevoke(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	name := formValue(r, "name")
	serial := formValue(r, "serial")
	u, _ := c.st.UserByName(ctx, name)
	if u == nil {
		c.flashErr(w, "用户不存在: "+name)
		http.Redirect(w, r, "/users", http.StatusSeeOther)
		return
	}
	cert, _ := c.st.ClientCertBySerial(ctx, serial)
	if cert == nil || cert.UserID != u.ID {
		c.flashErr(w, "设备证书不存在或不属于该用户")
		http.Redirect(w, r, "/users/edit?name="+urlQuery(name), http.StatusSeeOther)
		return
	}
	if err := c.st.RevokeClientCert(ctx, serial); err != nil {
		c.flashErr(w, "吊销失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "user.cert.revoke", name, serial)
		if c.hooks.KickUser != nil {
			c.hooks.KickUser(u.ID, "设备证书吊销")
		}
		c.flashOK(w, name+" 的设备证书 "+serial+" 已吊销;该设备下次重连将被拒绝")
	}
	http.Redirect(w, r, "/users/edit?name="+urlQuery(name), http.StatusSeeOther)
}

// ---- S8 日志 / 留痕 / 告警 ----

func (c *Console) pageConns(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	tab := formValue(r, "tab")
	if tab != "audit" && tab != "alerts" {
		tab = "conns"
	}
	clouds, _ := c.st.ListClouds(ctx)
	data := map[string]any{"User": user, "Tab": tab,
		"Clouds": clouds, "Q": formValue(r, "q"), "FCloud": formValue(r, "cloud")}
	switch tab {
	case "audit":
		logs, _ := c.st.ListChangeLogs(ctx, 300)
		data["Changes"] = logs
	case "alerts":
		alerts, _ := c.st.ListAlerts(ctx, 100, true)
		data["Alerts"] = alerts
	default:
		logs, _ := c.st.ListConnLogs(ctx, 300)
		data["Conns"] = filterConns(logs, formValue(r, "q"), formValue(r, "cloud"))
	}
	c.render(w, r, "conns", data)
}

func filterConns(in []store.ConnLog, q, cloud string) []store.ConnLog {
	q = strings.ToLower(q)
	var out []store.ConnLog
	for _, l := range in {
		if cloud != "" && l.CloudID != cloud {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(l.UserName+" "+l.ChannelID+" "+l.SourceAddr+" "+l.Target+" "+l.CloseReason), q) {
			continue
		}
		out = append(out, l)
	}
	return out
}

func (c *Console) exportConns(w http.ResponseWriter, r *http.Request, user string) {
	logs, _ := c.st.ListConnLogs(r.Context(), 10000)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="zz-conns.csv"`)
	wr := csv.NewWriter(w)
	_ = wr.Write([]string{"时间", "账号", "通道", "云", "来源", "目标", "开始", "结束", "上行", "下行", "结束原因"})
	for _, l := range logs {
		_ = wr.Write([]string{
			fmtTime(l.StartedAt), l.UserName, l.ChannelID, l.CloudID, l.SourceAddr, l.Target,
			fmtTime(l.StartedAt), fmtTime(l.EndedAt), fmt.Sprint(l.BytesIn), fmt.Sprint(l.BytesOut), l.CloseReason,
		})
	}
	wr.Flush()
	_ = c.st.Log(r.Context(), user, "conns.export", "csv", fmt.Sprintf("%d 行", len(logs)))
}

func (c *Console) doAlertResolve(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := strconvParseUint(formValue(r, "id"))
	note := formValue(r, "note")
	if err := c.st.ResolveAlert(r.Context(), int64(id), note); err != nil {
		c.flashErr(w, "标记失败: "+err.Error())
	} else {
		_ = c.st.Log(r.Context(), user, "alert.resolve", fmt.Sprint(id), note)
		c.flashOK(w, "告警已标记处理")
	}
	http.Redirect(w, r, r.Referer(), http.StatusSeeOther)
}

// ---- 旧授权表单(兼容 CLI/既有脚本;主入口是矩阵) ----

func (c *Console) doGroupNew(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	name := formValue(r, "name")
	if name == "" {
		c.flashErr(w, "组名不能为空")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if _, err := c.st.UpsertGroup(ctx, name); err != nil {
		c.flashErr(w, "建组失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "group.add", name, "")
		c.flashOK(w, "组 "+name+" 已创建")
	}
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

// doGroupRename 改组名(授权矩阵「组」卡片):id 不变,成员与通道授权自动保留。
func (c *Console) doGroupRename(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	gid, err := strconvAtoi(formValue(r, "group_id"), 0)
	name := strings.TrimSpace(formValue(r, "name"))
	if err != nil || gid <= 0 {
		c.flashErr(w, "组参数不合法")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if name == "" {
		c.flashErr(w, "组名不能为空")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	// 取旧名用于留痕与提示。
	var old string
	groups, _ := c.st.ListGroups(ctx)
	for _, g := range groups {
		if g.ID == int64(gid) {
			old = g.Name
			break
		}
	}
	if old == "" {
		c.flashErr(w, "组不存在")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if old == name {
		c.flashOK(w, "组名未变化")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if err := c.st.RenameGroup(ctx, int64(gid), name); err != nil {
		if errors.Is(err, store.ErrGroupExists) {
			c.flashErr(w, "组名 "+name+" 已被其它组占用")
		} else {
			c.flashErr(w, "改名失败: "+err.Error())
		}
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	_ = c.st.Log(ctx, user, "group.rename", name, "旧名 "+old)
	c.flashOK(w, "组 "+old+" 已改名为 "+name)
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

// doGroupDelete 删除组:连同其 grants / user_groups 一并清除,并断开成员在这些通道上的存量会话。
func (c *Console) doGroupDelete(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	gid, err := strconvAtoi(formValue(r, "group_id"), 0)
	if err != nil || gid <= 0 {
		c.flashErr(w, "组参数不合法")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	// 先取组名:既用于提示与留痕,也用来确认组存在(避免删不存在的 id 静默成功)。
	var name string
	groups, _ := c.st.ListGroups(ctx)
	for _, g := range groups {
		if g.ID == int64(gid) {
			name = g.Name
			break
		}
	}
	if name == "" {
		c.flashErr(w, "组不存在")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	channels, members, derr := c.st.DeleteGroup(ctx, int64(gid))
	if derr != nil {
		c.flashErr(w, "删除失败: "+derr.Error())
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	// 组的授权随删除消失,按「撤授权」语义断开成员在这些通道上的存量会话。
	if c.hooks.KickUserChannel != nil {
		for _, uname := range members {
			if u, _ := c.st.UserByName(ctx, uname); u != nil {
				for _, cid := range channels {
					c.hooks.KickUserChannel(u.ID, cid, "权限吊销")
				}
			}
		}
	}
	_ = c.st.Log(ctx, user, "group.delete", name, fmt.Sprintf("成员 %d · 通道 %d", len(members), len(channels)))
	c.flashOK(w, fmt.Sprintf("组 %s 已删除(撤销 %d 个通道授权,移出 %d 名成员)", name, len(channels), len(members)))
	c.notifyChannelsChanged()
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

func (c *Console) doGrant(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	group, cid := formValue(r, "group"), formValue(r, "channel_id")
	gid, err := c.st.UpsertGroup(ctx, group)
	if err != nil {
		c.flashErr(w, "失败: "+err.Error())
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	ch, _ := c.st.GetChannel(ctx, cid)
	if ch == nil {
		c.flashErr(w, "通道不存在")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if err := c.st.Grant(ctx, gid, ch.ID); err != nil {
		c.flashErr(w, "授权失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "grant.add", cid, "组 "+group)
		c.flashOK(w, "组 "+group+" 已授权 "+cid)
	}
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

func (c *Console) doRevoke(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	group, cid := formValue(r, "group"), formValue(r, "channel_id")
	gid, err := c.st.UpsertGroup(ctx, group)
	if err != nil {
		c.flashErr(w, "失败: "+err.Error())
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	ch, _ := c.st.GetChannel(ctx, cid)
	if ch == nil {
		c.flashErr(w, "通道不存在")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if err := c.st.Revoke(ctx, gid, ch.ID); err != nil {
		c.flashErr(w, "取消失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "grant.revoke", cid, "组 "+group)
		if c.hooks.KickUserChannel != nil {
			members, _ := c.st.GroupMembers(ctx, gid)
			for _, name := range members {
				if u, _ := c.st.UserByName(ctx, name); u != nil {
					c.hooks.KickUserChannel(u.ID, cid, "权限吊销")
				}
			}
		}
		c.flashOK(w, "组 "+group+" 已取消 "+cid)
	}
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

func (c *Console) doMember(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	group, userName := formValue(r, "group"), formValue(r, "user")
	u, err := c.st.UserByName(ctx, userName)
	if err != nil || u == nil {
		c.flashErr(w, "用户不存在: "+userName)
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	gid, err := c.st.UpsertGroup(ctx, group)
	if err != nil {
		c.flashErr(w, "失败: "+err.Error())
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if err := c.st.AddUserToGroup(ctx, u.ID, gid); err != nil {
		c.flashErr(w, "入组失败: "+err.Error())
	} else {
		_ = c.st.Log(ctx, user, "group.member", group, userName)
		c.flashOK(w, userName+" 已入组 "+group)
	}
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}

// ---- 小工具 ----

func contains(v []string, s string) bool {
	for _, x := range v {
		if x == s {
			return true
		}
	}
	return false
}

func mustChannels(ctx context.Context, st *store.Store) []store.Channel {
	chs, _ := st.ListChannels(ctx)
	return chs
}

// doGrantToggle 是 S7 的即时授权:单个勾选框直接落库,不再有"保存矩阵"按钮。
func (c *Console) doGrantToggle(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	gidInt, err1 := strconvAtoi(formValue(r, "group_id"), 0)
	rowInt, err2 := strconvAtoi(formValue(r, "channel_row_id"), 0)
	gid, rowID := int64(gidInt), int64(rowInt)
	want := formValue(r, "want") == "1"
	if err1 != nil || err2 != nil {
		c.flashErr(w, "授权参数不合法")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	var ch *store.Channel
	all, _ := c.st.ListChannelsAll(ctx)
	for i := range all {
		if all[i].ID == rowID {
			ch = &all[i]
			break
		}
	}
	if ch == nil {
		c.flashErr(w, "通道不存在")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	groups, _ := c.st.ListGroups(ctx)
	var gname string
	for _, g := range groups {
		if g.ID == gid {
			gname = g.Name
			break
		}
	}
	if gname == "" {
		c.flashErr(w, "组不存在")
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return
	}
	if want {
		if err := c.st.Grant(ctx, gid, rowID); err != nil {
			c.flashErr(w, "授权失败: "+err.Error())
		} else {
			_ = c.st.Log(ctx, user, "grant.add", ch.ChannelID, "组 "+gname)
			c.flashOK(w, "已授权组 "+gname+" → "+ch.ChannelID+"(立即生效)")
		}
	} else {
		if err := c.st.Revoke(ctx, gid, rowID); err != nil {
			c.flashErr(w, "撤销失败: "+err.Error())
		} else {
			_ = c.st.Log(ctx, user, "grant.revoke", ch.ChannelID, "组 "+gname)
			if c.hooks.KickUserChannel != nil {
				members, _ := c.st.GroupMembers(ctx, gid)
				for _, name := range members {
					if u, _ := c.st.UserByName(ctx, name); u != nil {
						c.hooks.KickUserChannel(u.ID, ch.ChannelID, "权限吊销")
					}
				}
			}
			c.flashOK(w, "已撤销组 "+gname+" → "+ch.ChannelID+",该组存量会话已断开")
		}
	}
	c.notifyChannelsChanged()
	http.Redirect(w, r, "/grants", http.StatusSeeOther)
}
