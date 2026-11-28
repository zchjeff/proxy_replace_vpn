//go:build !agent && !client

package console

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"zz/internal/store"
	"zz/internal/transport"
)

// SystemMetrics 是 ZZ 本体与进程级指标(S9 顶部卡片)。
type SystemMetrics struct {
	Version        string
	UptimeS        int64
	ActiveStreams  int
	OnlineClients  int
	MemKB          int64
	CPUPercent     float64
	CertFP         string
	CertNotAfter   string
	HA             string
	ControlTone    string
	ControlExpires string
}

// SystemAgentCard 是 S9 每云 agent 卡片。
type SystemAgentCard struct {
	Cloud      store.Cloud
	Agent      *store.Agent
	Stats      store.AgentStats
	Policy     store.CloudPolicy
	ExpVer     uint64
	ExpSha     string
	StatusText string
	Tone       string
	FailRate   string
	CertExpiry string
	PrevFP     string
	PrevUntil  string
	Waiting    bool
}

type systemPage struct {
	User    string
	Flash   string
	Metrics SystemMetrics
	Cards   []SystemAgentCard
	Agents  []store.Agent
	Alerts  []store.Alert
	Waiting int
	Clouds  int
	Four    []struct{ Layer, Detail, State string }
	Now     time.Time
}

func (c *Console) pageSystem(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	clouds, _ := c.st.ListClouds(ctx)
	agents, _ := c.st.ListAgents(ctx)
	agentByCloud := map[string]*store.Agent{}
	waiting := 0
	for i := range agents {
		agentByCloud[agents[i].CloudID] = &agents[i]
		if agents[i].Status == "pending" || agents[i].Status == "offline" || agents[i].Status == "" {
			waiting++
		}
	}
	var cards []SystemAgentCard
	for _, cl := range clouds {
		pol, _ := c.st.GetCloudPolicy(ctx, cl.ID)
		_, _, expVer, expSha, _ := c.st.LatestConfig(ctx, cl.ID)
		ag := agentByCloud[cl.ID]
		card := SystemAgentCard{Cloud: cl, Agent: ag, Policy: pol, ExpVer: expVer, ExpSha: expSha, Waiting: ag == nil}
		if ag != nil {
			card.Stats = ag.Stats()
			card.StatusText = systemStatusText(ag.Status)
			if ag.Status == "online" && ag.AppliedVersion == expVer && expVer > 0 {
				card.Tone = "success"
			} else if ag.Status == "degraded" || ag.AppliedVersion > expVer {
				card.Tone = "error"
			} else {
				card.Tone = "warning"
			}
			if ag.Stats().BackendAttempts > 0 {
				card.FailRate = fmt.Sprintf("%.1f%%", float64(ag.Stats().BackendFailures)*100/float64(ag.Stats().BackendAttempts))
			} else {
				card.FailRate = "0.0%"
			}
			if ag.CertNotAfter > 0 {
				card.CertExpiry = time.Unix(ag.CertNotAfter, 0).Local().Format("2006-01-02")
			}
			if ag.PrevCertFP != "" && ag.PrevCertUntil > time.Now().Unix() {
				card.PrevFP = ag.PrevCertFP
				card.PrevUntil = time.Unix(ag.PrevCertUntil, 0).Local().Format("01-02 15:04")
			}
		} else {
			card.StatusText, card.Tone = "等待上线", "info"
		}
		cards = append(cards, card)
	}
	alerts, _ := c.st.ListAlerts(ctx, 20, false)
	var metrics SystemMetrics
	if c.hooks.SystemMetrics != nil {
		metrics = c.hooks.SystemMetrics()
	}
	four := []struct{ Layer, Detail, State string }{
		{"① 安全组入向", "仅 ZZ 出口 IP → 443;不开放 22/管理端口", "ok"},
		{"② 隧道指纹", "ZZ ↔ agent 双向证书 pin;错指纹握手即拒", "ok"},
		{"③ agent 目标白名单", "allowed_cidrs / allowed_ports ⊆ 本机 cap;目标逐通道校验", "ok"},
		{"④ 安全组出向", "仅后端 IP:端口;新后端需逐条放行", "ok"},
	}
	c.render(w, r, "system", map[string]any{
		"User": user, "Metrics": metrics, "Cards": cards,
		"Agents": agents, "Alerts": alerts, "Waiting": waiting, "Clouds": len(clouds),
		"AgentStatusJSON": c.agentStatusSnapshot(ctx),
		"Four": four, "Now": time.Now(),
	})
}

