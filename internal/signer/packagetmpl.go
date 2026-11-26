//go:build !agent && !client

package signer

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// dockerEntrypoint 是安装包内 docker-entrypoint.sh:compose 部署的容器
// 入口(包内 Dockerfile 烧入镜像),也是本地联合测试的入口(compose 把
// 解包目录挂到 /pkg 后直接执行本脚本)。两种布局:安装包布局(证书/策略
// 尚未就位,先复制到标准路径)与镜像布局(宿主 /etc/zz 已挂载就位)。
const dockerEntrypoint = `#!/bin/sh
# zz-agent 容器入口:安装包布局则先就位,再 selfcheck,全绿才前台运行。
set -eu
SRC=${ZZ_AGENT_PKG:-/pkg}
CONF=/etc/zz/policy.yaml
if [ -f "$SRC/policy.yaml" ]; then
  for f in agent.crt agent.key policy.yaml cap.yaml manifest.json; do
    [ -f "$SRC/$f" ] || { echo "缺少 $SRC/$f" >&2; exit 1; }
  done
  mkdir -p /etc/zz/certs /var/lib/zz-agent /var/log/zz-agent
  cp "$SRC/agent.crt" /etc/zz/certs/agent.crt
  cp "$SRC/agent.key" /etc/zz/certs/agent.key
  cp "$SRC/policy.yaml" "$CONF"
  cp "$SRC/cap.yaml" /etc/zz/cap.yaml
  cp "$SRC/manifest.json" /etc/zz/manifest.json
  chmod 0644 /etc/zz/certs/agent.crt /etc/zz/manifest.json
  chmod 0600 /etc/zz/certs/agent.key "$CONF" /etc/zz/cap.yaml
fi
for f in /etc/zz/certs/agent.crt /etc/zz/certs/agent.key "$CONF" /etc/zz/cap.yaml; do
  [ -f "$f" ] || { echo "缺少 $f(镜像布局需挂载宿主 /etc/zz)" >&2; exit 1; }
done
# selfcheck 会试绑 443:旧容器已被 compose 替换,端口空闲,此处执行。
zz-agent agent selfcheck --config "$CONF"
exec zz-agent agent run --config "$CONF"
`

// agentDockerfile 是安装包内 Dockerfile:构建上下文 = 安装包解包目录;
// 基础镜像可用 ZZ_AGENT_BASE_IMAGE 构建参数覆盖(镜像加速/离线场景)。
const agentDockerfile = `# syntax=docker/dockerfile:1
# zz-agent 运行镜像(构建上下文 = 安装包解包目录)。
ARG ZZ_AGENT_BASE_IMAGE=alpine:3.20
FROM ${ZZ_AGENT_BASE_IMAGE}
ENV TZ=Asia/Shanghai
COPY zz-agent /usr/local/bin/zz-agent
COPY docker-entrypoint.sh /usr/local/bin/zz-agent-entrypoint
RUN chmod 0755 /usr/local/bin/zz-agent /usr/local/bin/zz-agent-entrypoint
ENTRYPOINT ["/usr/local/bin/zz-agent-entrypoint"]
`

// agentCompose 是安装包内 compose.yaml:host 网络直接占用宿主 443
// (tcp+udp 同端口,免 NAT);证书/cap/policy 在宿主 /etc/zz,容器挂载。
const agentCompose = `# zz-agent 部署(install.sh 会就位到 /opt/zz-agent 后执行;手工:
#   解包后 cd <目录> && docker compose up -d --build)。
# cap 上机改(zz agent cap set)写宿主 /etc/zz/cap.yaml,重启生效:
#   cd /opt/zz-agent && docker compose restart
name: zz-agent
services:
  zz-agent:
    build:
      context: .
      args:
        ZZ_AGENT_BASE_IMAGE: ${ZZ_AGENT_BASE_IMAGE:-alpine:3.20}
    image: zz-agent:local
    restart: unless-stopped
    network_mode: host
    volumes:
      - /etc/zz:/etc/zz
      - /var/lib/zz-agent:/var/lib/zz-agent
      - /var/log/zz-agent:/var/log/zz-agent
`

