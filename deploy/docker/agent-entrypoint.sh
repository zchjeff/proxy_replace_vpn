#!/bin/sh
# 容器内 agent 入口:安装包解包在 /pkg,复制到 policy.yaml 指定的绝对路径后启动。
set -eu

SRC=${ZZ_AGENT_PKG:-/pkg}
CONF=/etc/zz/policy.yaml

for f in agent.crt agent.key policy.yaml cap.yaml manifest.json; do
  if [ ! -f "$SRC/$f" ]; then
    echo "缺少 $SRC/$f" >&2
    exit 1
  fi
done

mkdir -p /etc/zz/certs /var/lib/zz-agent /var/log/zz-agent
cp "$SRC/agent.crt" /etc/zz/certs/agent.crt
cp "$SRC/agent.key" /etc/zz/certs/agent.key
cp "$SRC/policy.yaml" "$CONF"
cp "$SRC/cap.yaml" /etc/zz/cap.yaml
cp "$SRC/manifest.json" /etc/zz/manifest.json
chmod 0644 /etc/zz/certs/agent.crt /etc/zz/manifest.json
chmod 0600 /etc/zz/certs/agent.key "$CONF" /etc/zz/cap.yaml

# 容器里没有 systemd,直接跑自检;证书/cap/签名/监听参数不对就退出。
zz-agent agent selfcheck

exec zz-agent agent run --config "$CONF"