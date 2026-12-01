//go:build !agent && !client

package console

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"zz/internal/config"
	"zz/internal/policy"
	"zz/internal/store"
)

// S3 YAML 导入:先解析 + 校验 + 差异预览,确认后才写库。
// 支持两种顶层结构:
//
//	channels:
//	  - name: a-prod-mysql
//	    cloud: a
//	    target: 192.168.11.10:3306
//	    groups: [dba, dev]
//
// 或者直接一个通道列表。

type importChannel struct {
	Name          string   `yaml:"name"`
	Cloud         string   `yaml:"cloud"`
	ChannelID     string   `yaml:"channel_id"`
	Target        string   `yaml:"target"`
	Proto         string   `yaml:"proto"`
	MaxSessions   int      `yaml:"max_sessions"`
	IdleTimeout   string   `yaml:"idle_timeout"`
	TimeFrom      string   `yaml:"time_from"`
	TimeTo        string   `yaml:"time_to"`
	BandwidthKBps int      `yaml:"bandwidth_kbps"`
	Groups        []string `yaml:"groups"`
	Enabled       *bool    `yaml:"enabled"`
}

type importDoc struct {
	Channels []importChannel `yaml:"channels"`
}

type importRow struct {
	No        int
	Action    string // 新增 / 更新 / 无变化 / 错误
	Tone      string
	Valid     bool
	Name      string
	Cloud     string
	ChannelID string
	Target    string
	Proto     string
	Groups    []string
	Changes   []string
	Errors    []string
	raw       importChannel
}

func parseImportYAML(src string) ([]importChannel, error) {
	if strings.TrimSpace(src) == "" {
		return nil, fmt.Errorf("YAML 内容为空")
	}
	var doc importDoc
	if err := yaml.Unmarshal([]byte(src), &doc); err == nil && len(doc.Channels) > 0 {
		return doc.Channels, nil
	}
	var list []importChannel
	if err := yaml.Unmarshal([]byte(src), &list); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("没有解析到任何通道(channels: 列表为空)")
	}
	return list, nil
}

func parseIdle(s string, def int) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return def, nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n <= 0 {
			return 0, fmt.Errorf("idle_timeout 必须大于 0")
		}
		return n, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("idle_timeout 需为 30m 或秒数: %v", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("idle_timeout 必须大于 0")
	}
	return int(d.Seconds()), nil
}

func boolPtr(v bool) *bool { return &v }

