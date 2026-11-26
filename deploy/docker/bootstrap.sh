#!/bin/sh
# 一次性初始化 ZZ 测试环境:server config/keys/db、两朵云、通道、用户、策略、安装包。
# 只在 compose 的 bootstrap 服务里运行;可重复执行(store 的 upsert 是幂等的)。
set -eu

CONF=${ZZ_CONFIG:-/etc/zz/server.yaml}
DATA=${ZZ_DATA_DIR:-/var/lib/zz}
ADMIN_USER=${ZZ_ADMIN_USER:-admin}
ADMIN_PASSWORD=${ZZ_ADMIN_PASSWORD:-admin-pw-000}
USER_NAME=${ZZ_USER:-alice}
USER_PASSWORD=${ZZ_USER_PASSWORD:-alice-pw-000}
USER_B_NAME=${ZZ_USER_B:-bob}
USER_B_PASSWORD=${ZZ_USER_B_PASSWORD:-bob-pw-000}
PKG_A=${ZZ_PKG_A:-/pkg/a}
PKG_B=${ZZ_PKG_B:-/pkg/b}

log() { printf '==> %s\n' "$*"; }

if [ ! -f "$CONF" ]; then
  log "初始化 server($CONF)"
  zz server init \
    --config "$CONF" \
    --keys-dir /etc/zz/keys \
    --data-dir "$DATA" \
    --listen 0.0.0.0:7000 \
    --admin-user "$ADMIN_USER" \
    --admin-password "$ADMIN_PASSWORD"
else
  log "server 配置已存在,跳过 init"
fi

# server init 不写 console 段;测试环境需要控制台和出包目录。
if grep -q '^console:' "$CONF"; then
  sed -i \
    -e 's/^    listen:.*/    listen: 0.0.0.0:7001/' \
    -e 's/^    package_dir:.*/    package_dir: \/var\/lib\/zz\/packages/' \
    -e 's/^    agent_binary:.*/    agent_binary: \/usr\/local\/bin\/zz-agent/' \
    "$CONF"
else
  log "追加 console 配置"
  cat >>"$CONF" <<'EOF'
console:
  listen: 0.0.0.0:7001
  package_dir: /var/lib/zz/packages
  agent_binary: /usr/local/bin/zz-agent
EOF
fi

admin() {
  zz server admin -config "$CONF" "$@"
}

log "登记云 A / B"
admin add-cloud a "云 A" --cap 172.31.11.0/24
admin add-cloud b "云 B" --cap 172.31.20.0/24

log "登记通道 A"
admin add-channel a ch-a-01 a-tcp tcp backend-a:9001 --max 2 --idle 60
admin add-channel a ch-a-02 a-udp udp backend-a:9002 --max 4 --idle 60
log "登记通道 B"
admin add-channel b ch-b-01 b-tcp tcp backend-b:9001 --max 2 --idle 60
admin add-channel b ch-b-02 b-udp udp backend-b:9002 --max 4 --idle 60

log "登记用户/组/授权"
admin add-user "$USER_NAME" --password "$USER_PASSWORD"
admin add-user "$USER_B_NAME" --password "$USER_B_PASSWORD"
admin add-group dev
admin user-group "$USER_NAME" dev
admin user-group "$USER_B_NAME" dev
admin grant dev ch-a-01
admin grant dev ch-a-02
admin grant dev ch-b-01
admin grant dev ch-b-02

log "写入 allowed 白名单并构建签名配置"
admin set-policy a --cidrs 172.31.11.0/24 --ports 9001,9002
admin set-policy b --cidrs 172.31.20.0/24 --ports 9001,9002
admin rebuild a
admin rebuild b

build_agent_pkg() {
  cloud=$1
  out=$2
  endpoint=$3
  dest=$4

  log "生成 $cloud 的安装包"
  admin package "$cloud" \
    --name "agent-$cloud" \
    --endpoint "$endpoint" \
    --out "$out" \
    --agent-binary /usr/local/bin/zz-agent

  mkdir -p "$dest"
  rm -rf "$dest"/*
  tar -xzf "$out.tar.gz" -C "$dest"
  test -f "$dest/policy.yaml"
  test -f "$dest/agent.crt"
  test -f "$dest/agent.key"
  test -f "$dest/cap.yaml"
  test -f "$dest/Dockerfile"
  test -f "$dest/compose.yaml"
  test -x "$dest/docker-entrypoint.sh"
  test -x "$dest/install.sh"
}

build_agent_pkg a "$DATA/packages/agent-a" agent-a:443 "$PKG_A"
build_agent_pkg b "$DATA/packages/agent-b" agent-b:443 "$PKG_B"

# 客户端需要 ZZ 隧道指纹。manifest 的 zz_tunnel_sha256 与 policy.yaml 的 zz.sha256 相同。
PIN=$(sed -n 's/.*"zz_tunnel_sha256": "\([^"]*\)".*/\1/p' "$PKG_A/manifest.json")
if [ -z "$PIN" ]; then
  log "无法从 manifest 读取 zz_tunnel_sha256"
  exit 1
fi
cat >"$DATA/test.env" <<EOF
ZZ_PIN=$PIN
ZZ_PASSWORD_A=$USER_PASSWORD
ZZ_PASSWORD_B=$USER_B_PASSWORD
EOF
chmod 0644 "$DATA/test.env"

log "bootstrap 完成"
printf '    server pin: %s\n' "$PIN"
printf '    test user:  %s / %s\n' "$USER_NAME" "$USER_PASSWORD"
printf '    test user:  %s / %s\n' "$USER_B_NAME" "$USER_B_PASSWORD"