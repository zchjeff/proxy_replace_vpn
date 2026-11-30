package server

import (
	"testing"

	"zz/internal/store"
)

// Bug:BuildAgentPackage 曾把「初始白名单」盲目 append 进现有 policy,
// 重复生成物料 / doAgentRotate(把当前 policy 原样作为初始白名单传回)
// 会把白名单整组翻倍(如 192.168.0.0/16 ×3)。合并必须幂等去重。
func TestMergeWhitelistIdempotent(t *testing.T) {
	cur := store.CloudPolicy{
		AllowedCIDRs: []string{"192.168.0.0/16"},
		AllowedPorts: []uint16{3306, 5432},
	}

	// 轮换场景:当前 policy 原样作为初始白名单传入 → 白名单不变
	cidrs, ports := mergeWhitelist(cur, cur.AllowedCIDRs, cur.AllowedPorts)
	if len(cidrs) != 1 || len(ports) != 2 {
		t.Fatalf("轮换场景合并翻倍: cidrs=%v ports=%v", cidrs, ports)
	}

	// 截图场景:同一份初始白名单重复传入多次(重复生成物料)→ 不累积
	for i := 0; i < 3; i++ {
		cidrs, ports = mergeWhitelist(cur, cur.AllowedCIDRs, cur.AllowedPorts)
		if len(cidrs) != 1 || len(ports) != 2 {
			t.Fatalf("第 %d 次合并产生重复条目: cidrs=%v ports=%v", i+1, cidrs, ports)
		}
	}

	// 新条目追加到尾部、保持出现顺序;重复/空白条目过滤
	cidrs, ports = mergeWhitelist(cur,
		[]string{"192.168.0.0/16", "10.0.0.0/8", "192.168.0.0/16", "  ", ""},
		[]uint16{3306, 3000, 3306, 8080})
	if len(cidrs) != 2 || cidrs[0] != "192.168.0.0/16" || cidrs[1] != "10.0.0.0/8" {
		t.Fatalf("cidrs 去重/顺序错误: %v", cidrs)
	}
	if len(ports) != 4 || ports[0] != 3306 || ports[1] != 5432 || ports[2] != 3000 || ports[3] != 8080 {
		t.Fatalf("ports 去重/顺序错误: %v", ports)
	}
}
