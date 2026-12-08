#!/bin/sh
# 把 dist/zz-client-linux-<arch> 打成无头客户端 Debian 包(含用户级 systemd 单元)。
# 与 zz-gui 包互不冲突:装 /usr/bin/zz-client,不带桌面文件。
# 用法: scripts/packaging/linux/build-deb-cli.sh [版本] [架构]
# 架构取 Go 名: amd64 | arm64(二进制纯 Go 交叉编译,打包只需 dpkg-deb)。
# 需在 Linux 上运行，依赖 dpkg-deb（Ubuntu: apt-get install -y dpkg-dev）。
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
    echo "非法 Debian 版本号: $VERSION" >&2
    exit 1
    ;;
esac

case "$ARCH" in
  amd64|arm64) ;;
  *)
    echo "架构须为 amd64 或 arm64（Go 架构名）" >&2
    exit 1
    ;;
esac

BIN="$ROOT/dist/zz-client-linux-$ARCH"
UNIT="$ROOT/scripts/packaging/linux/zz-client.service"
[ -x "$BIN" ] || { echo "缺少 $BIN，请先运行 make build-client-linux" >&2; exit 1; }
[ -f "$UNIT" ] || { echo "缺少 $UNIT" >&2; exit 1; }
command -v dpkg-deb >/dev/null 2>&1 || { echo "缺少 dpkg-deb（apt-get install -y dpkg-dev）" >&2; exit 1; }

STAGE=$(mktemp -d "${TMPDIR:-/tmp}/zz-client-deb.XXXXXX")
trap 'rm -rf "$STAGE"' EXIT INT TERM

install -Dm755 "$BIN" "$STAGE/usr/bin/zz-client"
install -Dm644 "$UNIT" "$STAGE/usr/lib/systemd/user/zz-client.service"

SIZE=$(du -sk "$STAGE" | awk '{print $1}')
mkdir -p "$STAGE/DEBIAN"
cat >"$STAGE/DEBIAN/control" <<EOF
Package: zz-client
Version: $VERSION
Section: net
Priority: optional
Architecture: $ARCH
Maintainer: ZZ Team <dev@zz.local>
Installed-Size: $SIZE
Depends: systemd
Description: ZZ secure channel headless client
 ZZ headless client (zz client) for opening local ports to cloud channels
 through the ZZ gateway, managed as a user-level systemd service.
EOF
chmod 0644 "$STAGE/DEBIAN/control"

# 用户级单元无法在 root 安装时替某个用户拉起,不做自动启用,只打印提示。
cat >"$STAGE/DEBIAN/postinst" <<'POSTINST'
#!/bin/sh
set -e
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
POSTINST
chmod 0755 "$STAGE/DEBIAN/postinst"

mkdir -p "$ROOT/dist"
OUT_DEB="$ROOT/dist/zz-client_${VERSION}_${ARCH}.deb"
OUT_TGZ="$ROOT/dist/zz-client-${VERSION}-linux-${ARCH}.tar.gz"

tar -C "$STAGE" -czf "$OUT_TGZ" usr
dpkg-deb --build --root-owner-group "$STAGE" "$OUT_DEB" >/dev/null

echo "built: $OUT_DEB"
echo "built: $OUT_TGZ"
