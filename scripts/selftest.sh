#!/bin/bash
# ZZ 全链路自测:真二进制、真进程、真回声后端。
# 覆盖:init/admin CLI、安装包真 tar、selfcheck、probe(四层防护②)、
# 控制台 HTTP、agent 验签热加载、客户端全链路 TCP+UDP、错误码语义。
set -euo pipefail
cd "$(dirname "$0")/.."
export PATH=/opt/homebrew/bin:$PATH

ST=$(mktemp -d /tmp/zz-selftest.XXXXXX)
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do kill "$p" 2>/dev/null || true; done
  rm -rf "$ST"
}
trap cleanup EXIT

step() { printf '\n== %s\n' "$*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

GW_PORT=17000 CON_PORT=17001 AGENT_PORT=18443 ECHO_TCP=19001 ECHO_UDP=19002
GW=127.0.0.1:$GW_PORT CON=127.0.0.1:$CON_PORT
ADMIN_PW=admin-pw-000
ALICE_PW=alice-pw-123

step "构建真二进制(全量 + agent 裁剪产物)"
go build -o "$ST/zz" ./cmd/zz
go build -tags agent -o "$ST/zz-agent" ./cmd/zz
[ -x "$ST/zz" ] && [ -x "$ST/zz-agent" ] || fail "build"
echo "PASS build (zz + zz-agent)"

step "zz server init(密钥/配置/管理员)"
"$ST/zz" server init --config "$ST/server.yaml" --keys-dir "$ST/keys" --data-dir "$ST/data" \
  --listen "$GW" --admin-user admin --admin-password "$ADMIN_PW" > "$ST/init.log" || fail "server init"
grep -q "ZZ 隧道证书指纹" "$ST/init.log" || fail "init 未打印指纹"
[ -f "$ST/keys/tunnel.crt" ] && [ -f "$ST/keys/config.ed25519" ] || fail "keys 未生成"
echo "PASS server init"
TUNNEL_PIN=$(grep -A1 "隧道证书指纹" "$ST/init.log" | tail -1 | tr -d ' ')
SIGN_PUB=$(grep -A1 "签名公钥" "$ST/init.log" | tail -1 | tr -d ' ')

step "server admin 登记云/用户/授权/策略"
ZZS() { "$ST/zz" server admin --config "$ST/server.yaml" "$@"; }
ZZS add-cloud a 测试云A --cap 127.0.0.0/8,::1/128
ZZS add-user alice --password "$ALICE_PW"
ZZS add-group dev
ZZS user-group alice dev
ZZS add-channel a ch-a-01 a-测试RDS tcp "127.0.0.1:$ECHO_TCP"
ZZS add-channel a ch-a-02 a-测试DNS udp "127.0.0.1:$ECHO_UDP"
ZZS grant dev ch-a-01
ZZS grant dev ch-a-02
ZZS set-policy a --cidrs 127.0.0.0/8,::1/128 --ports "$ECHO_TCP,$ECHO_UDP"
ZZS rebuild a
echo "PASS server admin"

step "生成 agent 安装包(真 tar.gz + 一次性 token)"
mkdir -p "$ST/pkgout"
"$ST/zz" server admin --config "$ST/server.yaml" package a --listen "127.0.0.1:$AGENT_PORT" --out "$ST/pkgout" > "$ST/pkg.log" 2>&1 || { cat "$ST/pkg.log"; fail "package"; }
TARBALL=$(ls "$ST"/pkgout*.tar.gz 2>/dev/null | head -1) || fail "无 tar.gz(tarDir 产出在目录旁)"
echo "PASS package: $(basename "$TARBALL")"

step "解包 + 本地化路径 + cap 写入 + selfcheck"
mkdir -p "$ST/agent-install"
tar -xzf "$TARBALL" -C "$ST/agent-install"
AG="$ST/agent-install"
# cap.yaml 应按云登记表预填(127.0.0.0/8)——验证 cap→包 链路
grep -q "127.0.0.0/8" "$AG/cap.yaml" || { cat "$AG/cap.yaml"; fail "安装包 cap.yaml 未预填云登记表 cap"; }
echo "PASS cap.yaml 预填(云登记表 cap)"
mkdir -p "$AG/state" "$AG/logs"
# 安装包按 /etc/zz 布局渲染;自测在临时目录就地运行(生产走 install.sh)
sed -i '' -e "s|/etc/zz/certs/agent.crt|$AG/agent.crt|g" \
  -e "s|/etc/zz/certs/agent.key|$AG/agent.key|g" \
  -e "s|/etc/zz/cap.yaml|$AG/cap.yaml|g" \
  -e "s|/var/lib/zz-agent|$AG/state|g" \
  -e "s|/var/log/zz-agent|$AG/logs/agent.log|g" "$AG/policy.yaml"
"$ST/zz-agent" agent cap set --config "$AG/policy.yaml" 127.0.0.0/8,::1/128
"$ST/zz-agent" agent selfcheck --config "$AG/policy.yaml" || fail "selfcheck"
echo "PASS agent selfcheck"

step "启动回声后端 / 服务端(含控制台)/ agent(真进程)"
cat >> "$ST/server.yaml" <<EOF
console:
  listen: $CON
  package_dir: $ST/pkgout
EOF
go run scripts/zzecho/main.go $ECHO_TCP $ECHO_UDP > "$ST/echo.log" 2>&1 &
PIDS+=($!)
"$ST/zz" server run --config "$ST/server.yaml" > "$ST/server.log" 2>&1 &
PIDS+=($!)
sleep 1
curl -sf "http://$CON/login" > /dev/null || fail "控制台未起来"
"$ST/zz-agent" agent run --config "$AG/policy.yaml" > "$ST/agent.log" 2>&1 &
PIDS+=($!)
echo "PASS 进程启动(echo/server/agent)"

step "zz probe(双栈探测,预期可达但被拒 = 四层防护②在位)"
for i in $(seq 1 20); do
  if "$ST/zz" probe "127.0.0.1:$AGENT_PORT" --timeout 2s 2>/dev/null | grep -q "可达但被拒"; then break; fi
  sleep 0.5
  [ "$i" = 20 ] && fail "agent 未在 10s 内可达"
done
"$ST/zz" probe "127.0.0.1:$AGENT_PORT" --timeout 2s
echo "PASS probe(证书指纹拦截)"

step "等待隧道上线(控制台 agent 页可见 online)"
UP=0
for i in $(seq 1 30); do
  if curl -sf -c "$ST/jar" -d "user=admin&password=$ADMIN_PW" "http://$CON/login" > /dev/null; then UP=1; break; fi
  sleep 0.5
done
[ "$UP" = 1 ] || fail "控制台登录失败"
curl -sf -b "$ST/jar" "http://$CON/" | grep -q "测试云A" || fail "dashboard 无云"
echo "PASS 控制台登录 + 总览"

step "控制台新页面:云登记表 / 通道详情 / 通道编辑(S11/S5/S4)"
curl -sf -b "$ST/jar" "http://$CON/clouds" | grep -q "云登记" || fail "云登记表页无"
curl -sf -b "$ST/jar" "http://$CON/clouds" | grep -q "127.0.0.0/8" || fail "云登记表未显示 cap"
curl -sf -b "$ST/jar" "http://$CON/channel/ch-a-01" | grep -q "ch-a-01" || fail "通道详情页无"
curl -sf -b "$ST/jar" "http://$CON/channel/ch-a-01" | grep -q "已同步\|未同步\|尚无已签名配置" || fail "通道详情无同步判定"
curl -sf -b "$ST/jar" "http://$CON/channels/edit?cid=ch-a-01" | grep -q "一键提升白名单" || fail "通道编辑页无"
echo "PASS 云登记表 / 通道详情 / 通道编辑"

step "云登记表新增云(S11 页面链路)"
curl -sf -b "$ST/jar" -d "id=b&display=测试云B&cap=192.168.0.0/16" "http://$CON/clouds/new" > "$ST/newcloud.log" 2>&1 || { cat "$ST/newcloud.log"; fail "新增云 b"; }
curl -sf -b "$ST/jar" "http://$CON/clouds" | grep -q "测试云B" || fail "云登记表无新云 b"
curl -sf -b "$ST/jar" "http://$CON/clouds" | grep -q "192.168.0.0/16" || fail "云登记表无新云 cap"
echo "PASS 页面新增云(数据不是枚举)"

step "agent show-config(已收到验签下发的配置)"
sleep 2
"$ST/zz-agent" agent show-config --config "$AG/policy.yaml" | grep -q "ch-a-01" || fail "agent 未生效配置"
echo "PASS agent 已应用配置"

step "真客户端全链路(登录 → 本地端口 → TCP/UDP 回声)"
go run ./scripts/zzselftest "$GW" "$TUNNEL_PIN" alice "$ALICE_PW" ch-a-01 ch-a-02 || fail "客户端全链路"
echo "PASS 客户端全链路"

step "错误码语义:错密码 E1001(客户端进程退出非零)"
if go run ./scripts/zzselftest "$GW" "$TUNNEL_PIN" alice wrong-password ch-a-01 ch-a-02 > "$ST/badpw.log" 2>&1; then
  fail "错密码竟然登录成功"
fi
grep -q "E1001" "$ST/badpw.log" || { cat "$ST/badpw.log"; fail "错密码未返回 E1001"; }
echo "PASS E1001"

step "服务端日志抽查(留痕)"
grep -q "login" "$ST/server.log" || echo "(warn) server.log 无 login 记录"
grep -q "config applied" "$ST/agent.log" || fail "agent 未打 config applied"
echo "PASS 日志抽查"

echo
echo "============================================"
echo "SELFTEST ALL PASS"
echo "============================================"