func (c *Console) importPreview(ctx *importCtx, channels []importChannel) []importRow {
	existing, _ := c.st.ListChannelsAll(ctx.ctx)
	byCID := map[string]*store.Channel{}
	byName := map[string]*store.Channel{}
	for i := range existing {
		byCID[existing[i].ChannelID] = &existing[i]
		byName[existing[i].Name] = &existing[i]
	}
	groups, _ := c.st.ListGroups(ctx.ctx)
	groupSet := map[string]bool{}
	for _, g := range groups {
		groupSet[g.Name] = true
	}
	clouds, _ := c.st.ListClouds(ctx.ctx)
	cloudSet := map[string]bool{}
	for _, cl := range clouds {
		cloudSet[cl.ID] = true
	}

	rows := make([]importRow, 0, len(channels))
	reservedCID := map[string]bool{}
	for i := range channels {
		in := channels[i]
		row := importRow{No: i + 1, Name: in.Name, Cloud: in.Cloud, ChannelID: in.ChannelID, Target: in.Target, Groups: in.Groups, raw: in}
		addErr := func(s string) { row.Errors = append(row.Errors, s) }
		if strings.TrimSpace(in.Name) == "" {
			addErr("name 不能为空")
		}
		if in.Cloud == "" {
			addErr("cloud 不能为空")
		} else if !cloudSet[in.Cloud] {
			addErr("云 " + in.Cloud + " 未登记")
		}
		proto := strings.ToLower(strings.TrimSpace(in.Proto))
		if proto == "" {
			proto = "tcp"
		}
		if proto != "tcp" && proto != "udp" {
			addErr("proto 只能是 tcp / udp")
		}
		row.Proto = proto
		if _, _, err := policy.ParseTarget(in.Target); err != nil {
			addErr("target 格式应为 host:port: " + err.Error())
		}
		if len(in.Groups) == 0 && row.ChannelID != "" {
			addErr("至少需要一个 groups(组不存在会导致无人可用)")
		}
		for _, g := range in.Groups {
			if !groupSet[g] {
				addErr("组 " + g + " 不存在(先在授权页创建)")
			}
		}
		if _, _, err := config.ParseWindow(in.TimeFrom, in.TimeTo); err != nil {
			addErr("时间段格式应为 HH:MM: " + err.Error())
		}
		if _, err := parseIdle(in.IdleTimeout, 1800); err != nil {
			addErr(err.Error())
		}
		if in.BandwidthKBps < 0 {
			addErr("bandwidth_kbps 不能为负")
		}
		maxS := in.MaxSessions
		if maxS <= 0 {
			maxS = 4
		}

		var old *store.Channel
		if in.ChannelID != "" {
			old = byCID[in.ChannelID]
			if old == nil && byName[in.Name] != nil {
				addErr("通道名 " + in.Name + " 已被 " + byName[in.Name].ChannelID + " 占用")
			}
			if old != nil {
				if in.Cloud != "" && in.Cloud != old.CloudID {
					addErr("已有通道的所属云不可修改(等于换通道)")
				}
				if in.Name != "" && in.Name != old.Name {
					addErr("已有通道的通道名不可修改")
				}
			}
		} else if byName[in.Name] != nil {
			old = byName[in.Name]
			row.ChannelID = old.ChannelID
		}
		generated := false
		if row.ChannelID == "" {
			row.ChannelID = nextChannelID(existing, in.Cloud)
			// 同一份 YAML 内连续新增时要继续递增。
			existing = append(existing, store.Channel{ChannelID: row.ChannelID, CloudID: in.Cloud, Name: in.Name})
			generated = true
		}
		if msg := channelPrefixErr(in.Cloud, row.ChannelID, in.Name); msg != "" {
			addErr(msg)
		}
		if reservedCID[row.ChannelID] && !generated {
			addErr("channel_id " + row.ChannelID + " 在同一份导入中重复")
		}
		reservedCID[row.ChannelID] = true

		// 目标白名单校验:与新增表单一致,越界直接拒绝,不静默提升。
		if len(row.Errors) == 0 {
			if _, deny := c.precheckTarget(ctx.ctx, ctx.actor, in.Cloud, in.Target, false); deny != "" {
				addErr(deny)
			}
		}

		if old == nil {
			row.Action, row.Tone = "新增", "success"
		} else {
			enabled := old.Enabled
			if in.Enabled != nil {
				enabled = *in.Enabled
			}
			idle, _ := parseIdle(in.IdleTimeout, old.IdleTimeoutS)
			if in.MaxSessions <= 0 {
				maxS = old.MaxSessions
			}
			if in.Target != "" && in.Target != old.Target {
				row.Changes = append(row.Changes, fmt.Sprintf("目标 %s → %s", old.Target, in.Target))
			}
			if proto != old.Proto {
				row.Changes = append(row.Changes, fmt.Sprintf("协议 %s → %s", old.Proto, proto))
			}
			if maxS != old.MaxSessions {
				row.Changes = append(row.Changes, fmt.Sprintf("并发 %d → %d", old.MaxSessions, maxS))
			}
			if idle != old.IdleTimeoutS {
				row.Changes = append(row.Changes, fmt.Sprintf("空闲 %ds → %ds", old.IdleTimeoutS, idle))
			}
			if in.TimeFrom != old.TimeFrom || in.TimeTo != old.TimeTo {
				row.Changes = append(row.Changes, fmt.Sprintf("时间段 %s-%s → %s-%s", old.TimeFrom, old.TimeTo, in.TimeFrom, in.TimeTo))
			}
			if in.BandwidthKBps != old.BandwidthKBps {
				row.Changes = append(row.Changes, fmt.Sprintf("带宽 %d → %d KB/s", old.BandwidthKBps, in.BandwidthKBps))
			}
			if enabled != old.Enabled {
				row.Changes = append(row.Changes, fmt.Sprintf("启用 %v → %v", old.Enabled, enabled))
			}
			oldGroups := c.groupNamesByChannel(ctx.ctx)[old.ChannelID]
			if strings.Join(sortedCopy(oldGroups), ",") != strings.Join(sortedCopy(in.Groups), ",") {
				row.Changes = append(row.Changes, fmt.Sprintf("授权组 [%s] → [%s]", strings.Join(oldGroups, ","), strings.Join(in.Groups, ",")))
			}
			if len(row.Changes) == 0 {
				row.Action, row.Tone = "无变化", "muted"
			} else {
				row.Action, row.Tone = "更新", "info"
			}
		}
		if len(row.Errors) > 0 {
			row.Action, row.Tone, row.Valid = "错误", "error", false
		} else {
			row.Valid = true
		}
		rows = append(rows, row)
	}
	return rows
}

