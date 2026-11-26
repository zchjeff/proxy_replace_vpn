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

GW_PORT=${GW_PORT:-17000} CON_PORT=${CON_PORT:-17001} AGENT_PORT=${AGENT_PORT:-18443} ECHO_TCP=${ECHO_TCP:-19001} ECHO_UDP=${ECHO_UDP:-19002}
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

step "生成 agent 安装物料(真 tar.gz + 一次性 token)"
mkdir -p "$ST/pkgout"
"$ST/zz" server admin --config "$ST/server.yaml" package a --endpoint "127.0.0.1:$AGENT_PORT" --out "$ST/pkgout" > "$ST/pkg.log" 2>&1 || { cat "$ST/pkg.log"; fail "package"; }
TARBALL="$ST/pkgout/zz-agent-a.tar.gz"
[ -f "$TARBALL" ] || fail "无 $TARBALL(镜像分发物料)"
echo "PASS package: $(basename "$TARBALL")"

step "登记 agent 端点(出物料时已 UpsertAgent;add-agent 为幂等复核)"
AGENT_FP=$(grep -A1 "agent 证书指纹" "$ST/pkg.log" | tail -1 | tr -d ' ')
ZZS add-agent a zz-a-01 "127.0.0.1:$AGENT_PORT" "$AGENT_FP" || fail "add-agent"
echo "PASS add-agent(endpoint=127.0.0.1:$AGENT_PORT)"

step "解物料 + 本地化路径 + cap 写入 + selfcheck"
mkdir -p "$ST/agent-install"
tar -xzf "$TARBALL" -C "$ST/agent-install"
AG="$ST/agent-install/zz-agent-a"
# 物料 = 解压即 compose 项目:zz-agent-a/{compose.yaml, manifest.json, etc/zz/…}
grep -q "image:" "$AG/compose.yaml" || { cat "$AG/compose.yaml"; fail "物料 compose.yaml 未写死镜像引用"; }
grep -q '"image":' "$AG/manifest.json" || fail "manifest 未记镜像引用"
echo "PASS 物料构成(compose 项目 + 镜像引用)"
# cap.yaml 应按云登记表预填(127.0.0.0/8)——验证 cap→物料 链路
grep -q "127.0.0.0/8" "$AG/etc/zz/cap.yaml" || { cat "$AG/etc/zz/cap.yaml"; fail "安装物料 cap.yaml 未预填云登记表 cap"; }
echo "PASS cap.yaml 预填(云登记表 cap)"
mkdir -p "$AG/state" "$AG/logs"
# 物料按 /etc/zz 布局渲染;自测在临时目录就地运行(生产由 compose 挂载 /etc/zz)
sed -i '' -e "s|/etc/zz/certs/agent.crt|$AG/etc/zz/certs/agent.crt|g" \
  -e "s|/etc/zz/certs/agent.key|$AG/etc/zz/certs/agent.key|g" \
  -e "s|/etc/zz/cap.yaml|$AG/etc/zz/cap.yaml|g" \
  -e "s|/var/lib/zz-agent|$AG/state|g" \
  -e "s|/var/log/zz-agent|$AG/logs/agent.log|g" "$AG/etc/zz/policy.yaml"
# 监听地址:生产恒 0.0.0.0:443(host 网络);自测改本地端口避免占用
sed -i '' -e "s|listen: \"0.0.0.0:443\"|listen: \"127.0.0.1:$AGENT_PORT\"|" "$AG/etc/zz/policy.yaml"
"$ST/zz-agent" agent cap set --config "$AG/etc/zz/policy.yaml" 127.0.0.0/8,::1/128
"$ST/zz-agent" agent selfcheck --config "$AG/etc/zz/policy.yaml" || fail "selfcheck"
echo "PASS agent selfcheck"

step "启动回声后端 / 服务端(含控制台)/ agent(真进程)"
# init 写出的完整配置已含 console: 段(空值)——就地替换,不能追加(重复键会拒绝加载)
sed -i '' \
  -e 's|^\(    listen: \)""$|\1'"$CON"'|' \
  -e 's|^\(    package_dir: \)""$|\1'"$ST/pkgout"'|' "$ST/server.yaml"
