#!/bin/sh
# 把 dist/zz-client-linux-<arch> 打成无头客户端 RPM(含用户级 systemd 单元)。
# 与 zz-gui 包互不冲突:装 /usr/bin/zz-client,不带桌面文件。
# 用法: scripts/packaging/linux/build-rpm-cli.sh [版本] [架构]
# 架构取 Go 名: amd64 | arm64(二进制纯 Go 交叉编译,打包只需 rpmbuild)。
# 需在 Linux 上运行，依赖 rpmbuild（Ubuntu: apt-get install -y rpm）。
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/../../.." && pwd)
VERSION=${1:?用法: $0 <版本号(from git tag)> [架构]}
ARCH=${2:-amd64}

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
  amd64) RPM_ARCH=x86_64 ;;
  arm64) RPM_ARCH=aarch64 ;;
  *)
    echo "架构须为 amd64 或 arm64（Go 架构名）" >&2
    exit 1
    ;;
esac

BIN="$ROOT/dist/zz-client-linux-$ARCH"
UNIT="$ROOT/scripts/packaging/linux/zz-client.service"
[ -x "$BIN" ] || { echo "缺少 $BIN，请先运行 make build-client-linux" >&2; exit 1; }
[ -f "$UNIT" ] || { echo "缺少 $UNIT" >&2; exit 1; }
command -v rpmbuild >/dev/null 2>&1 || { echo "缺少 rpmbuild（apt-get install -y rpm）" >&2; exit 1; }

TOPDIR=$(mktemp -d "${TMPDIR:-/tmp}/zz-client-rpm.XXXXXX")
trap 'rm -rf "$TOPDIR"' EXIT INT TERM
mkdir -p "$TOPDIR/SOURCES" "$TOPDIR/SPECS" "$TOPDIR/BUILD" "$TOPDIR/BUILDROOT" "$TOPDIR/RPMS" "$TOPDIR/SRPMS"

install -m755 "$BIN" "$TOPDIR/SOURCES/zz-client"
install -m644 "$UNIT" "$TOPDIR/SOURCES/zz-client.service"

cat >"$TOPDIR/SPECS/zz-client.spec" <<EOF
Name:           zz-client
Version:        $VERSION
Release:        1
Summary:        ZZ secure channel headless client
License:        Proprietary
BuildArch:      $RPM_ARCH
Requires:       systemd

%description
ZZ headless client (zz client) for opening local ports to cloud channels
through the ZZ gateway, managed as a user-level systemd service.

%install
install -Dm755 %{_sourcedir}/zz-client %{buildroot}%{_bindir}/zz-client
install -Dm644 %{_sourcedir}/zz-client.service %{buildroot}/usr/lib/systemd/user/zz-client.service

# 用户级单元无法在 root 安装时替某个用户拉起,不做自动启用,只打印提示。
%post
if command -v systemctl >/dev/null 2>&1; then
    systemctl --user daemon-reload >/dev/null 2>&1 || true
fi
cat <<'TIP'

zz-client 已安装。启用（当前用户，开机自启）：
    systemctl --user enable --now zz-client

无人值守（重启后不经登录也保持运行）：
    sudo loginctl enable-linger <你的用户名>

首次使用先在终端完成配置与登录：
    zz client setup --server <地址:端口> --pin <证书指纹>
    zz client login

TIP
exit 0

%files
%{_bindir}/zz-client
/usr/lib/systemd/user/zz-client.service
EOF

rpmbuild -bb --define "_topdir $TOPDIR" "$TOPDIR/SPECS/zz-client.spec" >/dev/null

RPM=$(find "$TOPDIR/RPMS" -type f -name '*.rpm' | head -1)
[ -n "$RPM" ] || { echo "rpmbuild 未产出 rpm" >&2; exit 1; }
mkdir -p "$ROOT/dist"
OUT="$ROOT/dist/$(basename "$RPM")"
cp "$RPM" "$OUT"
echo "built: $OUT"
