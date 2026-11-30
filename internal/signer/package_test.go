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
