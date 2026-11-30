# syntax=docker/dockerfile:1

# ---- 构建阶段：按目标架构交叉编译静态二进制（CGO 关闭，SQLite 用纯 Go 实现）----
FROM --platform=$BUILDPLATFORM golang:1.23-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /out/inventory .

# ---- 运行阶段：极小镜像，数据卷挂在 /data ----
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
ENV INV_DATA=/data \
    PORT=8080 \
    TZ=Asia/Shanghai
WORKDIR /app
COPY --from=build /out/inventory /app/inventory
VOLUME ["/data"]
EXPOSE 8080
ENTRYPOINT ["/app/inventory"]
