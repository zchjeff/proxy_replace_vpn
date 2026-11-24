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

// installScript 是安装包内 install.sh。
const installScript = `#!/bin/sh
# zz-agent 安装(须 root;先 cap set 再 selfcheck,全绿才启动)
set -eu
if [ "$(id -u)" != "0" ]; then echo "请以 root 运行" >&2; exit 1; fi
install -m 0755 zz-agent /usr/local/bin/zz-agent
ln -sf /usr/local/bin/zz-agent /usr/local/bin/zz
mkdir -p /etc/zz/certs /var/lib/zz-agent /var/log/zz-agent
install -m 0600 agent.crt /etc/zz/certs/agent.crt
install -m 0600 agent.key /etc/zz/certs/agent.key
install -m 0600 policy.yaml /etc/zz/policy.yaml
install -m 0644 manifest.json /etc/zz/manifest.json
install -m 0644 zz-agent.service /etc/systemd/system/zz-agent.service
cp cap.yaml.example /etc/zz/cap.yaml.example
echo "==> 关键一步:设置本地 cap(该云实际内网段)"
echo "    例: zz agent cap set 10.0.0.0/8,172.16.0.0/12"
echo "    然后: cp /etc/zz/cap.yaml.example /etc/zz/cap.yaml  # 改成实际网段"
read -p "已设置 cap?(y/N) " ok
[ "$ok" = "y" ] || { echo "请先设置 cap 再安装" >&2; exit 1; }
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
