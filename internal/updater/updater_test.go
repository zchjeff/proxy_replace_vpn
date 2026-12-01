package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.4.2", "1.4.2", 0},
		{"v1.5.0", "1.4.2", 1},
		{"1.4.2", "1.5.0", -1},
		{"1.4", "1.4.0", 0},
		{"1.10.0", "1.9.9", 1},
		{"1.5.0-rc1", "1.5.0", -1},
		{"1.5.0", "1.5.0-rc1", 1},
		{"dev", "0.0.1", -1},
	}
	for _, c := range cases {
		got := CompareVersions(c.a, c.b)
		if got != c.want {
			t.Errorf("CompareVersions(%q,%q)=%d want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestManifestFileFor(t *testing.T) {
	m := &Manifest{Version: "1.2.3", Platforms: map[string]File{
		"darwin/arm64":  {Name: "zz-1.2.3.pkg", SHA256: "aa"},
		"windows/amd64": {Name: "zz-setup-1.2.3.exe", SHA256: "bb"},
	}}
	if f, ok := m.FileFor("darwin", "arm64"); !ok || f.Name != "zz-1.2.3.pkg" {
		t.Fatalf("darwin/arm64 => %+v ok=%v", f, ok)
	}
	if _, ok := m.FileFor("linux", "amd64"); ok {
		t.Fatal("linux/amd64 不应命中")
	}
}

func TestParseManifestRejectsBadJSON(t *testing.T) {
	if _, err := ParseManifest([]byte(`{"version":`)); err == nil {
		t.Fatal("应报解析错误")
	}
	if _, err := ParseManifest([]byte(`{"notes":"x"}`)); err == nil {
		t.Fatal("缺 version 应报错")
	}
}

func TestCheckAndDownload(t *testing.T) {
	payload := []byte("fake-installer-bytes")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/updates/latest.json", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("channel"); got != "stable" {
			t.Errorf("channel=%q want stable", got)
		}
		fmt.Fprintf(w, `{"version":"1.5.0","notes":"fix","platforms":{"darwin/arm64":{"name":"zz.pkg","sha256":"%s","size":%d,"kind":"pkg"}}}`, hexSum, len(payload))
	})
	mux.HandleFunc("/updates/file/zz.pkg", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	res, err := Check(context.Background(), srv.Client(), srv.URL, "stable", "1.4.2", "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Available || res.Latest != "1.5.0" || res.File.Name != "zz.pkg" {
		t.Fatalf("unexpected result: %+v", res)
	}

	dir := t.TempDir()
	got, err := Download(context.Background(), srv.Client(), srv.URL, res.File, dir)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(got)
	if string(b) != string(payload) {
		t.Fatalf("downloaded bytes mismatch")
	}
	if filepath.Base(got) != "zz.pkg" {
		t.Fatalf("dest=%s", got)
	}
}

func TestDownloadChecksumMismatch(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/updates/file/zz.pkg", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("tampered"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	_, err := Download(context.Background(), srv.Client(), srv.URL, File{Name: "zz.pkg", SHA256: "deadbeef"}, dir)
	if err == nil {
		t.Fatal("校验失败应报错")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("失败后不应残留文件: %v", entries)
	}
}

func TestCheckNotAvailable(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/updates/latest.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"version":"1.4.2","platforms":{"darwin/arm64":{"name":"zz.pkg","sha256":"aa"}}}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	res, err := Check(context.Background(), srv.Client(), srv.URL, "stable", "1.4.2", "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if res.Available {
		t.Fatal("同版本不应提示可更新")
	}
}

func TestCheckAndDownloadGitHub(t *testing.T) {
	payload := []byte("gh-installer-bytes")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	mux := http.NewServeMux()
	mux.HandleFunc("/o/r/releases/latest/download/latest.json", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			t.Error("请求缺少 User-Agent")
		}
		fmt.Fprintf(w, `{"version":"2.0.0","notes":"gh","platforms":{"darwin/arm64":{"name":"zz.pkg","sha256":"%s","size":%d,"kind":"pkg"}}}`, hexSum, len(payload))
	})
	mux.HandleFunc("/o/r/releases/latest/download/zz.pkg", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	src := Source{GitHub: &GitHubRepo{Owner: "o", Repo: "r", WebBase: srv.URL}}
	res, err := CheckSource(context.Background(), srv.Client(), src, "stable", "1.9.0", "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Available || res.Latest != "2.0.0" || res.File.Name != "zz.pkg" {
		t.Fatalf("unexpected result: %+v", res)
	}

	dir := t.TempDir()
	got, err := DownloadSource(context.Background(), srv.Client(), src, res.File, dir)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(got)
	if string(b) != string(payload) {
		t.Fatalf("downloaded bytes mismatch")
	}
	if filepath.Base(got) != "zz.pkg" {
		t.Fatalf("dest=%s", got)
	}
}

func TestGitHubRepoInvalid(t *testing.T) {
	_, err := CheckSource(context.Background(), nil, Source{GitHub: &GitHubRepo{}}, "stable", "1.0.0", "darwin", "arm64")
	if err == nil {
		t.Fatal("空 owner/repo 应报错")
	}
}
