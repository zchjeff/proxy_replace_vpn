# syntax=docker/dockerfile:1

# ZZ 服务端 / agent / 测试客户端共用镜像。
# 服务端与 agent 都是 CGO_ENABLED=0 的静态 Go 程序,运行层只留 Alpine。
FROM golang:1.27-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -tags agent -o /out/zz-agent ./cmd/zz \
 && CGO_ENABLED=0 go build -trimpath -o /out/zz ./cmd/zz \
 && CGO_ENABLED=0 go build -trimpath -o /out/zzselftest ./scripts/zzselftest \
 && CGO_ENABLED=0 go build -trimpath -o /out/zz-testbackend ./cmd/zz-testbackend

FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata sqlite \
 && addgroup -S zz 2>/dev/null || true \
 && adduser -S -G zz zz 2>/dev/null || true

ENV TZ=Asia/Shanghai
COPY --from=build /out/zz /usr/local/bin/zz
COPY --from=build /out/zz-agent /usr/local/bin/zz-agent
COPY --from=build /out/zzselftest /usr/local/bin/zzselftest
COPY --from=build /out/zz-testbackend /usr/local/bin/zz-testbackend
COPY deploy/docker/bootstrap.sh /usr/local/bin/zz-bootstrap
COPY docker/agent/docker-entrypoint.sh /usr/local/bin/zz-agent-entrypoint
RUN chmod 0755 /usr/local/bin/zz /usr/local/bin/zz-agent /usr/local/bin/zzselftest \
      /usr/local/bin/zz-testbackend /usr/local/bin/zz-bootstrap /usr/local/bin/zz-agent-entrypoint

# 测试环境默认 root:agent 需要绑定 443;服务端也可用非 root 运行。
ENTRYPOINT ["/usr/local/bin/zz"]
CMD ["--help"]