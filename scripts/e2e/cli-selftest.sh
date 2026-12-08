#!/bin/sh
# 无头 CLI 客户端(zz client)端到端自测:在 docker 联合栈的 client-cli 容器里运行。
# 与 client-a/b(直连 clientcore 的 zzselftest)互补,专测 CLI 层:
#   setup → login(stdin 密码)→ run(后台 daemon)→ IPC enable/status →
#   TCP/UDP 转发回声校验 → IPC disable/enable 实时生效 → logout(daemon 退 78)。
#
# 用法(容器内): zz-cli-selftest <serverAddr> <pinHex> <user> <password> <tcpChannel> <udpChannel>
# 对应 compose 命令(宿主机): docker compose run --rm client-cli
#
# 状态目录 /tmp/zz-cli-state 挂命名卷,重跑复用设备证书与登录态,
# 同时覆盖「记忆集恢复 + 幂等 enable」路径(ConnectChannel 幂等)。
set -eu

[ "$#" -eq 6 ] || { echo "usage: $0 <serverAddr> <pinHex> <user> <password> <tcpChannel> <udpChannel>" >&2; exit 2; }
serverAddr=$1 pin=$2 user=$3 pass=$4 tcpCh=$5 udpCh=$6

S=/tmp/zz-cli-state
LOG=/tmp/zz-cli-daemon.log

zz client setup --server "$serverAddr" --pin "$pin" --state-dir "$S"
echo "setup OK ($serverAddr)"

# 网关就绪前登录会失败(bootstrap/agent 拉起需要时间),带重试。
# 密码走 stdin(非终端读一行),不进 argv。
i=0
while ! printf '%s\n' "$pass" | zz client login -u "$user" --state-dir "$S"; do
  i=$((i + 1))
  [ "$i" -lt 30 ] || { echo "登录失败(已重试 $i 次)" >&2; exit 1; }
  sleep 2
done
echo "login OK ($user)"

zz client run --state-dir "$S" >"$LOG" 2>&1 &
pid=$!

alive() { kill -0 "$pid" 2>/dev/null; }
fail_dead() {
  echo "daemon 已提前退出" >&2
  cat "$LOG" >&2
  exit 1
}

# 等 daemon 的 IPC socket 就绪(离线快照 running:false,必须等到真的 daemon 应答)。
i=0
until zz client status --json --state-dir "$S" 2>/dev/null | grep -q '"running":true'; do
  alive || fail_dead
  i=$((i + 1))
  [ "$i" -lt 60 ] || { echo "daemon IPC 未就绪" >&2; cat "$LOG" >&2; exit 1; }
  sleep 1
done
echo "daemon OK (pid=$pid)"

listening() { # $1=通道 ID;在监听返回 0
  zz client status --json --state-dir "$S" 2>/dev/null \
    | grep -o "\"channel_id\":\"$1\"[^}]*" | grep -q '"listening":true'
}

wait_listen() { # $1=通道 ID;等到监听返回 0
  i=0
  while ! listening "$1"; do
    alive || fail_dead
    i=$((i + 1))
    [ "$i" -lt 60 ] || { echo "通道 $1 未进入监听" >&2; cat "$LOG" >&2; exit 1; }
    sleep 1
  done
}

wait_stop() { # $1=通道 ID;等到停用返回 0
  i=0
  while listening "$1"; do
    alive || fail_dead
    i=$((i + 1))
    [ "$i" -lt 10 ] || { echo "通道 $1 未停用" >&2; exit 1; }
    sleep 1
  done
}

port_of() { # $1=通道 ID;打印本地监听端口(监听后调用)
  zz client status --json --state-dir "$S" 2>/dev/null \
    | grep -o "\"channel_id\":\"$1\"[^}]*" \
    | sed -n 's/.*"local_port":\([0-9]*\).*/\1/p'
}

zz client enable "$tcpCh" "$udpCh" --state-dir "$S" || { cat "$LOG" >&2; exit 1; }
wait_listen "$tcpCh"
wait_listen "$udpCh"
tcpPort=$(port_of "$tcpCh")
udpPort=$(port_of "$udpCh")
[ -n "$tcpPort" ] && [ -n "$udpPort" ] || { echo "未取到本地端口" >&2; exit 1; }
echo "channels OK ($tcpCh=127.0.0.1:$tcpPort $udpCh=127.0.0.1:$udpPort)"

# TCP/UDP 回声校验(agent/backend 就绪有滞后,带重试)。
# 注意:busybox nc 在 stdin EOF 后立即断开,回声还没回来连接就关了;
# 用 sleep 保持 stdin 打开,发完数据再等一会儿,不依赖具体 nc 变体的 EOF 行为。
i=0
until { sleep 1; echo "cli-tcp-ok"; sleep 2; } | nc -w 10 127.0.0.1 "$tcpPort" | grep -q cli-tcp-ok; do
  alive || fail_dead
  i=$((i + 1))
  [ "$i" -lt 15 ] || { echo "TCP 转发校验失败" >&2; cat "$LOG" >&2; exit 1; }
  sleep 2
done
echo "TCP 转发 OK"
i=0
until { sleep 1; echo "cli-udp-ok"; sleep 2; } | nc -u -w 10 127.0.0.1 "$udpPort" | grep -q cli-udp-ok; do
  alive || fail_dead
  i=$((i + 1))
  [ "$i" -lt 15 ] || { echo "UDP 转发校验失败" >&2; cat "$LOG" >&2; exit 1; }
  sleep 2
done
echo "UDP 转发 OK"

# IPC disable/enable 实时生效。
zz client disable "$tcpCh" --state-dir "$S"
wait_stop "$tcpCh"
zz client enable "$tcpCh" --state-dir "$S"
wait_listen "$tcpCh"
echo "IPC enable/disable 实时生效 OK"

# logout:IPC 应答后 daemon 应以 78(需人工干预)退出。
zz client logout --state-dir "$S"
rc=0
wait "$pid" || rc=$?
[ "$rc" -eq 78 ] || { echo "logout 后 daemon 应退 78,实际 $rc" >&2; cat "$LOG" >&2; exit 1; }
echo "SELFTEST-CLIENT-CLI-OK"
