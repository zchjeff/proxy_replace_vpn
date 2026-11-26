//go:build !agent && !client

package console

import (
	"context"
	"testing"

	"zz/internal/store"
)

func TestImportPreviewClassifiesAndValidates(t *testing.T) {
	c, st, _, _ := newTestConsole(t)
	ctx := context.Background()
	if err := st.UpsertCloud(ctx, "imp", "导入云"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCloudCap(ctx, "imp", []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCloudPolicy(ctx, "imp", store.CloudPolicy{AllowedCIDRs: []string{"10.1.0.0/16"}, AllowedPorts: []uint16{3306}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertGroup(ctx, "dev"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChannel(ctx, &store.Channel{ChannelID: "ch-imp-old", CloudID: "imp", Name: "imp-old", Proto: "tcp", Target: "10.1.1.1:3306", MaxSessions: 4, IdleTimeoutS: 1800, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	src := `
channels:
  - name: imp-new
    cloud: imp
    channel_id: ch-imp-new
    target: 10.1.1.2:3306
    groups: [dev]
  - name: imp-old
    cloud: imp
    channel_id: ch-imp-old
    target: 10.1.1.9:3306
    groups: [dev]
  - name: imp-bad
    cloud: imp
    target: 10.1.1.3:5432
    groups: [nope]
`
	chans, err := parseImportYAML(src)
	if err != nil {
		t.Fatal(err)
	}
	rows := c.importPreview(&importCtx{ctx: ctx, actor: "admin"}, chans)
	if len(rows) != 3 {
		t.Fatalf("want 3 rows, got %d", len(rows))
	}
	if rows[0].Action != "新增" || !rows[0].Valid {
		t.Fatalf("row0 = %+v", rows[0])
	}
	if rows[1].Action != "更新" || len(rows[1].Changes) == 0 {
		t.Fatalf("row1 = %+v", rows[1])
	}
	if rows[2].Action != "错误" || rows[2].Valid {
		t.Fatalf("row2 = %+v", rows[2])
	}
	if _, add, upd, _, bad := importStats(rows); add != 1 || upd != 1 || bad != 1 {
		t.Fatalf("stats add=%d upd=%d bad=%d", add, upd, bad)
	}
}

func TestParseIdleAcceptsDurationAndSeconds(t *testing.T) {
	if n, err := parseIdle("30m", 1); err != nil || n != 1800 {
		t.Fatalf("30m -> %d, %v", n, err)
	}
	if n, err := parseIdle("90", 1); err != nil || n != 90 {
		t.Fatalf("90 -> %d, %v", n, err)
	}
	if _, err := parseIdle("-1m", 1); err == nil {
		t.Fatal("negative duration should fail")
	}
}