go run scripts/zzecho/main.go $ECHO_TCP $ECHO_UDP > "$ST/echo.log" 2>&1 &
PIDS+=($!)
"$ST/zz" server run --config "$ST/server.yaml" > "$ST/server.log" 2>&1 &
PIDS+=($!)
sleep 1
curl -sf "http://$CON/login" > /dev/null || fail "控制台未起来"
"$ST/zz-agent" agent run --config "$AG/etc/zz/policy.yaml" > "$ST/agent.log" 2>&1 &
PIDS+=($!)
echo "PASS 进程启动(echo/server/agent)"

step "zz probe(双栈探测,预期可达但被拒 = 四层防护②在位)"
# 注意:go flag 不重排参数,--timeout 必须在地址前,否则按用法错误退出
for i in $(seq 1 20); do
  if "$ST/zz" probe --timeout 2s "127.0.0.1:$AGENT_PORT" 2>/dev/null | grep -q "可达但被拒"; then break; fi
  sleep 0.5
  [ "$i" = 20 ] && fail "agent 未在 10s 内可达"
done
"$ST/zz" probe --timeout 2s "127.0.0.1:$AGENT_PORT"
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
curl -sf -b "$ST/jar" "http://$CON/channel/ch-a-01" | grep -q "已同步\|未同步\|尚无已签名配置\|等待 agent 上线\|下发中\|配置漂移" || fail "通道详情无同步判定"
curl -sf -b "$ST/jar" "http://$CON/channels/edit?cid=ch-a-01" | grep -q "一键提升白名单" || fail "通道编辑页无"
echo "PASS 云登记表 / 通道详情 / 通道编辑"

step "云登记表新增云(S11 页面链路)"
curl -sf -b "$ST/jar" -d "id=b&display=测试云B&cap=192.168.0.0/16" "http://$CON/clouds/new" > "$ST/newcloud.log" 2>&1 || { cat "$ST/newcloud.log"; fail "新增云 b"; }
curl -sf -b "$ST/jar" "http://$CON/clouds" | grep -q "测试云B" || fail "云登记表无新云 b"
curl -sf -b "$ST/jar" "http://$CON/clouds" | grep -q "192.168.0.0/16" || fail "云登记表无新云 cap"
echo "PASS 页面新增云(数据不是枚举)"

step "云登记表清理(S11 删除链路:守卫/软删/标识占用)"
# 带通道的云必须被守卫拦下(测试云A 有 2 条通道)
curl -sf -b "$ST/jar" -d "id=a" "http://$CON/clouds/del" > /dev/null
curl -sf -b "$ST/jar" "http://$CON/clouds" | grep -q "测试云A" || fail "带通道的云被误删(守卫失效)"
# 无通道云:登记 c → 清理 → 页面消失;同 id 重登记被拒(标识永久占用)
curl -sf -b "$ST/jar" -d "id=c&display=测试云C&cap=10.9.0.0/16" "http://$CON/clouds/new" > /dev/null
curl -sf -b "$ST/jar" -d "id=c" "http://$CON/clouds/del" > /dev/null
curl -sf -b "$ST/jar" "http://$CON/clouds" | grep -q "测试云C" && fail "清理后云仍在登记表"
curl -sf -b "$ST/jar" -d "id=c&display=冒充&cap=10.9.0.0/16" "http://$CON/clouds/new" > /dev/null
curl -sf -b "$ST/jar" "http://$CON/clouds" | grep -q "冒充" && fail "已清理标识被重新登记(标识未永久占用)"
echo "PASS 云登记表清理(守卫 + 软删 + 标识占用)"

step "agent show-config(已收到验签下发的配置)"
# 服务端重连退避 5s→30s,首个配置下发可能要等一个退避周期:轮询最长 40s
CFG=0
for i in $(seq 1 80); do
  if "$ST/zz-agent" agent show-config --config "$AG/etc/zz/policy.yaml" 2>/dev/null | grep -q "ch-a-01"; then CFG=1; break; fi
  sleep 0.5
done
[ "$CFG" = 1 ] || { "$ST/zz-agent" agent show-config --config "$AG/etc/zz/policy.yaml"; fail "agent 未生效配置"; }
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
