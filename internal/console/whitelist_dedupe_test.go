package console

import (
	"context"
	"net/http/httptest"
	"testing"
)

// Bug:白名单保存与解析不去重,配合 BuildAgentPackage 的盲目合并,
// 重复生成物料/轮换会把白名单整组翻倍并原样落库、签名下发。
func TestPolicyDedupe(t *testing.T) {
	// splitList / parsePorts:重复条目去重、保持顺序
	got := splitList("192.168.0.0/16, 192.168.0.0/16 ,192.168.0.0/16")
	if len(got) != 1 || got[0] != "192.168.0.0/16" {
		t.Fatalf("splitList 未去重: %v", got)
	}
	ports := parsePorts("3306, 5432, 3000, 8080, 3306, 5432, 3000, 8080")
	if len(ports) != 4 {
		t.Fatalf("parsePorts 未去重: %v", ports)
	}

	// 处理器层:带重复条目提交(复现截图输入)→ 保存即去重
	c, st, user, pass := newTestConsole(t)
	ctx := context.Background()
	if err := st.SetCloudCap(ctx, "a", []string{"192.168.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)

	postWith(t, ts, sess, "/policy", map[string][]string{
		"cloud": {"a"},
		"cidrs": {"192.168.0.0/16, 192.168.0.0/16, 192.168.0.0/16"},
		"ports": {"3306, 5432, 3000, 8080, 3306, 5432, 3000, 8080"},
	})
	pol, _ := st.GetCloudPolicy(ctx, "a")
	if len(pol.AllowedCIDRs) != 1 || pol.AllowedCIDRs[0] != "192.168.0.0/16" {
		t.Fatalf("白名单 cidrs 保存未去重: %+v", pol)
	}
	if len(pol.AllowedPorts) != 4 {
		t.Fatalf("白名单 ports 保存未去重: %+v", pol)
	}
}
