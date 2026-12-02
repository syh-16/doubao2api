# 多阶段构建：最终镜像仅包含单个静态 Go 网关二进制 + 根证书
FROM golang:1.22-alpine AS builder
WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/doubao2api ./cmd/server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
ENV TZ=Asia/Shanghai
WORKDIR /app
COPY --from=builder /out/doubao2api /app/doubao2api
COPY config.example.json /app/config.example.json
# 首次启动时若挂载卷中尚未创建配置文件，自动从内置示例初始化，避免直接退出
RUN printf '#!/bin/sh\nset -e\nif [ "$#" -eq 0 ]; then\n  cfg="${DOUBAO2API_CONFIG:-/data/config.json}"\n  if [ ! -f "$cfg" ]; then\n    mkdir -p "$(dirname "$cfg")"\n    cp /app/config.example.json "$cfg"\n    echo "initialized default config at $cfg"\n  fi\n  exec /app/doubao2api -config "$cfg"\nfi\nexec /app/doubao2api "$@"\n' > /app/entrypoint.sh \
    && chmod +x /app/entrypoint.sh
EXPOSE 8850
ENTRYPOINT ["/app/entrypoint.sh"]
