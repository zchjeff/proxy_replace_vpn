//go:build !agent && !client

package console

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"zz/internal/store"
)

// TestConsoleAdminMutations 覆盖矩阵授权、个人授权/组、删除向导、告警与 CSV
// 这些“页面渲染之外”的写路径,避免只测了模板。
func TestConsoleAdminMutations(t *testing.T) {
	c, st, user, pass := newTestConsole(t)
	ts := httptest.NewServer(c.Handler())
	defer ts.Close()
	sess := login(t, ts, user, pass)
	ctx := context.Background()

	ch, _ := st.GetChannel(ctx, "ch-a-01")
	if ch == nil {
		t.Fatal("seed channel missing")
	}
	gid, _ := st.UpsertGroup(ctx, "dev")

	// 组×通道矩阵:勾选后落 grants;再清空撤授权。
	postWith(t, ts, sess, "/grants/matrix", map[string][]string{
		"cell": {strconv.FormatInt(gid, 10) + "|" + strconv.FormatInt(ch.ID, 10)},
	})
	if grants, _ := st.GroupGrants(ctx, gid); len(grants) != 1 || grants[0] != "ch-a-01" {
		t.Fatalf("矩阵授权未落库: %v", grants)
	}
	postWith(t, ts, sess, "/grants/matrix", map[string][]string{})
	if grants, _ := st.GroupGrants(ctx, gid); len(grants) != 0 {
		t.Fatalf("矩阵撤授权未落库: %v", grants)
	}

	// 用户入组 / 离组。
	bobID, _ := st.UpsertUser(ctx, "bob", "hash")
	postWith(t, ts, sess, "/users/groups", map[string][]string{
		"name": {"bob"}, "groups": {"dev"},
	})
	if groups, _ := st.UserGroupNames(ctx, bobID); len(groups) != 1 || groups[0] != "dev" {
		t.Fatalf("入组未生效: %v", groups)
	}
	postWith(t, ts, sess, "/users/groups", map[string][]string{"name": {"bob"}})
	if groups, _ := st.UserGroupNames(ctx, bobID); len(groups) != 0 {
		t.Fatalf("离组未生效: %v", groups)
	}

	// 个人授权(优先于组)。
	postWith(t, ts, sess, "/users/grants", map[string][]string{
		"name": {"bob"}, "channels": {"ch-a-01"},
	})
	if ok, _ := st.UserHasGrant(ctx, bobID, "ch-a-01"); !ok {
		t.Fatal("个人授权未生效")
	}
	postWith(t, ts, sess, "/users/grants", map[string][]string{"name": {"bob"}})
	if ok, _ := st.UserHasGrant(ctx, bobID, "ch-a-01"); ok {
		t.Fatal("个人授权撤销未生效")
	}

	// 删除向导:输错通道名必须拒绝,输对才软删并撤授权。
	postWith(t, ts, sess, "/channels/delete/ch-a-01", map[string][]string{"confirm": {"wrong"}})
	if got, _ := st.GetChannel(ctx, "ch-a-01"); got == nil {
		t.Fatal("错误通道名不应删除")
	}
	_ = st.Grant(ctx, gid, ch.ID)
	postWith(t, ts, sess, "/channels/delete/ch-a-01", map[string][]string{"confirm": {"a-RDS"}})
	if got, _ := st.GetChannel(ctx, "ch-a-01"); got != nil {
		t.Fatal("正确通道名应软删")
	}
	if grants, _ := st.GroupGrants(ctx, gid); len(grants) != 0 {
		t.Fatalf("删除向导应撤组授权: %v", grants)
	}

	// 告警标记已处理。
	a := store.Alert{CloudID: "a", Kind: "heartbeat", Detail: "超时"}
	if err := st.AddAlert(ctx, a.CloudID, a.Kind, a.Detail); err != nil {
		t.Fatal(err)
	}
	alerts, _ := st.ListAlerts(ctx, 10, false)
	if len(alerts) != 1 {
		t.Fatalf("alerts: %+v", alerts)
	}
	postWith(t, ts, sess, "/alerts/resolve", map[string][]string{
		"id": {strconv.FormatInt(alerts[0].ID, 10)}, "note": {"已处理"},
	})
	if open, _ := st.ListAlerts(ctx, 10, false); len(open) != 0 {
		t.Fatalf("告警未标记处理: %+v", open)
	}

	// CSV 导出:带结束原因列。
	code, csv := getWith(t, ts, sess, "/export/conns.csv")
	if code != 200 || !strings.Contains(csv, "结束原因") {
		t.Fatalf("csv export: %d %s", code, csv)
	}
}
