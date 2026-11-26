package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"zz/internal/policy"
)

func testKeys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func goodPackage(version uint64) *Package {
	return &Package{
		Cloud:        "a",
		Version:      version,
		IssuedAt:     time.Now(),
		Channels:     []Channel{{ChannelID: "ch-a-01", Proto: "tcp", Target: "10.0.0.5:3306", MaxSessions: 10, IdleTimeoutS: 1800}},
		AllowedCIDRs: []string{"10.0.0.0/8"},
		AllowedPorts: []uint16{3306},
	}
}

func testCap(t *testing.T) *policy.Set {
	t.Helper()
	s, err := policy.New([]string{"10.0.0.0/8"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVerifyOK(t *testing.T) {
	pub, priv := testKeys(t)
	p := goodPackage(1)
	blob := Encode(p)
	sig := Sign(priv, blob)
	got, err := VerifyBlob(blob, sig, pub, 0, testCap(t))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got.Cloud != "a" || len(got.Channels) != 1 {
		t.Fatalf("bad decode: %+v", got)
	}
	// 再推 v2
	p2 := goodPackage(2)
	blob2 := Encode(p2)
	if _, err := VerifyBlob(blob2, Sign(priv, blob2), pub, 1, testCap(t)); err != nil {
		t.Fatalf("verify v2: %v", err)
	}
}

func TestVerifyTampered(t *testing.T) {
	pub, priv := testKeys(t)
	blob := Encode(goodPackage(1))
	sig := Sign(priv, blob)
	blob[10] ^= 0x01 // 篡改一个字节
	if _, err := VerifyBlob(blob, sig, pub, 0, testCap(t)); err == nil {
		t.Fatal("tampered blob must be rejected")
	}
}

func TestVerifyRollback(t *testing.T) {
	pub, priv := testKeys(t)
	blob := Encode(goodPackage(1))
	if _, err := VerifyBlob(blob, Sign(priv, blob), pub, 2, testCap(t)); err == nil {
		t.Fatal("version rollback must be rejected")
	}
}

func TestVerifySameVersionReplayAccepted(t *testing.T) {
	pub, priv := testKeys(t)
	blob := Encode(goodPackage(1))
	if _, err := VerifyBlob(blob, Sign(priv, blob), pub, 1, testCap(t)); err != nil {
		t.Fatalf("same-version replay should verify for idempotent ACK: %v", err)
	}
}

func TestVerifyUnknownField(t *testing.T) {
	pub, priv := testKeys(t)
	blob := Encode(goodPackage(1))
	// 注入 cap_cidrs —— 攻击:试图用配置包覆盖本地 cap
	var m map[string]any
	if err := json.Unmarshal(blob, &m); err != nil {
		t.Fatal(err)
	}
	m["cap_cidrs"] = []string{"0.0.0.0/0"}
	blob2, _ := json.Marshal(m)
	if _, err := VerifyBlob(blob2, Sign(priv, blob2), pub, 0, testCap(t)); err == nil {
		t.Fatal("cap injection must be rejected")
	}
}

func TestVerifyAllowedNotSubsetOfCap(t *testing.T) {
	pub, priv := testKeys(t)
	p := goodPackage(1)
	p.AllowedCIDRs = []string{"0.0.0.0/0"}
	blob := Encode(p)
	if _, err := VerifyBlob(blob, Sign(priv, blob), pub, 0, testCap(t)); err == nil {
		t.Fatal("allowed exceeding cap must be rejected")
	}
}

func TestVerifyTargetOutOfRange(t *testing.T) {
	pub, priv := testKeys(t)
	p := goodPackage(1)
	p.Channels[0].Target = "192.168.1.1:3306" // 不在 10/8
	blob := Encode(p)
	if _, err := VerifyBlob(blob, Sign(priv, blob), pub, 0, testCap(t)); err == nil {
		t.Fatal("target outside allowed cidrs must be rejected")
	}
	p = goodPackage(1)
	p.Channels[0].Target = "10.0.0.5:22" // 端口不在 allowed
	blob = Encode(p)
	if _, err := VerifyBlob(blob, Sign(priv, blob), pub, 0, testCap(t)); err == nil {
		t.Fatal("target port outside allowed must be rejected")
	}
}

func TestVerifyHostnameTarget(t *testing.T) {
	pub, priv := testKeys(t)
	p := goodPackage(1)
	p.Channels[0].Target = "rds1.internal:3306" // 主机名:静态放行,运行时复查
	blob := Encode(p)
	if _, err := VerifyBlob(blob, Sign(priv, blob), pub, 0, testCap(t)); err != nil {
		t.Fatalf("hostname target should pass: %v", err)
	}
}

func TestParseWindow(t *testing.T) {
	if _, _, err := ParseWindow("", ""); err != nil {
		t.Fatalf("empty window should be valid: %v", err)
	}
	if _, _, err := ParseWindow("08:00", ""); err == nil {
		t.Fatal("half window should fail")
	}
	if _, _, err := ParseWindow("8:00", "20:00"); err == nil {
		t.Fatal("non-HH:MM should fail")
	}
	if _, _, err := ParseWindow("09:00", "09:00"); err == nil {
		t.Fatal("equal window should fail")
	}
	at := func(h, m int) time.Time { return time.Date(2026, 1, 1, h, m, 0, 0, time.Local) }
	if !WithinWindow("08:00", "20:00", at(9, 0)) || WithinWindow("08:00", "20:00", at(21, 0)) {
		t.Fatal("day window boundary wrong")
	}
	// 跨零点:22:00–06:00
	if !WithinWindow("22:00", "06:00", at(23, 0)) || !WithinWindow("22:00", "06:00", at(5, 0)) {
		t.Fatal("overnight window should include 23:00 and 05:00")
	}
	if WithinWindow("22:00", "06:00", at(12, 0)) {
		t.Fatal("overnight window should exclude noon")
	}
}
func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	if _, _, _, err := st.LoadLatest(); err != ErrNoConfig {
		t.Fatalf("want ErrNoConfig, got %v", err)
	}
	pub, priv := testKeys(t)
	blob := Encode(goodPackage(7))
	sig := Sign(priv, blob)
	if err := st.Store(7, blob, sig); err != nil {
		t.Fatal(err)
	}
	gotBlob, gotSig, v, err := st.LoadLatest()
	if err != nil {
		t.Fatal(err)
	}
	if v != 7 || string(gotBlob) != string(blob) || string(gotSig) != string(sig) {
		t.Fatal("round trip mismatch")
	}
	if _, err := VerifyBlob(gotBlob, gotSig, pub, 0, testCap(t)); err != nil {
		t.Fatalf("stored config should verify: %v", err)
	}
	// 文件存在性
	for _, f := range []string{"v7.json", "v7.sig", "current"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("missing %s: %v", f, err)
		}
	}
	// 旧版本仍在
	if err := st.Store(8, Encode(goodPackage(8)), Sign(priv, Encode(goodPackage(8)))); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "v7.json")); err != nil {
		t.Errorf("old version pruned: %v", err)
	}
}
