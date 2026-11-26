//go:build !agent && !client

package console

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"

	"zz/internal/policy"
	"zz/internal/store"
)

// S5「查看配置包」:把该云当前已签名的配置包原样返回。
// 内容与 agent 收到的一致(blob),不重新签名、不改写。
func (c *Console) channelConfigBundle(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	ch, err := c.st.GetChannel(ctx, r.PathValue("cid"))
	if err != nil || ch == nil {
		c.flash(w, "通道不存在")
		http.Redirect(w, r, "/channels", http.StatusSeeOther)
		return
	}
	blob, sig, version, sha, err := c.st.LatestConfig(ctx, ch.CloudID)
	if err != nil || version == 0 || len(blob) == 0 {
		c.flash(w, "该云还没有已签名的配置包,请先重新下发")
		http.Redirect(w, r, "/channel/"+ch.ChannelID+"?tab=config", http.StatusSeeOther)
		return
	}
	_ = c.st.Log(ctx, user, "config.bundle.view", ch.CloudID, fmt.Sprintf("channel=%s version=%d sha=%s", ch.ChannelID, version, sha))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=zz-config-%s-v%d.json", ch.CloudID, version))
	w.Header().Set("X-ZZ-Config-Version", fmt.Sprint(version))
	w.Header().Set("X-ZZ-Config-SHA256", sha)
	if len(sig) > 0 {
		w.Header().Set("X-ZZ-Config-Signature", base64.StdEncoding.EncodeToString(sig))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob)
}

// targetWhitelistOK 判断通道目标是否在云 cap / allowed_cidrs / allowed_ports 内。
func (c *Console) targetWhitelistOK(ctx context.Context, ch *store.Channel) bool {
	clouds, _ := c.st.ListClouds(ctx)
	var capCIDRs []string
	found := false
	for _, cl := range clouds {
		if cl.ID == ch.CloudID {
			capCIDRs, found = cl.CapCIDRs, true
			break
		}
	}
	if !found {
		return false
	}
	pol, _ := c.st.GetCloudPolicy(ctx, ch.CloudID)
	allowed, err := policy.New(pol.AllowedCIDRs, pol.AllowedPorts)
	if err != nil {
		return false
	}
	host, port, err := policy.ParseTarget(ch.Target)
	if err != nil {
		return false
	}
	if !allowed.ContainsPort(port) {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		capSet, err := policy.New(capCIDRs, nil)
		if err != nil {
			return false
		}
		if !capSet.Empty() && !capSet.ContainsIP(ip) {
			return false
		}
		return allowed.ContainsIP(ip)
	}
	// 域名由 agent 解析后逐 IP 校验,这里只能确认格式与端口。
	return true
}