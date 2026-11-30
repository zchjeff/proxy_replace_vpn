#!/bin/sh
# 生成 agent 源码归档(供「源码自建」安装物料 / 服务端镜像内置使用)。
#
# 只打 -tags agent 实际依赖的模块内包(zz/cmd/zz + zz/internal/agent 等),
# signer / store / console 因 build tag 天然不在依赖图里,不会进归档;
# 另附 go.mod / go.sum 与容器入口脚本,目标机 docker compose up -d --build
# 即可从 src/ 现场构建镜像。
#
# 用法: sh scripts/build-agent-src.sh [输出路径]
# 默认输出 dist/zz-agent-src.tgz。
set -eu

out=${1:-dist/zz-agent-src.tgz}
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

mkdir -p "$tmp/docker/agent"
cp "$root/go.mod" "$root/go.sum" "$tmp/"
cp "$root/docker/agent/docker-entrypoint.sh" "$tmp/docker/agent/"

cd "$root"
for dir in $(go list -deps -tags agent -f '{{if .Module}}{{if eq .Module.Path "zz"}}{{.Dir}}{{end}}{{end}}' ./cmd/zz | sort -u); do
	rel=${dir#"$root"/}
	mkdir -p "$tmp/$rel"
	cp -R "$dir"/. "$tmp/$rel"/
	# 只保留 -tags agent 下参与编译的 Go 文件:服务端/客户端专用源码
	# (如 cmd_server.go、cmd_client.go)按其 build tag 被剔除,不随物料下发。
	keep=$(go list -tags agent -f '{{range .GoFiles}}{{.}} {{end}}' "$dir")
	for f in "$tmp/$rel"/*.go; do
		[ -e "$f" ] || continue
		b=$(basename "$f")
		case " $keep " in
		*" $b "*) ;;
		*) rm -f "$f" ;;
		esac
	done
done

mkdir -p "$(dirname "$out")"
find "$tmp" -name '*_test.go' -delete
tar -czf "$out" -C "$tmp" .
echo "agent 源码归档: $out"