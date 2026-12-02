// Package updater 实现员工端的自更新内核:
// 检查版本清单、下载安装包、校验 SHA-256、启动安装。
// 更新源二选一:经 ZZ 服务端分发,或直接读公开 GitHub Release 的最新正式版。
//
// 设计约束:
//   - 纯 Go、不依赖 GUI/cgo,便于单元测试与三端复用;
//   - 只信任清单(控制台或 GitHub Release)里的 sha256;下载后必须逐字节校验才允许安装;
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

// userAgent 是请求 GitHub 时必填的 User-Agent。
const userAgent = "zz-updater"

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

// GitHubRepo 指向一个公开 GitHub 仓库作为更新源,只取最新正式版
// (releases/latest 天然排除 draft/prerelease)。
type GitHubRepo struct {
	Owner string
	Repo  string
	// Mirror 是安装包下载加速源前缀(如 https://ghfast.top/),下载时拼在完整 GitHub 地址
	// 之前(如 https://ghfast.top/https://github.com/...);仅用于安装包下载,版本清单仍直连
	// GitHub 作为 sha256 校验基准,前缀无法篡改校验依据。空表示不加速。
	Mirror string
	// WebBase 覆盖站点基址,默认 https://github.com;仅供测试注入。
	WebBase string
}

func (r *GitHubRepo) validate() error {
	if r == nil || strings.TrimSpace(r.Owner) == "" || strings.TrimSpace(r.Repo) == "" {
		return errors.New("updater: GitHub 仓库配置不完整(需 owner/repo)")
	}
	return nil
}

func (r *GitHubRepo) webBase() string {
	b := strings.TrimSpace(r.WebBase)
	if b == "" {
		b = "https://github.com"
	}
	return strings.TrimRight(b, "/")
}

// manifestURL 指向最新正式版的 latest.json 资产(稳定重定向,不占 API 配额)。
func (r *GitHubRepo) manifestURL() string {
	return r.webBase() + "/" + r.Owner + "/" + r.Repo + "/releases/latest/download/latest.json"
}

// fileURL 指向最新正式版里的同名资产。
func (r *GitHubRepo) fileURL(name string) string {
	return r.webBase() + "/" + r.Owner + "/" + r.Repo + "/releases/latest/download/" + url.PathEscape(name)
}

// mirrorFileURL 把完整安装包地址套到加速源前缀之后(如 https://ghfast.top/ + GitHub 地址);
// 未配置加速源时返回空串。仅用于安装包下载,清单仍直连 GitHub 作为校验基准。
func (r *GitHubRepo) mirrorFileURL(name string) string {
	m := strings.TrimRight(strings.TrimSpace(r.Mirror), "/")
	if m == "" {
		return ""
	}
	return m + "/" + r.fileURL(name)
}

// Source 是更新源:GitHub 非空时优先走 GitHub Release,否则用 BaseURL 指向的控制台。
type Source struct {
	BaseURL string
	GitHub  *GitHubRepo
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

// Check 从 baseURL(控制台基址)拉取 latest.json 并判断当前平台是否有新版本。
// channel 为空时按 "stable"。
func Check(ctx context.Context, hc *http.Client, baseURL, channel, current, goos, goarch string) (*Result, error) {
	return CheckSource(ctx, hc, Source{BaseURL: baseURL}, channel, current, goos, goarch)
}

// CheckSource 按 Source 选择更新源(GitHub 优先,否则控制台)检查新版本。
func CheckSource(ctx context.Context, hc *http.Client, src Source, channel, current, goos, goarch string) (*Result, error) {
	if src.GitHub != nil {
		return checkGitHub(ctx, hc, src.GitHub, current, goos, goarch)
	}
	return checkConsole(ctx, hc, src.BaseURL, channel, current, goos, goarch)
}

func checkConsole(ctx context.Context, hc *http.Client, baseURL, channel, current, goos, goarch string) (*Result, error) {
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
	return buildResult(current, m, goos, goarch), nil
}

// checkGitHub 从 GitHub Release 的稳定地址取 latest.json。仅支持最新正式版,忽略 channel。
func checkGitHub(ctx context.Context, hc *http.Client, repo *GitHubRepo, current, goos, goarch string) (*Result, error) {
	if err := repo.validate(); err != nil {
		return nil, err
	}
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, repo.manifestURL(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("updater: 获取 GitHub 版本清单失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errors.New("updater: GitHub 仓库尚无正式发行版(或仓库不可访问)")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("updater: 获取 GitHub 版本清单失败: HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest))
	if err != nil {
		return nil, fmt.Errorf("updater: 读取清单失败: %w", err)
	}
	m, err := ParseManifest(b)
	if err != nil {
		return nil, err
	}
	return buildResult(current, m, goos, goarch), nil
}

func buildResult(current string, m *Manifest, goos, goarch string) *Result {
	res := &Result{Current: current, Latest: m.Version, Notes: m.Notes, Manifest: m}
	if f, ok := m.FileFor(goos, goarch); ok {
		res.File = f
	}
	res.Available = IsNewer(current, m.Version) && res.File.Name != ""
	return res
}

// Download 从控制台基址下载安装包。
func Download(ctx context.Context, hc *http.Client, baseURL string, f File, destDir string) (string, error) {
	return DownloadSource(ctx, hc, Source{BaseURL: baseURL}, f, destDir)
}

// DownloadSource 按 Source 选择下载地址并下载、校验安装包。
// 校验失败会删除临时文件并报错。
func DownloadSource(ctx context.Context, hc *http.Client, src Source, f File, destDir string) (string, error) {
	if strings.TrimSpace(f.Name) == "" {
		return "", errors.New("updater: 安装包文件名为空")
	}
	if strings.TrimSpace(f.SHA256) == "" {
		return "", errors.New("updater: 清单缺少 sha256,拒绝下载")
	}
	var u string
	if src.GitHub != nil {
		if err := src.GitHub.validate(); err != nil {
			return "", err
		}
		u = src.GitHub.fileURL(f.Name)
		// 配置了加速镜像时优先经镜像下载(通常更快),失败回退直连 GitHub;
		// 两条路径都用清单里的 sha256 逐字节校验,镜像无法篡改校验基准。
		if mu := src.GitHub.mirrorFileURL(f.Name); mu != "" {
			if p, err := downloadURL(ctx, hc, mu, f, destDir); err == nil {
				return p, nil
			}
		}
	} else {
		u = joinBase(src.BaseURL, path.Join("updates/file", url.PathEscape(f.Name)))
	}
	return downloadURL(ctx, hc, u, f, destDir)
}

func downloadURL(ctx context.Context, hc *http.Client, u string, f File, destDir string) (string, error) {
	if destDir == "" {
		destDir = os.TempDir()
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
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
