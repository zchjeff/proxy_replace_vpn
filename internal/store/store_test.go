package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func newStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, context.Background()
}

func seedChannel(t *testing.T, st *Store, ctx context.Context) (*User, *Channel) {
	t.Helper()
	if err := st.UpsertCloud(ctx, "a", "测试云A"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCloudCap(ctx, "a", []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	uid, err := st.UpsertUser(ctx, "alice", "hash")
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.UserByID(ctx, uid)
	if err != nil || u == nil {
		t.Fatalf("user: %v", err)
	}
	ch := &Channel{ChannelID: "ch-a-01", CloudID: "a", Name: "a-rds", Proto: "tcp",
		Target: "10.0.0.5:3306", MaxSessions: 4, IdleTimeoutS: 1800, Enabled: true, CreatedBy: "tester"}
	if err := st.UpsertChannel(ctx, ch); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetChannel(ctx, "ch-a-01")
	if err != nil || got == nil {
		t.Fatalf("channel: %v", err)
	}
	return u, got
}

func TestCloudMetaAndAgentStats(t *testing.T) {
	st, ctx := newStore(t)
	if err := st.UpsertCloud(ctx, "a", "测试云A"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCloudMeta(ctx, "a", "aliyun-acct", "1.2.3.4:443"); err != nil {
		t.Fatal(err)
	}
	clouds, err := st.ListClouds(ctx)
	if err != nil || len(clouds) != 1 {
		t.Fatalf("clouds: %v %v", clouds, err)
	}
	if clouds[0].Account != "aliyun-acct" || clouds[0].Endpoint != "1.2.3.4:443" {
		t.Fatalf("meta not persisted: %+v", clouds[0])
	}

	id, err := st.UpsertAgent(ctx, "a", "agent-a", "1.2.3.4:443", "fp")
	if err != nil {
		t.Fatal(err)
	}
	want := AgentStats{ConfigVersion: 7, ConfigSha256: "abc", UptimeS: 60, Streams: 3, Backends: 4, RTTms: 12, FD: 42, MemKB: 1024}
	b, _ := json.Marshal(want)
	if err := st.UpdateAgentStats(ctx, id, string(b)); err != nil {
		t.Fatal(err)
	}
	agents, err := st.ListAgents(ctx)
	if err != nil || len(agents) != 1 {
		t.Fatalf("agents: %v %v", agents, err)
	}
	got := agents[0].Stats()
	if got.ConfigVersion != want.ConfigVersion || got.RTTms != want.RTTms || got.FD != want.FD || got.MemKB != want.MemKB {
		t.Fatalf("stats mismatch: %+v", got)
	}
	if agents[0].Status != "online" || agents[0].LastSeen == 0 {
		t.Fatalf("stats should mark online + last_seen: %+v", agents[0])
	}
	lastSeen := agents[0].LastSeen
	if err := st.UpdateAgentStatus(ctx, id, "offline"); err != nil {
		t.Fatal(err)
	}
	agents, _ = st.ListAgents(ctx)
	if agents[0].Status != "offline" {
		t.Fatalf("offline not set: %+v", agents[0])
	}
	if agents[0].LastSeen != lastSeen {
		t.Fatalf("offline must not refresh last_seen: %+v", agents[0])
	}
}

func TestPersonalAndGroupGrants(t *testing.T) {
	st, ctx := newStore(t)
	u, ch := seedChannel(t, st, ctx)

	if err := st.GrantUser(ctx, u.ID, ch.ID); err != nil {
		t.Fatal(err)
	}
	ok, err := st.UserHasGrant(ctx, u.ID, ch.ChannelID)
	if err != nil || !ok {
		t.Fatalf("personal grant not effective: %v %v", ok, err)
	}
	list, err := st.ListUserGrants(ctx, u.ID)
	if err != nil || len(list) != 1 || list[0] != ch.ChannelID {
		t.Fatalf("list user grants: %v %v", list, err)
	}
	if err := st.RevokeUser(ctx, u.ID, ch.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeUser(ctx, u.ID, ch.ID); !errors.Is(err, ErrGrantNotFound) {
		t.Fatalf("second revoke want ErrGrantNotFound, got %v", err)
	}

	gid, err := st.UpsertGroup(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddUserToGroup(ctx, u.ID, gid); err != nil {
		t.Fatal(err)
	}
	if err := st.Grant(ctx, gid, ch.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.UserHasGrant(ctx, u.ID, ch.ChannelID); !ok {
		t.Fatal("group grant not effective")
	}
	if err := st.RemoveUserFromGroup(ctx, u.ID, gid); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.UserHasGrant(ctx, u.ID, ch.ChannelID); ok {
		t.Fatal("removed user still has group grant")
	}
}

func TestRenameAndDeleteGroup(t *testing.T) {
	st, ctx := newStore(t)
	u, ch := seedChannel(t, st, ctx)

	gid, err := st.UpsertGroup(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Grant(ctx, gid, ch.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.AddUserToGroup(ctx, u.ID, gid); err != nil {
		t.Fatal(err)
	}

	// 改名:id 不变,成员与授权按 group_id 关联,应自动保留。
	if err := st.RenameGroup(ctx, gid, "prod"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if groups, _ := st.ListGroups(ctx); len(groups) != 1 || groups[0].Name != "prod" {
		t.Fatalf("rename not applied: %+v", groups)
	}
	if grants, _ := st.GroupGrants(ctx, gid); len(grants) != 1 || grants[0] != "ch-a-01" {
		t.Fatalf("rename must keep grants: %v", grants)
	}
	if members, _ := st.GroupMembers(ctx, gid); len(members) != 1 || members[0] != "alice" {
		t.Fatalf("rename must keep members: %v", members)
	}

	// 改成已存在的组名 → ErrGroupExists。
	if _, err := st.UpsertGroup(ctx, "qa"); err != nil {
		t.Fatal(err)
	}
	if err := st.RenameGroup(ctx, gid, "qa"); !errors.Is(err, ErrGroupExists) {
		t.Fatalf("rename to existing want ErrGroupExists, got %v", err)
	}

	// 删除:组行、授权、成员关系一并清除,并返回被移除的通道与成员。
	channels, members, err := st.DeleteGroup(ctx, gid)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(channels) != 1 || channels[0] != "ch-a-01" {
		t.Fatalf("delete should report channel: %v", channels)
	}
	if len(members) != 1 || members[0] != "alice" {
		t.Fatalf("delete should report member: %v", members)
	}
	if grants, _ := st.GroupGrants(ctx, gid); len(grants) != 0 {
		t.Fatalf("delete left grants: %v", grants)
	}
	if members, _ := st.GroupMembers(ctx, gid); len(members) != 0 {
		t.Fatalf("delete left members: %v", members)
	}
	if groups, _ := st.ListGroups(ctx); len(groups) != 1 || groups[0].Name != "qa" {
		t.Fatalf("delete should remove only target group: %+v", groups)
	}
}

func TestConnCloseReasonPersisted(t *testing.T) {
	st, ctx := newStore(t)
	u, ch := seedChannel(t, st, ctx)
	id, err := st.ConnStart(ctx, u.ID, ch.ChannelID, "a", "10.8.0.23", "10.0.0.9:3306")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ConnEnd(ctx, id, 11, 22, "权限吊销"); err != nil {
		t.Fatal(err)
	}
	logs, err := st.ListConnLogsByChannel(ctx, ch.ChannelID, 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs: %v %v", logs, err)
	}
	if logs[0].CloseReason != "权限吊销" || logs[0].BytesIn != 11 || logs[0].BytesOut != 22 {
		t.Fatalf("close reason/bytes not persisted: %+v", logs[0])
	}
	if logs[0].SourceAddr != "10.8.0.23" || logs[0].Target != "10.0.0.9:3306" {
		t.Fatalf("source/target not persisted: %+v", logs[0])
	}
	all, err := st.ListConnLogs(ctx, 10)
	if err != nil || len(all) != 1 || all[0].CloseReason != "权限吊销" {
		t.Fatalf("global conn logs: %+v %v", all, err)
	}
}

func TestPackageCleanup(t *testing.T) {
	st, ctx := newStore(t)
	if err := st.UpsertCloud(ctx, "a", "云A"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCloud(ctx, "b", "云B"); err != nil {
		t.Fatal(err)
	}
	agA, err := st.UpsertAgent(ctx, "a", "agent-a", "1.1.1.1:443", "fp-a")
	if err != nil {
		t.Fatal(err)
	}
	agB, err := st.UpsertAgent(ctx, "b", "agent-b", "2.2.2.2:443", "fp-b")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.SavePackage(ctx, agA, "tok-a", "/tmp/a.tgz", "sha-a", now.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePackage(ctx, agB, "tok-b", "/tmp/b.tgz", "sha-b", now.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePackage(ctx, agB, "tok-c", "/tmp/c.tgz", "sha-c", now.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	paths, err := st.DeletePackagesForCloud(ctx, "a")
	if err != nil || len(paths) != 1 || paths[0] != "/tmp/a.tgz" {
		t.Fatalf("delete packages for cloud: %v %v", paths, err)
	}

	// 过期包与已消费包都应在清理时返回。
	if _, err := st.ConsumePackage(ctx, "tok-c"); err != nil {
		t.Fatal(err)
	}
	paths, err = st.PurgeExpiredPackages(ctx, now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range paths {
		got[p] = true
	}
	if !got["/tmp/b.tgz"] || !got["/tmp/c.tgz"] || got["/tmp/a.tgz"] {
		t.Fatalf("purge expired/consumed packages: %v", paths)
	}
}

func TestAlertMergeAndResolve(t *testing.T) {
	st, ctx := newStore(t)
	if err := st.AddAlert(ctx, "a", "heartbeat", "第一次"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddAlert(ctx, "a", "heartbeat", "第二次"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddAlert(ctx, "a", "handshake", "指纹不匹配"); err != nil {
		t.Fatal(err)
	}
	open, err := st.ListAlerts(ctx, 10, false)
	if err != nil || len(open) != 2 {
		t.Fatalf("alerts should merge same kind: %v %v", open, err)
	}
	var hb Alert
	for _, a := range open {
		if a.Kind == "heartbeat" {
			hb = a
		}
	}
	if hb.Detail != "第二次" {
		t.Fatalf("merged alert should keep latest detail: %+v", hb)
	}
	if err := st.ResolveAlert(ctx, hb.ID, "已处理"); err != nil {
		t.Fatal(err)
	}
	open, _ = st.ListAlerts(ctx, 10, false)
	if len(open) != 1 {
		t.Fatalf("resolved alert still open: %+v", open)
	}
	all, _ := st.ListAlerts(ctx, 10, true)
	if len(all) != 2 {
		t.Fatalf("includeResolved: %+v", all)
	}
	for _, a := range all {
		if a.ID == hb.ID && (a.Note != "已处理" || a.ResolvedAt == 0 || a.ResolvedAt > time.Now().Unix()) {
			t.Fatalf("resolve note/time: %+v", a)
		}
	}
}

func TestChannelConstraintsPersist(t *testing.T) {
	st, ctx := newStore(t)
	if err := st.UpsertCloud(ctx, "a", "测试云A"); err != nil {
		t.Fatal(err)
	}
	ch := &Channel{ChannelID: "ch-a-01", CloudID: "a", Name: "a-rds", Proto: "tcp",
		Target: "10.0.0.5:3306", MaxSessions: 4, IdleTimeoutS: 1800, Enabled: true,
		TimeFrom: "08:00", TimeTo: "20:00", BandwidthKBps: 512}
	if err := st.UpsertChannel(ctx, ch); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetChannel(ctx, "ch-a-01")
	if err != nil || got == nil {
		t.Fatalf("get: %v", err)
	}
	if got.TimeFrom != "08:00" || got.TimeTo != "20:00" || got.BandwidthKBps != 512 {
		t.Fatalf("constraints not persisted: %+v", got)
	}
	got.TimeFrom, got.TimeTo, got.BandwidthKBps = "22:00", "06:00", 0
	if err := st.UpsertChannel(ctx, got); err != nil {
		t.Fatal(err)
	}
	got2, _ := st.GetChannel(ctx, "ch-a-01")
	if got2.TimeFrom != "22:00" || got2.TimeTo != "06:00" || got2.BandwidthKBps != 0 {
		t.Fatalf("constraints not updated: %+v", got2)
	}
}

// SetAgentCap 把 agent 上报的本机 cap 并进 stats_json,不能冲掉心跳统计。
func TestSetAgentCap(t *testing.T) {
	st, ctx := newStore(t)
	if err := st.UpsertCloud(ctx, "a", "云A"); err != nil {
		t.Fatal(err)
	}
	id, err := st.UpsertAgent(ctx, "a", "agent-a", "1.2.3.4:443", "fp")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := json.Marshal(AgentStats{ConfigVersion: 3, Streams: 2, FD: 9})
	if err := st.UpdateAgentStats(ctx, id, string(first)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetAgentCap(ctx, id, []string{"172.31.11.0/24", "192.168.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	agents, err := st.ListAgents(ctx)
	if err != nil || len(agents) != 1 {
		t.Fatalf("agents: %v %v", agents, err)
	}
	got := agents[0].Stats()
	if len(got.CapCIDRs) != 2 || got.CapCIDRs[1] != "192.168.0.0/16" {
		t.Fatalf("cap 未落库: %+v", got.CapCIDRs)
	}
	if got.ConfigVersion != 3 || got.Streams != 2 || got.FD != 9 {
		t.Fatalf("cap 覆盖了心跳统计: %+v", got)
	}
	// 空 cap(旧 agent 不带字段)不改库。
	if err := st.SetAgentCap(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	agents, _ = st.ListAgents(ctx)
	if len(agents[0].Stats().CapCIDRs) != 2 {
		t.Fatalf("空 cap 不应清掉已有值: %+v", agents[0].Stats().CapCIDRs)
	}
}
