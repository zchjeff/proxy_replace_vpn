package server

import (
	"context"
	"crypto/tls"
	"log/slog"
	"strings"
	"testing"
	"time"

	"zz/internal/notify"
	"zz/internal/signer"
	"zz/internal/store"
)

// TestBackoffCap 已上线过的 agent 掉线重拨封顶 30s(PROJECT.md「上线发现与心跳」表):
// agent 重启/升级是常规运维动作,重连恢复必须快,不允许重新拉长到 2m/5m。
func TestBackoffCap(t *testing.T) {
	if last := backoffs[len(backoffs)-1]; last != 30*time.Second {
		t.Fatalf("backoffs 尾档应为 30s 封顶,实际 %s", last)
	}
	for i, d := range backoffs {
		if d > 30*time.Second {
			t.Fatalf("backoffs[%d]=%s 超过 30s 封顶", i, d)
		}
	}
}

// TestTunnelEnsureRestartStop 覆盖运行期 agent 上线/换包/清理的生命周期:
// Ensure 起管理循环,Restart 换 endpoint/指纹,Stop 取消并退出。
func TestTunnelEnsureRestartStop(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sg, err := signer.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCloud(context.Background(), "a", "测试云A"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr := NewTunnelMgr(st, sg, tls.Certificate{}, dir, notify.New(""), slog.Default())
	agentID, err := st.UpsertAgent(ctx, "a", "agent-a", "127.0.0.1:1", strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	ag := store.Agent{ID: agentID, CloudID: "a", Name: "agent-a", Endpoint: "127.0.0.1:1", CertFP: strings.Repeat("0", 64)}
	// 模拟“曾经上线过”的 agent:掉线才应告警;等待上线的 agent 不应刷告警。
	if err := st.UpdateAgentStatus(ctx, agentID, "online"); err != nil {
		t.Fatal(err)
	}

	mgr.Ensure(ctx, ag)
	if !mgr.Running("a") {
		t.Fatal("Ensure did not start manage loop")
	}
	// 拨号必然失败,应落一条隧道/握手告警(证明运行期轮询确实在跑)。
	deadline := time.Now().Add(12 * time.Second)
	for {
		alerts, _ := st.ListAlerts(ctx, 10, false)
		if len(alerts) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("dial failure did not record an alert")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 换 endpoint/指纹必须能重新拨号,而不是等进程重启。
	mgr.Restart(ctx, ag)
	if !mgr.Running("a") {
		t.Fatal("Restart did not start manage loop")
	}

	// 云清理后管理循环必须退出(否则每个退避周期空探)。
	mgr.Stop("a")
	deadline = time.Now().Add(12 * time.Second)
	for mgr.Running("a") {
		if time.Now().After(deadline) {
			t.Fatal("Stop did not stop manage loop")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestNextConfigRetry 配置被拒后的重推退避:3s 起翻倍,30s 封顶,不会无限拉长也不会退回死循环。
func TestNextConfigRetry(t *testing.T) {
	cases := []struct{ in, want time.Duration }{
		{configPollEvery, 6 * time.Second},
		{6 * time.Second, 12 * time.Second},
		{12 * time.Second, 24 * time.Second},
		{24 * time.Second, configRetryMax},
		{configRetryMax, configRetryMax},
	}
	for _, c := range cases {
		if got := nextConfigRetry(c.in); got != c.want {
			t.Fatalf("nextConfigRetry(%s)=%s, want %s", c.in, got, c.want)
		}
	}
	if configRetryMax > time.Minute {
		t.Fatalf("重推退避上限 %s 过长:上机改完 cap 后自愈太慢", configRetryMax)
	}
}
