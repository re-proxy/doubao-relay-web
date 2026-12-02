# syntax=docker/dockerfile:1

# 基础镜像可用构建参数换成可用的镜像站（见 README「网络受限」）。
ARG GOLANG_IMAGE=golang:1.25-alpine
ARG ALPINE_IMAGE=alpine:3.22

FROM ${GOLANG_IMAGE} AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY web ./web
# 前端资源通过 //go:embed web 打进二进制，构建上下文缺 web/ 会直接失败。
RUN test -f web/index.html || { \
      echo "ERROR: 构建上下文里没有 web/ 目录。" >&2; \
      echo "       稀疏检出请先执行: git sparse-checkout add web（或 git sparse-checkout disable）" >&2; \
      exit 1; \
    }
RUN go test ./... && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /relay .

FROM ${ALPINE_IMAGE}
# tzdata 让签到/日志按 TZ 显示正确本地时间；ca-certificates 用于访问豆包 HTTPS。
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 10001 relay \
    && adduser -D -u 10001 -G relay relay \
    && mkdir -p /data \
    && chown relay:relay /data
COPY --from=build /relay /usr/local/bin/relay
USER 10001:10001
ENV RELAY_DATA_DIR=/data \
    PORT=8317 \
    TZ=Asia/Shanghai
EXPOSE 8317
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["relay", "healthcheck"]
ENTRYPOINT ["relay"]
