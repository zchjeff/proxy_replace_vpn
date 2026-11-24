#!/bin/sh
# zz-server 数据库手动备份(VACUUM INTO);服务端自身每日自动备份,
# 此脚本供运维在变更前手动触发。
set -eu
DATA_DIR="${1:-/var/lib/zz}"
OUT="${2:-${DATA_DIR}/backup-manual-$(date +%Y%m%d-%H%M%S).db}"
sqlite3 "${DATA_DIR}/zz.db" "VACUUM INTO '${OUT}';"
echo "已备份: ${OUT}"
