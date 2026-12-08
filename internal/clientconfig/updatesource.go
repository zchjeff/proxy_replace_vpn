//go:build !agent

package clientconfig

import (
	"fmt"
	"net/url"
	"strings"

	"zz/internal/updater"
)

// NormalizeUpdateRepo 校验并规范化「owner/repo」形式的 GitHub 更新仓库;空串原样返回。
// GUI 与 CLI 共用(GitHub 源优先于控制台源)。
func NormalizeUpdateRepo(repo string) (string, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "", nil
	}
	owner, name, ok := strings.Cut(repo, "/")
	owner, name = strings.TrimSpace(owner), strings.TrimSpace(name)
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("更新仓库格式应为 owner/repo: %q", repo)
	}
	return owner + "/" + name, nil
}

// NormalizeUpdateMirror 校验下载加速源前缀(可选):空串原样返回;非空须为 http(s):// 地址,
// 去掉末尾斜杠。它只用于加速安装包下载(拼在完整 GitHub 地址前),清单仍直连 GitHub 校验。
func NormalizeUpdateMirror(mirror string) (string, error) {
	raw := strings.TrimSpace(mirror)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("下载加速源应为 http(s):// 开头的完整地址: %q", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// UpdateSourceFromValues 依据「更新地址 / GitHub 仓库 / 下载加速源」构造更新源:
// 仓库非空且合法时优先 GitHub;否则用更新地址;两者都为空时回落安装包内置仓库。
// 下载加速源仅对 GitHub 源生效(拼在安装包地址前加速),控制台源不走加速。
func UpdateSourceFromValues(urlText, repoText, mirrorText string) (updater.Source, error) {
	repo, err := NormalizeUpdateRepo(repoText)
	if err != nil {
		return updater.Source{}, err
	}
	mirror, merr := NormalizeUpdateMirror(mirrorText)
	if merr != nil {
		return updater.Source{}, merr
	}
	if repo == "" && strings.TrimSpace(urlText) == "" {
		repo = strings.TrimSpace(BuiltinUpdateGitHubRepo)
	}
	if repo != "" {
		owner, name, _ := strings.Cut(repo, "/")
		return updater.Source{GitHub: &updater.GitHubRepo{Owner: owner, Repo: name, Mirror: mirror}}, nil
	}
	raw := strings.TrimSpace(urlText)
	u, perr := url.Parse(raw)
	if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return updater.Source{}, fmt.Errorf("更新地址应为 http(s):// 开头的完整地址: %q", raw)
	}
	return updater.Source{BaseURL: strings.TrimRight(raw, "/")}, nil
}

// UpdateSourceFromConfig 依据配置决定更新源(update_github_repo 优先,其次 update_url,
// 都为空时回落安装包内置仓库);update_mirror 是加速前缀,仅加速 GitHub 安装包下载。
func UpdateSourceFromConfig(cfg ClientConfig) (updater.Source, error) {
	return UpdateSourceFromValues(cfg.UpdateURL, cfg.UpdateGitHubRepo, cfg.UpdateMirror)
}
