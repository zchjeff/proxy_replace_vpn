// Package updater 实现员工端「经 ZZ 服务端分发」的自更新内核:
// 检查版本清单、下载安装包、校验 SHA-256、启动安装。
//
// 设计约束:
//   - 纯 Go、不依赖 GUI/cgo,便于单元测试与三端复用;
//   - 只信任服务端下发的清单里的 sha256;下载后必须逐字节校验才允许安装;
//   - 不做静默提权:macOS 交给系统 installer / Windows 交给 setup.exe / Linux xdg-open,
//     具体安装确认由系统弹窗完成(当前安装包未签名,不能也不应静默)。
package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// maxManifest 限制清单体积,防止恶意超大响应。
const maxManifest = 1 << 20 // 1 MiB

// maxPackage 限制单个安装包体积(2 GiB),防止写满磁盘。
const maxPackage = int64(2 << 30)

// File 是某平台的一份安装包描述。
type File struct {
	Name   string `json:"name"`   // 文件名,如 zz-1.4.2.dmg
	SHA256 string `json:"sha256"` // 小写十六进制
	Size   int64  `json:"size"`   // 字节数,0 表示未知
	Kind   string `json:"kind"`   // dmg/pkg/exe/msi/appimage/deb/rpm
}

// Manifest 是服务端下发的版本清单 latest.json。
type Manifest struct {
	Version    string          `json:"version"`
	Notes      string          `json:"notes"`
	ReleasedAt string          `json:"released_at"`
	Platforms  map[string]File `json:"platforms"` // key 形如 "darwin/arm64"
}

// PlatformKey 返回清单里使用的平台键,如 "darwin/arm64"、"windows/amd64"。
func PlatformKey(goos, goarch string) string { return goos + "/" + goarch }

// FileFor 取当前平台对应的安装包;找不到返回 ok=false。
func (m *Manifest) FileFor(goos, goarch string) (File, bool) {
	if m == nil {
		return File{}, false
	}
	if f, ok := m.Platforms[PlatformKey(goos, goarch)]; ok {
		return f, true
	}
	// 退一步:只按 OS 匹配(清单可能用 "darwin/any")。
	if f, ok := m.Platforms[goos+"/any"]; ok {
		return f, true
	}
	return File{}, false
}

// Result 是一次检查的结论。
type Result struct {
	Current   string    // 当前版本
	Latest    string    // 清单版本
	Available bool      // 是否有更新
	Notes     string    // 更新说明
	File      File      // 目标安装包
	Manifest  *Manifest // 原始清单
}

// ParseManifest 解析并做最基本的校验。
func ParseManifest(b []byte) (*Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("updater: 解析清单失败: %w", err)
	}
	if strings.TrimSpace(m.Version) == "" {
		return nil, errors.New("updater: 清单缺少 version")
	}
	return &m, nil
}

// CompareVersions 比较两个版本号,返回 -1/0/1。忽略前导 v;支持
// "1.4.2"、"v1.5.0"、"1.5.0-rc1" 这类形态(带预发布后缀者小于同号正式版)。
func CompareVersions(a, b string) int {
	am, ap := splitVer(a)
	bm, bp := splitVer(b)
	if c := compareNums(am, bm); c != 0 {
		return c
	}
	// 主版本相同:无预发布 > 有预发布。
	switch {
	case ap == "" && bp != "":
		return 1
	case ap != "" && bp == "":
		return -1
	default:
		return strings.Compare(ap, bp)
	}
}

// IsNewer 报告 latest 是否比 current 新。
func IsNewer(current, latest string) bool { return CompareVersions(latest, current) > 0 }

func splitVer(v string) (nums []int, pre string) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	if i := strings.IndexByte(v, '+'); i >= 0 { // 丢弃 build 元数据
		v = v[:i]
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		pre = v[i+1:]
		v = v[:i]
	}
	if v == "" {
		return nil, pre
	}
	for _, p := range strings.Split(v, ".") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			n = 0
		}
		nums = append(nums, n)
	}
	return nums, pre
}

func compareNums(a, b []int) int {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
	}
	return 0
}

// joinBase 拼接基址与路径,保留基址可能带的前缀。
func joinBase(base, p string) string {
	if strings.HasSuffix(base, "/") {
		return base + strings.TrimPrefix(p, "/")
	}
	return base + "/" + strings.TrimPrefix(p, "/")
}

// Check 从 baseURL 拉取 latest.json 并判断当前平台是否有新版本。
// channel 为空时按 "stable"。
func Check(ctx context.Context, hc *http.Client, baseURL, channel, current, goos, goarch string) (*Result, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return nil, errors.New("updater: 未配置更新服务地址")
	}
	if channel == "" {
		channel = "stable"
	}
	u, err := url.Parse(joinBase(baseURL, "updates/latest.json"))
	if err != nil {
		return nil, fmt.Errorf("updater: 更新地址无效: %w", err)
	}
	q := u.Query()
	q.Set("channel", channel)
	u.RawQuery = q.Encode()

	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("updater: 获取版本清单失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errors.New("updater: 服务端尚未发布任何版本")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("updater: 获取版本清单失败: HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest))
	if err != nil {
		return nil, fmt.Errorf("updater: 读取清单失败: %w", err)
	}
	m, err := ParseManifest(b)
	if err != nil {
		return nil, err
	}
	res := &Result{Current: current, Latest: m.Version, Notes: m.Notes, Manifest: m}
	if f, ok := m.FileFor(goos, goarch); ok {
		res.File = f
	}
	res.Available = IsNewer(current, m.Version) && res.File.Name != ""
	return res, nil
}

// Download 把 File 下载到 destDir,校验大小与 sha256,成功返回完整路径。
// 校验失败会删除临时文件并报错。
func Download(ctx context.Context, hc *http.Client, baseURL string, f File, destDir string) (string, error) {
	if strings.TrimSpace(f.Name) == "" {
		return "", errors.New("updater: 安装包文件名为空")
	}
	if strings.TrimSpace(f.SHA256) == "" {
		return "", errors.New("updater: 清单缺少 sha256,拒绝下载")
	}
	if destDir == "" {
		destDir = os.TempDir()
	}
	u := joinBase(baseURL, path.Join("updates/file", url.PathEscape(f.Name)))
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("updater: 下载安装包失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("updater: 下载安装包失败: HTTP %d", resp.StatusCode)
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return "", err
	}
	dest := filepath.Join(destDir, filepath.Base(f.Name))
	tmp := dest + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), io.LimitReader(resp.Body, maxPackage+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("updater: 写入安装包失败: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return "", closeErr
	}
	if n > maxPackage {
		_ = os.Remove(tmp)
		return "", errors.New("updater: 安装包超过大小上限")
	}
	if f.Size > 0 && n != f.Size {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("updater: 安装包大小不符(期望 %d,实际 %d)", f.Size, n)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, f.SHA256) {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("updater: 校验失败(期望 %s,实际 %s)", f.SHA256, got)
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return dest, nil
}

// VerifySHA256 校验本地文件的 sha256(供已下载包复用)。
func VerifySHA256(file, want string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("updater: 校验失败(期望 %s,实际 %s)", want, got)
	}
	return nil
}

// Launch 用系统方式打开已下载的安装包。不等待、不提权,安装确认交给系统。
func Launch(file string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", file).Start()
	case "windows":
		// start 由 cmd 解析,空标题占位避免把带空格路径当成标题。
		return exec.Command("cmd", "/c", "start", "", file).Start()
	default:
		return exec.Command("xdg-open", file).Start()
	}
}
