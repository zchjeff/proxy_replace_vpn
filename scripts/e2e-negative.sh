#!/bin/sh
# ZZ 负向/故障用例一键执行（AUTH / CFG / FLT 的核心 P0）。
#
# 前置：Docker 双云栈已启动：
#   make docker-test-local        # 或 make docker-up
#
# 用法：
#   scripts/e2e-negative.sh
#   COMPOSE="docker compose" ZZ_PASSWORD_A=alice-pw-000 scripts/e2e-negative.sh
#
# 说明：脚本使用 --no-deps 启动客户端，避免在停 agent/backend 做故障注入时
# 被 Compose 自动拉起；所有临时通道使用唯一 ID，重复执行不会撞软删占位。
set -u

cd "$(dirname "$0")/.." || exit 1

DC=${COMPOSE:-docker compose}
PASS_A=${ZZ_PASSWORD_A:-alice-pw-000}
PASS_B=${ZZ_PASSWORD_B:-bob-pw-000}
TMP=$(mktemp -d "${TMPDIR:-/tmp}/zz-e2e.XXXXXX") || exit 1
TEMP_CIDS=""
FAILS=0
PASSES=0

say() { printf '\n==> %s\n' "$*"; }
ok()  { PASSES=$((PASSES+1)); printf 'PASS  %s\n' "$*"; }
bad() { FAILS=$((FAILS+1)); printf 'FAIL  %s\n' "$*"; }

admin() {
  $DC exec -T server zz server admin -config /etc/zz/server.yaml "$@"
}

wait_server() {
  i=0
  while [ "$i" -lt 40 ]; do
    if curl -fsS http://127.0.0.1:17001/login >/dev/null 2>&1; then
      return 0
    fi
    i=$((i+1))
    sleep 1
  done
  return 1
}

# 等 server 日志出现某个标记，避免刚停 agent/backend 就发起连接。
wait_log() {
  pattern=$1
  limit=${2:-30}
  since=${3:-2m}
  service=${4:-server}
  i=0
  while [ "$i" -lt "$limit" ]; do
    if $DC logs --since "$since" --no-color "$service" 2>/dev/null | grep -q "$pattern"; then
      return 0
    fi
    i=$((i+1))
    sleep 1
  done
  return 1
}

