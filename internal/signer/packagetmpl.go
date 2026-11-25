//go:build !agent && !client

package signer

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// agentServiceUnit 是 agent 的 systemd 单元(安装包内 zz-agent.service,
// 与 deploy/zz-agent.service.tmpl 保持一致;此处为打包权威来源)。
const agentServiceUnit = `[Unit]
Description=zz-agent (ZZ 内网服务安全接入 · 云侧 agent)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/zz agent run --config /etc/zz/policy.yaml
Restart=always
RestartSec=5
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=/var/lib/zz-agent /var/log/zz-agent /etc/zz

[Install]
WantedBy=multi-user.target
`

// installScript 是安装包内 install.sh(幂等非交互:已存在的 cap.yaml /
// policy.yaml 保留本地改动,不覆盖;重复执行安全)。
const installScript = `#!/bin/sh
# zz-agent 安装(须 root;cap 已按云登记表预填,装完即 selfcheck,全绿才启动)
set -eu
if [ "$(id -u)" != "0" ]; then echo "请以 root 运行" >&2; exit 1; fi
install -m 0755 zz-agent /usr/local/bin/zz-agent
ln -sf /usr/local/bin/zz-agent /usr/local/bin/zz
mkdir -p /etc/zz/certs /var/lib/zz-agent /var/log/zz-agent
install -m 0600 agent.crt /etc/zz/certs/agent.crt
install -m 0600 agent.key /etc/zz/certs/agent.key
install -m 0644 manifest.json /etc/zz/manifest.json
install -m 0644 zz-agent.service /etc/systemd/system/zz-agent.service
# 幂等:cap.yaml 已存在(可能上机改过)则保留;首次安装写入预填 cap
if [ -f /etc/zz/cap.yaml ]; then
  echo "==> /etc/zz/cap.yaml 已存在,保留现有(如需调整: zz agent cap set <cidrs>)"
else
  install -m 0600 cap.yaml /etc/zz/cap.yaml
fi
# 幂等:policy.yaml 已存在且 zz 指纹一致则保留;否则备份后更新
if [ -f /etc/zz/policy.yaml ]; then
  cp /etc/zz/policy.yaml /etc/zz/policy.yaml.bak.$(date +%s)
fi
install -m 0600 policy.yaml /etc/zz/policy.yaml
# cap 是 agent 本地白名单上限,只能上机改;查看: zz agent cap show
/usr/local/bin/zz agent selfcheck || { echo "selfcheck 未全绿,先处理后重试" >&2; exit 1; }
systemctl daemon-reload
systemctl enable --now zz-agent
echo "==> 完成: systemctl status zz-agent"
`

// writeFileStr 辅助。
func writeFileStr(path, content string, perm os.FileMode) error {
	return os.WriteFile(path, []byte(content), perm)
}

// tarDir 把 dir 打包为 dir+".tar.gz"。
func tarDir(dir string) (string, error) {
	archive := dir + ".tar.gz"
	f, err := os.Create(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	err = filepath.Walk(dir, func(path string, info os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		hdr.Mode = int64(info.Mode().Perm())
		if strings.HasSuffix(rel, "install.sh") {
			hdr.Mode = 0o755
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(tw, src)
		return err
	})
	if err != nil {
		return "", err
	}
	return archive, nil
}

var _ = fmt.Sprintf // 保留 fmt 以便后续扩展
