#!/bin/sh
# 把 dist/zz-gui 打成 Debian 安装包与可移植 tar.gz。
# 用法: scripts/packaging/linux/build-deb.sh [版本] [架构]
# 需在 Linux 上运行，依赖 dpkg-deb（Ubuntu: apt-get install -y dpkg-dev）。
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/../../.." && pwd)
VERSION=${1:?用法: $0 <版本号(from git tag)> [架构]}
ARCH=${2:-$(dpkg --print-architecture)}

case "$VERSION" in
  [0-9]*) ;;
  *) VERSION="0.$VERSION" ;;
esac
case "$VERSION" in
  *[!0-9A-Za-z.+~-]*)
    echo "非法 Debian 版本号: $VERSION" >&2
    exit 1
    ;;
esac

BIN="$ROOT/dist/zz-gui"
ICON="$ROOT/cmd/zz-gui/Icon.png"
DESKTOP="$ROOT/scripts/packaging/linux/io.zz.desktop"
[ -x "$BIN" ] || { echo "缺少 $BIN，请先运行 make build-gui GUI_OS=linux" >&2; exit 1; }
[ -f "$ICON" ] || { echo "缺少 $ICON" >&2; exit 1; }
[ -f "$DESKTOP" ] || { echo "缺少 $DESKTOP" >&2; exit 1; }
command -v dpkg-deb >/dev/null 2>&1 || { echo "缺少 dpkg-deb（apt-get install -y dpkg-dev）" >&2; exit 1; }

STAGE=$(mktemp -d "${TMPDIR:-/tmp}/zz-gui-deb.XXXXXX")
trap 'rm -rf "$STAGE"' EXIT INT TERM

install -Dm755 "$BIN" "$STAGE/usr/bin/zz-gui"
install -Dm644 "$ICON" "$STAGE/usr/share/icons/hicolor/512x512/apps/io.zz.desktop.png"
install -Dm644 "$DESKTOP" "$STAGE/usr/share/applications/io.zz.desktop.desktop"

SIZE=$(du -sk "$STAGE" | awk '{print $1}')
mkdir -p "$STAGE/DEBIAN"
cat >"$STAGE/DEBIAN/control" <<EOF
Package: zz-gui
Version: $VERSION
Section: net
Priority: optional
Architecture: $ARCH
Maintainer: ZZ Team <dev@zz.local>
Installed-Size: $SIZE
Depends: libc6, libgl1, libx11-6, libxrandr2, libxinerama1, libxcursor1, libxi6, libxxf86vm1, libxkbcommon0, libxkbcommon-x11-0
Description: ZZ secure channel client
 ZZ client for opening local ports to cloud channels through the ZZ gateway.
EOF
chmod 0644 "$STAGE/DEBIAN/control"

mkdir -p "$ROOT/dist"
OUT_DEB="$ROOT/dist/zz-gui_${VERSION}_${ARCH}.deb"
OUT_TGZ="$ROOT/dist/zz-gui-${VERSION}-linux-${ARCH}.tar.gz"

tar -C "$STAGE" -czf "$OUT_TGZ" usr
dpkg-deb --build --root-owner-group "$STAGE" "$OUT_DEB" >/dev/null

echo "built: $OUT_DEB"
echo "built: $OUT_TGZ"