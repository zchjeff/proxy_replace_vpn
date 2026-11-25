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
[ -x ./zz-agent ] || { echo "安装包缺少 zz-agent 可执行文件" >&2; exit 1; }
# 1) 二进制完整性(manifest 里的 sha256)
WANT=$(sed -n 's/.*"binary_sha256": "\([^"]*\)".*/\1/p' manifest.json)
GOT=$(sha256sum ./zz-agent | awk '{print $1}')
[ -n "$WANT" ] && [ "$WANT" = "$GOT" ] || { echo "zz-agent 校验失败(want=$WANT got=$GOT)" >&2; exit 1; }
install -m 0755 ./zz-agent /usr/local/bin/zz-agent
ln -sf /usr/local/bin/zz-agent /usr/local/bin/zz
mkdir -p /etc/zz/certs /var/lib/zz-agent /var/log/zz-agent
install -m 0600 agent.crt /etc/zz/certs/agent.crt
install -m 0600 agent.key /etc/zz/certs/agent.key
install -m 0644 manifest.json /etc/zz/manifest.json
install -m 0644 zz-agent.service /etc/systemd/system/zz-agent.service
# 2) cap.yaml 已存在(可能上机改过)则保留;首次安装写入预填 cap
if [ -f /etc/zz/cap.yaml ]; then
  echo "==> /etc/zz/cap.yaml 已存在,保留现有(如需调整: zz agent cap set <cidrs>)"
else
  install -m 0600 cap.yaml /etc/zz/cap.yaml
fi
# 3) policy.yaml:ZZ 指纹未变则保留本地改动;变了(重装/换 ZZ)则备份后更新
ZZ_SHA=$(sed -n 's/.*"zz_tunnel_sha256": "\([^"]*\)".*/\1/p' manifest.json)
KEEP=0
if [ -f /etc/zz/policy.yaml ] && [ -n "$ZZ_SHA" ] && grep -q "sha256: \"$ZZ_SHA\"" /etc/zz/policy.yaml; then
  KEEP=1
  echo "==> /etc/zz/policy.yaml 与 ZZ 指纹一致,保留本地改动"
fi
if [ "$KEEP" != 1 ]; then
  [ -f /etc/zz/policy.yaml ] && cp /etc/zz/policy.yaml /etc/zz/policy.yaml.bak.$(date +%s)
  install -m 0600 policy.yaml /etc/zz/policy.yaml
fi
# 4) 自检(证书、cap、签名公钥、监听参数),全绿才启动
/usr/local/bin/zz agent selfcheck || { echo "selfcheck 未全绿,先处理后重试" >&2; exit 1; }
systemctl daemon-reload
systemctl enable zz-agent
systemctl restart zz-agent
AGENT_ID=$(sed -n 's/.*"agent_id": "\([^"]*\)".*/\1/p' manifest.json)
FP=$(sed -n 's/.*"cert_fp": "\([^"]*\)".*/\1/p' manifest.json)
echo "==> 完成: systemctl status zz-agent"
echo "    agent_id:    $AGENT_ID"
echo "    fingerprint: $FP"
echo "    下一步: 控制台「云登记」页会在 15s 内探测到已连接"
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