// installScript 是安装包内 install.sh(docker compose 部署;幂等非交互:
// 已有 cap.yaml / 指纹未变的 policy.yaml 保留本地改动,重复执行安全)。
// 前置:目标机 Linux,已装 Docker 与 compose 插件。selfcheck 不在宿主跑
// (旧容器仍在监听时端口被占会误判),由容器入口在新容器内执行。
const installScript = `#!/bin/sh
# zz-agent 安装(docker compose 部署;须 root)
set -eu
if [ "$(id -u)" != "0" ]; then echo "请以 root 运行" >&2; exit 1; fi
[ -x ./zz-agent ] || { echo "安装包缺少 zz-agent 可执行文件" >&2; exit 1; }
command -v docker >/dev/null 2>&1 || { echo "未安装 Docker(需 Docker + compose 插件)" >&2; exit 1; }
docker compose version >/dev/null 2>&1 || { echo "docker compose 插件不可用" >&2; exit 1; }
# 1) 二进制完整性(manifest 里的 sha256)
WANT=$(sed -n 's/.*"binary_sha256": "\([^"]*\)".*/\1/p' manifest.json)
GOT=$(sha256sum ./zz-agent | awk '{print $1}')
[ -n "$WANT" ] && [ "$WANT" = "$GOT" ] || { echo "zz-agent 校验失败(want=$WANT got=$GOT)" >&2; exit 1; }
# 2) 宿主侧二进制与证书(证书/cap/policy 落宿主 /etc/zz,容器挂载)
install -m 0755 ./zz-agent /usr/local/bin/zz-agent
ln -sf /usr/local/bin/zz-agent /usr/local/bin/zz
mkdir -p /etc/zz/certs /var/lib/zz-agent /var/log/zz-agent
install -m 0600 agent.crt /etc/zz/certs/agent.crt
install -m 0600 agent.key /etc/zz/certs/agent.key
install -m 0644 manifest.json /etc/zz/manifest.json
# 3) cap.yaml 已存在(可能上机改过)则保留;首次安装写入预填 cap
if [ -f /etc/zz/cap.yaml ]; then
  echo "==> /etc/zz/cap.yaml 已存在,保留现有(如需调整: zz agent cap set <cidrs> 后 docker compose restart)"
else
  install -m 0600 cap.yaml /etc/zz/cap.yaml
fi
# 4) policy.yaml:ZZ 指纹未变则保留本地改动;变了(重装/换 ZZ)则备份后更新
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
# 5) compose 项目目录(构建上下文 = 安装包内镜像物料)
AGENT_HOME=${ZZ_AGENT_HOME:-/opt/zz-agent}
mkdir -p "$AGENT_HOME"
install -m 0755 ./zz-agent "$AGENT_HOME/zz-agent"
install -m 0755 ./docker-entrypoint.sh "$AGENT_HOME/docker-entrypoint.sh"
install -m 0644 ./Dockerfile "$AGENT_HOME/Dockerfile"
install -m 0644 ./compose.yaml "$AGENT_HOME/compose.yaml"
# 6) 构建并替换运行(旧容器先停,新容器入口跑 selfcheck)
cd "$AGENT_HOME"
docker compose up -d --build
# 7) 等待容器 running(selfcheck 失败会退出)
STATE=""
i=0
while [ "$i" -lt 30 ]; do
  CID=$(docker compose ps -q zz-agent)
  [ -n "$CID" ] && STATE=$(docker inspect -f '{{.State.Status}}' "$CID" 2>/dev/null || echo "")
  [ "$STATE" = "running" ] && break
  [ "$STATE" = "exited" ] && break
  i=$((i+1)); sleep 2
done
if [ "$STATE" != "running" ]; then
  docker compose logs --tail 50 zz-agent || true
  echo "agent 容器未进入 running(selfcheck 未全绿?按上方日志处理)" >&2
  exit 1
fi
AGENT_ID=$(sed -n 's/.*"agent_id": "\([^"]*\)".*/\1/p' /etc/zz/manifest.json)
FP=$(sed -n 's/.*"cert_fp": "\([^"]*\)".*/\1/p' /etc/zz/manifest.json)
echo "==> 完成: cd $AGENT_HOME && docker compose ps"
echo "    agent_id:    $AGENT_ID"
echo "    fingerprint: $FP"
echo "    日志: cd $AGENT_HOME && docker compose logs -f zz-agent"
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
		if strings.HasSuffix(rel, "install.sh") || strings.HasSuffix(rel, "docker-entrypoint.sh") {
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
