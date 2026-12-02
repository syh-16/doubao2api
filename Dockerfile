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
EXPOSE 8850
ENTRYPOINT ["/app/doubao2api"]
CMD ["-config", "/data/config.json"]
