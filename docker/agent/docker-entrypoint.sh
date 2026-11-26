#!/bin/sh
# zz-agent 容器入口(在镜像内,由安装物料的 compose 挂载注入配置):
#   ./etc/zz:/etc/zz   证书 / policy / cap(物料解压目录内)
# 校验齐套后先 selfcheck(试绑 443;compose 已替换旧容器,端口空闲),
# 全绿才前台运行。
set -eu
CONF=/etc/zz/policy.yaml
for f in /etc/zz/certs/agent.crt /etc/zz/certs/agent.key "$CONF" /etc/zz/cap.yaml; do
  [ -f "$f" ] || { echo "缺少 $f(物料 compose 需挂载 ./etc/zz:/etc/zz)" >&2; exit 1; }
done
zz-agent agent selfcheck --config "$CONF"
exec zz-agent agent run --config "$CONF"
