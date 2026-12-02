//go:build !agent && !client

package console

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestClientReleaseListAndDownload 校验发布目录扫描、校验值与下载路径穿越防护。
func TestClientReleaseListAndDownload(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "zz-1.0.0-mac.dmg"), []byte("dmgtata"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "zz-1.0.0-mac.dmg.sha256"), []byte("abcdef  zz-1.0.0-mac.dmg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "zz-1.0.0-win.exe"), []byte("exe"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Console{client: ClientConfig{ReleaseDir: dir}}

	pkgs := c.listClientPackages()
	if len(pkgs) != 2 {
		t.Fatalf("应列出 2 个安装包,得到 %d: %+v", len(pkgs), pkgs)
	}
	// 旁注 sha256 优先
	if pkgs[0].Name != "zz-1.0.0-mac.dmg" || pkgs[0].Platform != "macOS" || pkgs[0].SHA256 != "abcdef" {
		t.Fatalf("mac 包解析不符: %+v", pkgs[0])
	}
	if pkgs[1].Platform != "Windows" || pkgs[1].SHA256 == "" {
		t.Fatalf("win 包解析不符(应流式计算 sha256): %+v", pkgs[1])
	}

	// 正常下载
	r := httptest.NewRequest("GET", "/download/client/zz-1.0.0-mac.dmg", nil)
	r.SetPathValue("file", "zz-1.0.0-mac.dmg")
	w := httptest.NewRecorder()
	c.getClientFile(w, r, "boss")
	if w.Code != 200 || w.Body.String() != "dmgtata" {
		t.Fatalf("下载失败 code=%d body=%q", w.Code, w.Body.String())
	}

	// 路径穿越被拒
	r = httptest.NewRequest("GET", "/download/client/../secret", nil)
	r.SetPathValue("file", "../secret")
	w = httptest.NewRecorder()
	c.getClientFile(w, r, "boss")
	if w.Code != 404 {
		t.Fatalf("路径穿越应 404,得到 %d", w.Code)
	}
}

// TestUserBundleText 校验接入配置纯文本包含地址、指纹与下载入口。
func TestUserBundleText(t *testing.T) {
	c, _, _, _ := newTestConsole(t)
	c.client.Addr = "10.0.0.8:7000"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "zz-1.0.0-win.exe"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.client.ReleaseDir = dir

	r := httptest.NewRequest("GET", "/users/bundle?name=boss", nil)
	w := httptest.NewRecorder()
	c.userBundle(w, r, "boss")
	if w.Code != 200 {
		t.Fatalf("接入配置下载 code=%d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"boss", "10.0.0.8:7000", c.sg.TunnelPin().Colons(), "zz-1.0.0-win.exe", "使用步骤"} {
		if !strings.Contains(body, want) {
			t.Fatalf("接入配置缺少 %q:\n%s", want, body)
		}
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "zz-onboarding-boss.txt") {
		t.Fatalf("下载文件名不符: %q", cd)
	}
}

// TestDownloadAndUserEditRender 校验下载页与用户编辑页(含接入配置入口)可正常渲染。
func TestDownloadAndUserEditRender(t *testing.T) {
	c, _, _, _ := newTestConsole(t)
	c.client.Addr = "10.0.0.8:7000"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "zz-1.0.0-mac.dmg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.client.ReleaseDir = dir

	w := httptest.NewRecorder()
	c.pageDownload(w, httptest.NewRequest("GET", "/download", nil), "boss")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "zz-1.0.0-mac.dmg") {
		t.Fatalf("下载页渲染失败 code=%d", w.Code)
	}

	w = httptest.NewRecorder()
	c.pageUserEdit(w, httptest.NewRequest("GET", "/users/edit?name=boss", nil), "boss")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "/users/bundle?name=boss") {
		t.Fatalf("用户编辑页缺少接入配置入口 code=%d", w.Code)
	}
}

// TestUserBundleDerivedAddr 校验未配置 client_addr 时按请求主机 + 网关端口推导,
// 且显式配置优先于推导。
func TestUserBundleDerivedAddr(t *testing.T) {
	c, _, _, _ := newTestConsole(t)
	c.client.GatewayListen = "0.0.0.0:7000"

	r := httptest.NewRequest("GET", "/users/bundle?name=boss", nil)
	r.Host = "192.168.5.40:7001"
	w := httptest.NewRecorder()
	c.userBundle(w, r, "boss")
	if body := w.Body.String(); !strings.Contains(body, "服务器地址: 192.168.5.40:7000") {
		t.Fatalf("未按网关端口推导接入地址:\n%s", body)
	}

	// 显式配置优先:即使与控制台不同机也按配置展示。
	c.client.Addr = "10.0.0.8:7000"
	w = httptest.NewRecorder()
	c.userBundle(w, httptest.NewRequest("GET", "/users/bundle?name=boss", nil), "boss")
	if body := w.Body.String(); !strings.Contains(body, "服务器地址: 10.0.0.8:7000") {
		t.Fatalf("显式配置的接入地址未生效:\n%s", body)
	}
}

// TestUserBundleExternalDownload 校验配置外部下载地址后不再输出本地安装包清单,
// 下载页也直接给该地址。
func TestUserBundleExternalDownload(t *testing.T) {
	c, _, _, _ := newTestConsole(t)
	c.client.Addr = "10.0.0.8:7000"
	c.client.DownloadURL = "https://github.com/zchjeff/proxy_replace_vpn/releases/latest"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "zz-1.0.0-win.exe"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.client.ReleaseDir = dir

	w := httptest.NewRecorder()
	c.userBundle(w, httptest.NewRequest("GET", "/users/bundle?name=boss", nil), "boss")
	body := w.Body.String()
	if !strings.Contains(body, c.client.DownloadURL) {
		t.Fatalf("接入配置缺少外部下载地址:\n%s", body)
	}
	if strings.Contains(body, "zz-1.0.0-win.exe") {
		t.Fatalf("外部下载地址生效时不应列本地安装包:\n%s", body)
	}

	w = httptest.NewRecorder()
	c.pageDownload(w, httptest.NewRequest("GET", "/download", nil), "boss")
	if page := w.Body.String(); !strings.Contains(page, c.client.DownloadURL) || strings.Contains(page, "zz-1.0.0-win.exe") {
		t.Fatalf("下载页未按外部地址渲染:\n%s", page)
	}
}
