//go:build !agent && !client

package signer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sourceTar 构造测试用源码归档(与 make agent-src 的产物同形:根下即源码)。
func sourceTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		hdr := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func archiveFiles(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[hdr.Name] = string(b)
	}
	return out
}

// 源码自建物料:包内带 Dockerfile/.dockerignore/src,compose 用 build:。
func TestBuildAgentPackageSourceMode(t *testing.T) {
	dir := t.TempDir()
	sg, err := Init(filepath.Join(dir, "keys"))
	if err != nil {
		t.Fatal(err)
	}
	src := sourceTar(t, map[string]string{
		"go.mod":                            "module zz\n",
		"cmd/zz/main.go":                    "package main\n",
		"internal/a/a.go":                   "package a\n",
		"docker/agent/docker-entrypoint.sh": "#!/bin/sh\n",
	})
	pkg, err := sg.BuildAgentPackage(filepath.Join(dir, "out"), AgentPackageOptions{
		CloudID:   "a",
		CapCIDRs:  []string{"10.0.0.0/8"},
		Tag:       "v1.2.3",
		SourceTar: src,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Mode != "source" || pkg.ImageRef != "zz-agent:a" {
		t.Fatalf("源码物料形态不符: mode=%q image=%q", pkg.Mode, pkg.ImageRef)
	}

	files := archiveFiles(t, pkg.ArchivePath)
	for _, want := range []string{
		"zz-agent-a/compose.yaml",
		"zz-agent-a/Dockerfile",
		"zz-agent-a/.dockerignore",
		"zz-agent-a/src/go.mod",
		"zz-agent-a/src/cmd/zz/main.go",
		"zz-agent-a/src/docker/agent/docker-entrypoint.sh",
	} {
		if _, ok := files[want]; !ok {
			t.Fatalf("物料缺少 %s(实际 %v)", want, keysOf(files))
		}
	}
	compose := files["zz-agent-a/compose.yaml"]
	for _, want := range []string{"build:", "context: .", `ZZ_VERSION: "v1.2.3"`, "docker compose up -d --build"} {
		if !strings.Contains(compose, want) {
			t.Fatalf("源码形态 compose 缺 %q:\n%s", want, compose)
		}
	}
	if !strings.Contains(files["zz-agent-a/.dockerignore"], "etc") {
		t.Fatal(".dockerignore 未排除 etc/(私钥不应进构建上下文)")
	}
	var manifest map[string]any
	if err := json.Unmarshal([]byte(files["zz-agent-a/manifest.json"]), &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest["mode"] != "source" || manifest["version"] != "v1.2.3" {
		t.Fatalf("manifest 形态不符: %v", manifest)
	}
	// 未指定 ListenPort 时保持默认 443(policy / compose / manifest 三处一致)。
	if pkg.ListenAddr != "0.0.0.0:443" {
		t.Fatalf("默认监听地址应为 0.0.0.0:443, got %q", pkg.ListenAddr)
	}
	if !strings.Contains(files["zz-agent-a/etc/zz/policy.yaml"], `listen: "0.0.0.0:443"`) {
		t.Fatal("policy.yaml 默认 listen 应为 0.0.0.0:443")
	}
	if !strings.Contains(compose, "安全组放行 443") {
		t.Fatal("compose 注释应提示默认端口 443")
	}
	if manifest["listen"] != "0.0.0.0:443" {
		t.Fatalf("manifest listen 应为 0.0.0.0:443, got %v", manifest["listen"])
	}
}

// endpoint 端口非 443 时,物料 policy/compose/manifest 必须同步,否则
// agent 听 443 而 ZZ 拨 4096,隧道永远连不上。
func TestBuildAgentPackageListenPort(t *testing.T) {
	dir := t.TempDir()
	sg, err := Init(filepath.Join(dir, "keys"))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := sg.BuildAgentPackage(filepath.Join(dir, "out"), AgentPackageOptions{
		CloudID:    "b",
		CapCIDRs:   []string{"10.0.0.0/8"},
		Tag:        "v9.9.9",
		ListenPort: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pkg.ListenAddr != "0.0.0.0:4096" {
		t.Fatalf("ListenAddr 应为 0.0.0.0:4096, got %q", pkg.ListenAddr)
	}
	files := archiveFiles(t, pkg.ArchivePath)
	if !strings.Contains(files["zz-agent-b/etc/zz/policy.yaml"], `listen: "0.0.0.0:4096"`) {
		t.Fatalf("policy.yaml 未写 endpoint 端口:\n%s", files["zz-agent-b/etc/zz/policy.yaml"])
	}
	if !strings.Contains(files["zz-agent-b/compose.yaml"], "安全组放行 4096") {
		t.Fatalf("compose 注释未同步端口:\n%s", files["zz-agent-b/compose.yaml"])
	}
	var manifest map[string]any
	if err := json.Unmarshal([]byte(files["zz-agent-b/manifest.json"]), &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest["listen"] != "0.0.0.0:4096" {
		t.Fatalf("manifest listen 应为 0.0.0.0:4096, got %v", manifest["listen"])
	}
}

// 物料内敏感文件(policy/cap/证书/私钥)必须保持 0600:
// agent 自检要求 cap.yaml 0600,解压侧(如 Windows 中转)丢权限会直接拒绝启动。
func TestBuildAgentPackageFileModes(t *testing.T) {
	dir := t.TempDir()
	sg, err := Init(filepath.Join(dir, "keys"))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := sg.BuildAgentPackage(filepath.Join(dir, "out"), AgentPackageOptions{
		CloudID:  "a",
		CapCIDRs: []string{"10.0.0.0/8"},
		Tag:      "v1.2.3",
	})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(pkg.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	modes := map[string]int64{} // name(去顶层目录) -> mode
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.SplitN(filepath.ToSlash(hdr.Name), "/", 2)
		if len(parts) == 2 {
			modes[parts[1]] = hdr.Mode
		}
	}
	// 必须严格 0600 的敏感文件:白名单与私钥(agent.crt 是公钥证书,0644 属常规)。
	for _, name := range []string{
		"etc/zz/policy.yaml",
		"etc/zz/cap.yaml",
		"etc/zz/certs/agent.key",
	} {
		mode, ok := modes[name]
		if !ok {
			t.Fatalf("物料缺少 %s", name)
		}
		if mode != 0o600 {
			t.Fatalf("物料内 %s 权限应为 0600,实际 %#o", name, mode)
		}
	}
	if mode, ok := modes["etc/zz/certs/agent.crt"]; !ok || mode != 0o644 {
		t.Fatalf("物料内 agent.crt 应存在且 0644(公钥证书),实际 %#o", mode)
	}
}

// 源码归档含路径穿越时整包拒绝。
func TestBuildAgentPackageRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	sg, err := Init(filepath.Join(dir, "keys"))
	if err != nil {
		t.Fatal(err)
	}
	src := sourceTar(t, map[string]string{"../evil.txt": "x"})
	if _, err := sg.BuildAgentPackage(filepath.Join(dir, "out"), AgentPackageOptions{
		CloudID: "a", SourceTar: src,
	}); err == nil {
		t.Fatal("含 ../ 的源码归档应被拒绝")
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
