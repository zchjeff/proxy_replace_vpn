//go:build !agent

package clientconfig

import (
	"sort"
	"strings"

	"zz/internal/proto"
)

// IsHighRisk 报告通道是否属于高危通道(名称或通道 ID 含 ssh/jump,如生产 SSH、
// 跳板机)。语义:「全部启用」类批量操作跳过高危通道;单通道显式启用不受限。
// GUI 与 CLI 必须同语义。
func IsHighRisk(v proto.ChannelView) bool {
	s := strings.ToLower(v.Name + " " + v.ChannelID)
	return strings.Contains(s, "ssh") || strings.Contains(s, "jump")
}

// RestoreSet 计算登录/启动后应恢复启用的通道集合:「上次启用 ∩ 当前可见通道」;
// 其余通道(含新接入通道)默认不启用。AutoEnable 关闭时返回空集(保留记忆但不
// 恢复)。高危通道不在此过滤:上次开着就恢复(可在设置里关闭该行为)。
// GUI 与 CLI 必须同语义。
func RestoreSet(saved []string, visibleIDs []string, autoEnable bool) map[string]bool {
	restored := map[string]bool{}
	if !autoEnable {
		return restored
	}
	for _, id := range visibleIDs {
		for _, s := range saved {
			if s == id {
				restored[id] = true
				break
			}
		}
	}
	return restored
}

// SortedIDs 把启用集合(map[id]bool)整理成排序后的 ID 列表,用于写回
// ClientConfig.EnabledChannels(记住上次启用配置)。GUI 与 CLI 共用。
func SortedIDs(set map[string]bool) []string {
	ids := make([]string, 0, len(set))
	for id, on := range set {
		if on {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}
