#!/bin/sh
# 把 dist/zz.app 打成 DMG 与 PKG（未签名；签名/公证需 Apple Developer ID）。
# 用法: scripts/packaging/macos/build-dmg.sh <版本> [架构]
#   架构可选 amd64 / arm64（也接受 x86_64 / aarch64，自动归一）。给了架构就把
#   它写进 dmg/pkg 文件名，使自更新清单能精确区分 Intel 与 Apple Silicon，
#   避免 Intel 机器拿到 arm64 包。不给则保持旧文件名 zz-<版本>.dmg/pkg。
# 只在 macOS 上运行。
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/../../.." && pwd)
VERSION=${1:?用法: $0 <版本号(from git tag)> [架构]}
ARCH=${2:-}
case "$ARCH" in
    x86_64|amd64) ARCH=amd64 ;;
    aarch64|arm64) ARCH=arm64 ;;
esac
APP="$ROOT/dist/zz.app"

# pkgbuild --version 只接受纯数字点分版本；预发布/研发版号取其数字前缀。
PKG_VERSION=$(printf '%s' "$VERSION" | sed -nE 's/^([0-9]+(\.[0-9]+)*).*/\1/p')
[ -n "$PKG_VERSION" ] || PKG_VERSION=0.0.0

[ -d "$APP" ] || { echo "缺少 $APP，请先运行 make build-gui GUI_OS=darwin" >&2; exit 1; }
command -v hdiutil >/dev/null 2>&1 || { echo "缺少 hdiutil（仅 macOS）" >&2; exit 1; }
command -v pkgbuild >/dev/null 2>&1 || { echo "缺少 pkgbuild（仅 macOS）" >&2; exit 1; }

STAGE=$(mktemp -d "${TMPDIR:-/tmp}/zz-dmg.XXXXXX")
trap 'rm -rf "$STAGE"' EXIT INT TERM

cp -R "$APP" "$STAGE/zz.app"
ln -s /Applications "$STAGE/Applications"

mkdir -p "$ROOT/dist"
if [ -n "$ARCH" ]; then
    OUT_DMG="$ROOT/dist/zz-$VERSION-$ARCH.dmg"
    OUT_PKG="$ROOT/dist/zz-$VERSION-$ARCH.pkg"
else
    OUT_DMG="$ROOT/dist/zz-$VERSION.dmg"
    OUT_PKG="$ROOT/dist/zz-$VERSION.pkg"
fi

hdiutil create -volname "ZZ" -srcfolder "$STAGE" -ov -format UDZO "$OUT_DMG" >/dev/null
pkgbuild --component "$APP" --install-location /Applications \
  --identifier io.zz.desktop --version "$PKG_VERSION" "$OUT_PKG" >/dev/null

echo "built: $OUT_DMG"
echo "built: $OUT_PKG"