# 控制台登录（自动完成首次 TOTP setup，并将 secret 持久化到数据卷）。
console_login() {
  cookie="$TMP/cookies"
  page=$(curl -s -c "$cookie" -b "$cookie" \
    -d 'user=admin&password=admin-pw-000' -L http://127.0.0.1:17001/login)
  secret=$($DC exec -T server sh -c \
    "sed -n 's/^ZZ_TOTP_SECRET=//p' /var/lib/zz/console.env 2>/dev/null" | tr -d '\r')
  if printf '%s' "$page" | grep -q '/totp/setup'; then
    secret=$(printf '%s' "$page" | grep -oE '[A-Z2-7]{32}' | head -1)
    [ -n "$secret" ] || { echo "无法从 setup 页面解析 TOTP secret" >&2; return 1; }
    code=$(go run ./scripts/totpcode "$secret") || return 1
    curl -s -c "$cookie" -b "$cookie" -d "code=$code" -L \
      http://127.0.0.1:17001/totp/setup >/dev/null
    $DC exec -T server sh -c \
      "printf 'ZZ_TOTP_SECRET=%s\n' '$secret' > /var/lib/zz/console.env; chmod 600 /var/lib/zz/console.env" >/dev/null
    return 0
  fi
  if printf '%s' "$page" | grep -q '/totp/verify'; then
    [ -n "$secret" ] || { echo "TOTP 已启用但缺少 /var/lib/zz/console.env" >&2; return 1; }
    code=$(go run ./scripts/totpcode "$secret") || return 1
    curl -s -c "$cookie" -b "$cookie" -d "code=$code" -L \
      http://127.0.0.1:17001/totp/verify >/dev/null
    return 0
  fi
  return 0
}

# 控制台停/启用通道：会 KickChannel 并立即 rebuild/下发。
console_toggle() {
  console_login || return 1
  curl -s -b "$TMP/cookies" -c "$TMP/cookies" -X POST \
    -d "channel_id=$1" http://127.0.0.1:17001/channels/toggle >/dev/null
}

# 控制台编辑通道的时间段；会立即 rebuild/下发，并保留 dev 组授权。
console_edit_window() {
  cid=$1 name=$2 from=$3 to=$4
  console_login || return 1
  curl -s -b "$TMP/cookies" -c "$TMP/cookies" -X POST \
    -d "channel_id=$cid" -d "name=$name" \
    -d "target=backend-a:9001" -d "max_sessions=1" -d "idle_timeout_s=60" \
    -d "time_from=$from" -d "time_to=$to" -d "bandwidth_kbps=0" \
    -d "group=dev" http://127.0.0.1:17001/channels/edit >/dev/null
}

# 在 client-a 容器里执行 zzselftest；TMPDIR 每个用例独立，避免设备态串用。
client_run() {
  tmp=$1
  shift
  $DC run --rm --no-deps --entrypoint sh -e TMPDIR="$tmp" client-a -c '
    set -eu
    mkdir -p "$TMPDIR"
    . /run/zz/test.env
    exec zzselftest "$@"
  ' sh "$@"
}

# 期望输出里出现指定错误码；客户端会因为本地流被拒而以非 0 退出。
expect_code() {
  name=$1
  code=$2
  shift 2
  out=$(client_run "$TMP/$name" "$@" 2>&1)
  rc=$?
  printf '%s\n' "$out" | sed 's/^/    /'
  if printf '%s\n' "$out" | grep -q "$code\|code=${code#E}"; then
    ok "${name} (${code}, exit=$rc)"
  else
    bad "${name}：未观察到 ${code}（exit=${rc}）"
  fi
}

# 同 expect_code，但允许重试；用于隧道刚失效时的首连竞态。
expect_code_retry() {
  name=$1
  code=$2
  tries=$3
  shift 3
  n=1
  while [ "$n" -le "$tries" ]; do
    out=$(client_run "$TMP/${name}-${n}" "$@" 2>&1)
    rc=$?
    printf '%s\n' "$out" | sed 's/^/    /'
    if printf '%s\n' "$out" | grep -q "$code\|code=${code#E}"; then
      ok "${name} (attempt ${n}/${tries}, ${code}, exit=$rc)"
      return 0
    fi
    n=$((n+1))
    sleep 1
  done
  bad "${name}：${tries} 次尝试均未观察到 ${code}"
  return 1
}

# 期望输出包含指定文本（用于无 E 码的握手/指纹失败）。
expect_text() {
  name=$1
  text=$2
  shift 2
  out=$(client_run "$TMP/$name" "$@" 2>&1)
  rc=$?
  printf '%s\n' "$out" | sed 's/^/    /'
  if printf '%s\n' "$out" | grep -q "$text"; then
    ok "${name} (${text}, exit=$rc)"
  else
    bad "${name}：未观察到 ${text}（exit=${rc}）"
  fi
}

cleanup() {
  # 尽力恢复现场；失败不覆盖原始错误。
  admin enable-channel ch-a-01 >/dev/null 2>&1 || true
  for cid in $TEMP_CIDS; do
    admin disable-channel "$cid" >/dev/null 2>&1 || true
  done
  $DC up -d --no-deps backend-a agent-a >/dev/null 2>&1 || true
  rm -rf "$TMP"
}
trap cleanup EXIT INT TERM

say "检查 Docker 栈"
if ! $DC ps server 2>/dev/null | grep -q "Up"; then
  echo "server 未运行，请先执行：make docker-test-local（或 make docker-up）" >&2
  exit 1
fi
if ! $DC ps agent-a 2>/dev/null | grep -q "Up"; then
  echo "agent-a 未运行，请先执行：make docker-test-local（或 make docker-up）" >&2
  exit 1
fi

# 从持久化卷里的 test.env 取服务端指纹；客户端容器内也会 source 同一文件。
if [ -z "${ZZ_PIN:-}" ]; then
  ZZ_PIN=$($DC exec -T server sh -c "sed -n 's/^ZZ_PIN=//p' /var/lib/zz/test.env" | tr -d '\r')
fi
if [ -z "$ZZ_PIN" ]; then
  echo "无法读取 ZZ_PIN（/var/lib/zz/test.env），请重新跑 bootstrap" >&2
  exit 1
fi

say "同步基线（ch-a-01 启用、配置下发、隧道就绪）"
admin enable-channel ch-a-01 >/dev/null || bad "启用 ch-a-01 失败"
admin rebuild a >/dev/null || bad "基线 rebuild 失败"
base_since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
$DC restart server >/dev/null
if wait_server; then
  wait_log "tunnel up" 30 "$base_since" || bad "基线：agent-a 隧道未上线"
  sleep 2
else
  bad "基线：server 重启后未就绪"
fi

say "AUTH-001 错密码 → E1001"
expect_code "auth-001" "E1001" server:7000 "$ZZ_PIN" alice wrong-pw ch-a-01 ch-a-02

say "AUTH-002 连续 5 次错密码 → 第 6 次正确密码 E1002"
admin add-user dave --password dave-pw-000 >/dev/null 2>&1 || true
for i in 1 2 3 4 5; do
  client_run "$TMP/auth-002-$i" server:7000 "$ZZ_PIN" dave wrong-pw ch-a-01 ch-a-01 >/dev/null 2>&1 || true
done
expect_code "auth-002" "E1002" server:7000 "$ZZ_PIN" dave dave-pw-000 ch-a-01 ch-a-01
# 解锁，避免影响后续手工测试；失败不影响本用例断言。
if console_login >/dev/null 2>&1; then
  curl -s -b "$TMP/cookies" -c "$TMP/cookies" -X POST     -d "name=dave" http://127.0.0.1:17001/users/unlock >/dev/null 2>&1 || true
fi

say "AUTH-005 无授权用户 → E2001"
admin add-user carol --password carol-pw-000 >/dev/null 2>&1 || true
expect_code "auth-005" "E2001" server:7000 "$ZZ_PIN" carol carol-pw-000 ch-a-01 ch-a-01

say "AUTH-006 未知通道 → E2001"
expect_code "auth-006" "E2001" server:7000 "$ZZ_PIN" alice "$PASS_A" ch-a-9999 ch-a-9999

say "AUTH-007 登录后停用通道 → 服务端 E2002"
# 登录后本地通道卡仍存在，延迟连接期间停用通道；服务端在开数据流时应回 E2002。
auth007_log="$TMP/auth-007.log"
client_run "$TMP/auth-007" -delay 10s server:7000 "$ZZ_PIN" alice "$PASS_A" ch-a-01 ch-a-01 >"$auth007_log" 2>&1 &
auth006_pid=$!
ready=0
i=0
while [ "$i" -lt 40 ]; do
  if grep -q "PASS login" "$auth007_log" 2>/dev/null; then ready=1; break; fi
  i=$((i+1)); sleep 0.25
done
if [ "$ready" -eq 1 ]; then
  admin disable-channel ch-a-01 >/dev/null
  wait "$auth006_pid" 2>/dev/null
  rc=$?
  printf '%s\n' "$(cat "$auth007_log")" | sed 's/^/    /'
  if grep -q "E2002" "$auth007_log"; then
    ok "auth-007 (E2002, exit=$rc)"
  else
    bad "auth-007：未观察到 E2002（exit=${rc}）"
  fi
else
  bad "auth-007：客户端登录未完成"
  kill "$auth006_pid" 2>/dev/null || true
fi
admin enable-channel ch-a-01 >/dev/null 2>&1 || true
sleep 1

say "AUTH-009 max_sessions=2 → 第 3 条流 E2003"
out=$(client_run "$TMP/auth-009" -mode max -conns 2 server:7000 "$ZZ_PIN" alice "$PASS_A" ch-a-01 ch-a-01 2>&1)
rc=$?
printf '%s\n' "$out" | sed 's/^/    /'
if printf '%s\n' "$out" | grep -q "PASS E2003"; then
  ok "auth-009 (exit=$rc)"
else
  bad "auth-009：未观察到 E2003（exit=${rc}）"
fi

say "AUTH-007(b) 保持连接后停用通道 → 存量连接被断"
hold_log="$TMP/auth-007-hold.log"
client_run "$TMP/auth-007-hold" -mode hold -hold 20s server:7000 "$ZZ_PIN" alice "$PASS_A" ch-a-01 ch-a-01 >"$hold_log" 2>&1 &
hold_pid=$!
ready=0
i=0
while [ "$i" -lt 40 ]; do
  if grep -q "HOLD_READY" "$hold_log" 2>/dev/null; then ready=1; break; fi
  i=$((i+1)); sleep 0.25
done
if [ "$ready" -eq 1 ]; then
  # 必须先启用（上一用例可能留下停用状态），再走控制台 toggle；
  # CLI disable-channel 只改库、不踢运行中的会话。
  admin enable-channel ch-a-01 >/dev/null
  if console_toggle ch-a-01; then
    :
  else
    bad "auth-007-hold：控制台登录/TOTP 失败"
    kill "$hold_pid" 2>/dev/null || true
  fi
  i=0
  while [ "$i" -lt 40 ]; do
    kill -0 "$hold_pid" 2>/dev/null || break
    i=$((i+1)); sleep 0.25
  done
  wait "$hold_pid" 2>/dev/null
  rc=$?
  printf '%s\n' "$(cat "$hold_log")" | sed 's/^/    /'
  if grep -q "HOLD_CLOSED" "$hold_log"; then
    ok "auth-007-hold（控制台停用通道断开存量流，exit=${rc}）"
  else
    bad "auth-007-hold：存量连接未被断开"
  fi
else
  bad "auth-007-hold：hold 客户端未就绪"
  kill "$hold_pid" 2>/dev/null || true
fi
# 控制台 toggle 已把通道停用并下发；再 toggle 回启用并下发，避免后续用例断流。
console_toggle ch-a-01 >/dev/null 2>&1 || admin enable-channel ch-a-01 >/dev/null 2>&1 || true
wait_log "tunnel up" 20 >/dev/null 2>&1 || true
sleep 1

say "CFG-004 / FLT-003 后端不可达 → E3003"
$DC stop backend-a >/dev/null
sleep 1
expect_code "cfg-004" "E3003" server:7000 "$ZZ_PIN" alice "$PASS_A" ch-a-01 ch-a-01
$DC up -d --no-deps backend-a >/dev/null
sleep 2

say "FLT-004 错误 pin → 指纹不匹配"
ZERO_PIN=$(printf '%064d' 0)
expect_text "flt-004" "peer certificate fingerprint mismatch" server:7000 "$ZERO_PIN" alice "$PASS_A" ch-a-01 ch-a-01

say "FLT-001 agent 掉线 → E3001"
down_since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
$DC stop agent-a >/dev/null
if wait_log "tunnel down" 20 "$down_since"; then
  sleep 3
  expect_code_retry "flt-001" "E3001" 3 server:7000 "$ZZ_PIN" alice "$PASS_A" ch-a-01 ch-a-01
else
  bad "flt-001：server 未检测到 tunnel down"
fi
up_since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
$DC up -d --no-deps agent-a >/dev/null
wait_log "tunnel up" 30 "$up_since" || bad "flt-001：agent 隧道未恢复"
sleep 2

say "AUTH-010 时间段外 → E2004"
SUFFIX=$(date +%s)-$$
CID="ch-a-91-$SUFFIX"
NAME="a-91-$SUFFIX"
admin add-channel a "$CID" "$NAME" tcp backend-a:9001 --max 1 --idle 60 >/dev/null || bad "新增时间段通道失败"
admin grant dev "$CID" >/dev/null || bad "时间段通道授权失败"
TEMP_CIDS="$TEMP_CIDS $CID"
NOW_MIN=$(( ($(date +%s) / 60) % 1440 ))
FROM_MIN=$(( (NOW_MIN + 60) % 1440 ))
TO_MIN=$(( (NOW_MIN + 120) % 1440 ))
FROM=$(printf '%02d:%02d' $((FROM_MIN / 60)) $((FROM_MIN % 60)))
TO=$(printf '%02d:%02d' $((TO_MIN / 60)) $((TO_MIN % 60)))
cfg_since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
if console_edit_window "$CID" "$NAME" "$FROM" "$TO"; then
  wait_log "config applied" 20 "$cfg_since" agent-a || bad "auth-008：agent 未应用时间段配置"
  sleep 1
  expect_code "auth-010" "E2004" server:7000 "$ZZ_PIN" alice "$PASS_A" "$CID" "$CID"
else
  bad "auth-008：控制台设置时间段失败"
fi
admin disable-channel "$CID" >/dev/null 2>&1 || true

say "CFG-002 主机名解析到 allowed 之外 → E3002"
SUFFIX=$(date +%s)-$$
CID="ch-a-90-$SUFFIX"
NAME="a-90-$SUFFIX"
admin add-channel a "$CID" "$NAME" tcp localhost:9001 --max 2 --idle 60 >/dev/null || bad "新增临时通道失败"
admin grant dev "$CID" >/dev/null || bad "临时通道授权失败"
TEMP_CIDS="$TEMP_CIDS $CID"
admin rebuild a >/dev/null || bad "rebuild 失败"
cfg2_since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
$DC restart server >/dev/null
if wait_server; then
  wait_log "tunnel up" 30 "$cfg2_since" || bad "cfg-002：隧道未恢复"
  wait_log "config applied" 20 "$cfg2_since" agent-a || bad "cfg-002：配置未应用"
  sleep 1
  expect_code "cfg-002" "E3002" server:7000 "$ZZ_PIN" alice "$PASS_A" "$CID" "$CID"
else
  bad "cfg-002：server 重启后未就绪"
fi

say "恢复现场"
admin enable-channel ch-a-01 >/dev/null 2>&1 || true
for cid in $TEMP_CIDS; do
  admin disable-channel "$cid" >/dev/null 2>&1 || true
done
admin rebuild a >/dev/null 2>&1 || true
$DC restart server >/dev/null 2>&1 || true
wait_server >/dev/null 2>&1 || true
$DC up -d --no-deps backend-a agent-a >/dev/null 2>&1 || true

printf '\n==> 结果：%d passed, %d failed\n' "$PASSES" "$FAILS"
[ "$FAILS" -eq 0 ]