func systemStatusText(s string) string {
	switch s {
	case "online":
		return "运行中"
	case "degraded":
		return "异常"
	case "offline":
		return "离线"
	default:
		return "等待上线"
	}
}

// doSystemRebuildAll 对应 S9「全部重新下发」。
func (c *Console) doSystemRebuildAll(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	clouds, _ := c.st.ListClouds(ctx)
	var msgs []string
	for _, cl := range clouds {
		msgs = append(msgs, c.rebuild(ctx, cl.ID, user)...)
	}
	if len(msgs) == 0 {
		msgs = append(msgs, "没有可下发的云")
	}
	joined := "全部重新下发:\n" + strings.Join(msgs, "\n")
	if strings.Contains(joined, "失败") {
		c.flashErr(w, joined)
	} else {
		c.flashOK(w, joined)
	}
	http.Redirect(w, r, "/system", http.StatusSeeOther)
}

// doSystemProbeAll 对应 S9「连通性自检」:逐云探测 endpoint 与指纹。
func (c *Console) doSystemProbeAll(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	agents, _ := c.st.ListAgents(ctx)
	if len(agents) == 0 {
		c.flash(w, "还没有已登记的 agent")
		http.Redirect(w, r, "/system", http.StatusSeeOther)
		return
	}
	var lines []string
	for _, ag := range agents {
		if ag.Endpoint == "" {
			lines = append(lines, ag.CloudID+": 未填 endpoint")
			continue
		}
		res := transport.Probe(ctx, ag.Endpoint, "zz-agent/1", 2*time.Second)
		want, _ := transport.ParsePin(ag.CertFP)
		leg := func(name string, l transport.LegResult) string {
			state := "不可达"
			if l.Reachable {
				state = "可达"
			}
			match := ""
			if l.RemotePin != "" {
				if want != "" && l.RemotePin == want {
					match = " 指纹匹配"
				} else if want != "" {
					match = " 指纹不匹配"
				}
			}
			return fmt.Sprintf("%s %s %s%s", name, state, l.RTT.Round(time.Millisecond), match)
		}
		lines = append(lines, fmt.Sprintf("%s(%s): %s; %s", ag.CloudID, ag.Endpoint, leg("UDP", res.UDP), leg("TCP", res.TCP)))
	}
	_ = c.st.Log(ctx, user, "system.probe", "", strings.Join(lines, " | "))
	c.flash(w, "连通性自检:\n"+strings.Join(lines, "\n"))
	http.Redirect(w, r, "/system", http.StatusSeeOther)
}

// doAgentRotate 重新出物料换 agent 证书;旧指纹保留 24h(双指纹并存)。
func (c *Console) doAgentRotate(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	cloudID := r.PathValue("cloud")
	cloud := c.findCloud(ctx, cloudID)
	if cloud == nil {
		c.flashErr(w, "云不存在: "+cloudID)
		http.Redirect(w, r, "/system", http.StatusSeeOther)
		return
	}
	if c.hooks.BuildPackage == nil {
		c.flashErr(w, "服务端未接入安装物料生成")
		http.Redirect(w, r, "/system", http.StatusSeeOther)
		return
	}
	endpoint := cloud.Endpoint
	pol, _ := c.st.GetCloudPolicy(ctx, cloudID)
	token, archive, manifest, err := c.hooks.BuildPackage(cloudID, "", endpoint, pol.AllowedCIDRs, pol.AllowedPorts)
	if err != nil {
		c.flashErr(w, "轮换失败: "+err.Error())
		http.Redirect(w, r, "/system", http.StatusSeeOther)
		return
	}
	_ = c.st.Log(ctx, user, "agent.rotate", cloudID, "双指纹并存:旧指纹保留 24h")
	// 一次性链接由结果卡承载(不走 flash):回云详情「安装与升级」tab 展示。
	c.flashOK(w, "已生成新身份安装物料(旧指纹保留 24h),请在下方结果卡查看一次性链接")
	q := url.QueryEscape(token)
	http.Redirect(w, r, "/agent/"+cloudID+"?tab=package&token="+q+"&archive="+url.QueryEscape(archive)+"&manifest="+url.QueryEscape(manifest), http.StatusSeeOther)
}
