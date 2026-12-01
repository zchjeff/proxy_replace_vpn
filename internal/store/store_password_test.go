package store

import (
	"context"
	"testing"
)

// TestSetUserPasswordKeepsStatus 改密只换哈希,不应像 UpsertUser 那样把 status 强设回 active。
func TestSetUserPasswordKeepsStatus(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	uid, err := st.UpsertUser(ctx, "bob", "hash-old")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	if err := st.SetUserStatus(ctx, uid, "disabled"); err != nil {
		t.Fatalf("SetUserStatus: %v", err)
	}
	if err := st.SetUserPassword(ctx, uid, "hash-new"); err != nil {
		t.Fatalf("SetUserPassword: %v", err)
	}
	u, err := st.UserByName(ctx, "bob")
	if err != nil || u == nil {
		t.Fatalf("UserByName: %v %v", u, err)
	}
	if u.PasswordHash != "hash-new" {
		t.Fatalf("密码哈希 = %q,期望 hash-new", u.PasswordHash)
	}
	if u.Status != "disabled" {
		t.Fatalf("status 被改成 %q,改密不应动 status", u.Status)
	}
}

// TestRevokeUserTokens 只清空指定账号的 token,不影响其他账号。
func TestRevokeUserTokens(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	u1, _ := st.UpsertUser(ctx, "alice", "h")
	u2, _ := st.UpsertUser(ctx, "carol", "h")
	if err := st.SaveToken(ctx, u1, "access", "tok-a", 1<<40); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if err := st.SaveToken(ctx, u2, "access", "tok-c", 1<<40); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if err := st.RevokeUserTokens(ctx, u1); err != nil {
		t.Fatalf("RevokeUserTokens: %v", err)
	}
	if id, _, err := st.TokenByHash(ctx, "tok-a"); err != nil || id != 0 {
		t.Fatalf("alice token 未清除: id=%d err=%v", id, err)
	}
	if id, _, err := st.TokenByHash(ctx, "tok-c"); err != nil || id != u2 {
		t.Fatalf("carol token 被误删: id=%d err=%v", id, err)
	}
}