type importCtx struct {
	ctx   context.Context
	actor string
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func importStats(rows []importRow) (ok, add, upd, same, bad int) {
	for _, r := range rows {
		switch r.Action {
		case "新增":
			add++
		case "更新":
			upd++
		case "无变化":
			same++
		case "错误":
			bad++
		}
	}
	ok = add + upd + same
	return
}

func (c *Console) pageChannelImport(w http.ResponseWriter, r *http.Request, user string) {
	c.render(w, r, "channelimport", map[string]any{
		"User":   user,
		"Sample": "channels:\n  - name: a-prod-mysql\n    cloud: a\n    target: 192.168.11.10:3306\n    groups: [dba, dev]\n    max_sessions: 10\n    idle_timeout: 30m\n",
	})
}

func (c *Console) doChannelImportPreview(w http.ResponseWriter, r *http.Request, user string) {
	src := formValue(r, "yaml")
	chans, err := parseImportYAML(src)
	if err != nil {
		c.flashErr(w, "YAML 解析失败: "+err.Error())
		http.Redirect(w, r, "/channels/import", http.StatusSeeOther)
		return
	}
	rows := c.importPreview(&importCtx{ctx: r.Context(), actor: user}, chans)
	ok, add, upd, same, bad := importStats(rows)
	c.render(w, r, "channelimport", map[string]any{
		"User": user, "YAML": src, "Rows": rows, "Preview": true,
		"OK": ok, "Add": add, "Update": upd, "Same": same, "Bad": bad,
	})
}

func (c *Console) doChannelImportApply(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	src := formValue(r, "yaml")
	chans, err := parseImportYAML(src)
	if err != nil {
		c.flashErr(w, "YAML 解析失败: "+err.Error())
		http.Redirect(w, r, "/channels/import", http.StatusSeeOther)
		return
	}
	rows := c.importPreview(&importCtx{ctx: ctx, actor: user}, chans)
	_, add, upd, same, bad := importStats(rows)
	if bad > 0 {
		c.flashErr(w, fmt.Sprintf("导入未执行:%d 行校验未通过,请修正后重新预览", bad))
		c.render(w, r, "channelimport", map[string]any{
			"User": user, "YAML": src, "Rows": rows, "Preview": true,
			"Add": add, "Update": upd, "Same": same, "Bad": bad,
		})
		return
	}
	affected := map[string]bool{}
	for _, row := range rows {
		if !row.Valid || row.Action == "无变化" {
			continue
		}
		in := row.raw
		proto := row.Proto
		maxS := in.MaxSessions
		if maxS <= 0 {
			if old, _ := c.st.GetChannel(ctx, row.ChannelID); old != nil {
				maxS = old.MaxSessions
			} else {
				maxS = 4
			}
		}
		idle, _ := parseIdle(in.IdleTimeout, 1800)
		if old, _ := c.st.GetChannel(ctx, row.ChannelID); old != nil && in.IdleTimeout == "" {
			idle = old.IdleTimeoutS
		}
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		ch := &store.Channel{
			ChannelID: row.ChannelID, CloudID: in.Cloud, Name: in.Name, Proto: proto,
			Target: in.Target, MaxSessions: maxS, IdleTimeoutS: idle,
			TimeFrom: in.TimeFrom, TimeTo: in.TimeTo, BandwidthKBps: in.BandwidthKBps,
			Enabled: enabled, CreatedBy: user,
		}
		if old, _ := c.st.GetChannel(ctx, row.ChannelID); old != nil {
			ch.CloudID, ch.Name, ch.ID, ch.CreatedBy = old.CloudID, old.Name, old.ID, old.CreatedBy
			if in.Target == "" {
				ch.Target = old.Target
			}
			if in.Proto == "" {
				ch.Proto = old.Proto
			}
			if in.TimeFrom == "" && in.TimeTo == "" {
				ch.TimeFrom, ch.TimeTo = old.TimeFrom, old.TimeTo
			}
			if in.BandwidthKBps == 0 {
				ch.BandwidthKBps = old.BandwidthKBps
			}
			if in.Enabled == nil {
				ch.Enabled = old.Enabled
			}
		}
		if err := c.st.UpsertChannel(ctx, ch); err != nil {
			c.flashErr(w, "写入 "+row.ChannelID+" 失败: "+err.Error())
			http.Redirect(w, r, "/channels/import", http.StatusSeeOther)
			return
		}
		c.syncChannelGroups(ctx, ch, in.Groups, user)
		affected[ch.CloudID] = true
		_ = c.st.Log(ctx, user, "channel.import."+map[string]string{"新增": "add", "更新": "edit"}[row.Action], row.ChannelID, "YAML 导入")
	}
	var msgs []string
	for cloud := range affected {
		msgs = append(msgs, c.rebuild(ctx, cloud, user)...)
	}
	if len(msgs) == 0 {
		msgs = append(msgs, "没有需要写入的变更")
	}
	c.notifyChannelsChanged()
	c.flashOK(w, fmt.Sprintf("YAML 导入完成:新增 %d、更新 %d、无变化 %d\n%s", add, upd, same, strings.Join(msgs, "\n")))
	http.Redirect(w, r, "/channels", http.StatusSeeOther)
}
