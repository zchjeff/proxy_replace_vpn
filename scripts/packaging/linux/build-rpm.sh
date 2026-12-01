#!/bin/sh
# 把 dist/zz-gui 打成 RPM。
# 用法: scripts/packaging/linux/build-rpm.sh [版本] [架构]
# 需在 Linux 上运行，依赖 rpmbuild（Ubuntu: apt-get install -y rpm）。
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/../../.." && pwd)
VERSION=${1:?用法: $0 <版本号(from git tag)> [架构]}
ARCH=${2:-$(uname -m)}

case "$VERSION" in
  [0-9]*) ;;
  *) VERSION="0.$VERSION" ;;
esac
case "$VERSION" in
  *[!0-9A-Za-z.+~-]*)
    echo "非法 RPM 版本号: $VERSION" >&2
    exit 1
    ;;
esac

case "$ARCH" in
  x86_64|amd64) RPM_ARCH=x86_64 ;;
  aarch64|arm64) RPM_ARCH=aarch64 ;;
  *) RPM_ARCH=$ARCH ;;
esac

BIN="$ROOT/dist/zz-gui"
ICON="$ROOT/cmd/zz-gui/Icon.png"
DESKTOP="$ROOT/scripts/packaging/linux/io.zz.desktop"
[ -x "$BIN" ] || { echo "缺少 $BIN，请先运行 make build-gui GUI_OS=linux" >&2; exit 1; }
[ -f "$ICON" ] || { echo "缺少 $ICON" >&2; exit 1; }
[ -f "$DESKTOP" ] || { echo "缺少 $DESKTOP" >&2; exit 1; }
command -v rpmbuild >/dev/null 2>&1 || { echo "缺少 rpmbuild（apt-get install -y rpm）" >&2; exit 1; }

TOPDIR=$(mktemp -d "${TMPDIR:-/tmp}/zz-gui-rpm.XXXXXX")
trap 'rm -rf "$TOPDIR"' EXIT INT TERM
mkdir -p "$TOPDIR/SOURCES" "$TOPDIR/SPECS" "$TOPDIR/BUILD" "$TOPDIR/BUILDROOT" "$TOPDIR/RPMS" "$TOPDIR/SRPMS"

install -m755 "$BIN" "$TOPDIR/SOURCES/zz-gui"
install -m644 "$ICON" "$TOPDIR/SOURCES/io.zz.desktop.png"
install -m644 "$DESKTOP" "$TOPDIR/SOURCES/io.zz.desktop"

cat >"$TOPDIR/SPECS/zz-gui.spec" <<EOF
Name:           zz-gui
Version:        $VERSION
Release:        1
Summary:        ZZ secure channel client
License:        Proprietary
BuildArch:      $RPM_ARCH
Requires:       glibc, mesa-libGL, libX11, libXrandr, libXinerama, libXcursor, libXi, libxkbcommon, libXxf86vm, libxkbcommon-x11

%description
ZZ client for opening local ports to cloud channels through the ZZ gateway.

%install
install -Dm755 %{_sourcedir}/zz-gui %{buildroot}%{_bindir}/zz-gui
install -Dm644 %{_sourcedir}/io.zz.desktop %{buildroot}%{_datadir}/applications/io.zz.desktop.desktop
install -Dm644 %{_sourcedir}/io.zz.desktop.png %{buildroot}%{_datadir}/icons/hicolor/512x512/apps/io.zz.desktop.png

%files
%{_bindir}/zz-gui
%{_datadir}/applications/io.zz.desktop.desktop
%{_datadir}/icons/hicolor/512x512/apps/io.zz.desktop.png
EOF

rpmbuild -bb --define "_topdir $TOPDIR" "$TOPDIR/SPECS/zz-gui.spec" >/dev/null

RPM=$(find "$TOPDIR/RPMS" -type f -name '*.rpm' | head -1)
[ -n "$RPM" ] || { echo "rpmbuild 未产出 rpm" >&2; exit 1; }
mkdir -p "$ROOT/dist"
OUT="$ROOT/dist/$(basename "$RPM")"
cp "$RPM" "$OUT"
echo "built: $OUT"