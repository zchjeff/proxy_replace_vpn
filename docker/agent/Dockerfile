# syntax=docker/dockerfile:1
# zz-agent 运行镜像:只含二进制与容器入口,无任何敏感物(证书/policy/cap
# 均在安装物料里,由 compose 挂载 ./etc/zz:/etc/zz 注入)。
# 构建上下文 = make build-agent-image 准备的 .build/agent-image/
# (内含 zz-agent 与 docker-entrypoint.sh)。
ARG ZZ_AGENT_BASE_IMAGE=alpine:3.20
FROM ${ZZ_AGENT_BASE_IMAGE}
ENV TZ=Asia/Shanghai
COPY zz-agent /usr/local/bin/zz-agent
COPY docker-entrypoint.sh /usr/local/bin/zz-agent-entrypoint
RUN chmod 0755 /usr/local/bin/zz-agent /usr/local/bin/zz-agent-entrypoint
ENTRYPOINT ["/usr/local/bin/zz-agent-entrypoint"]
