# ============ 阶段一：前端构建 ============
FROM node:24-alpine AS frontend
WORKDIR /build
COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci
COPY frontend/ ./
RUN npm run build

# ============ 阶段二：后端静态编译（CGO_ENABLED=0）============
FROM golang:1.26-alpine AS backend
WORKDIR /build
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend/ ./
# 用真实前端产物替换 embed 占位目录，再编译进二进制
COPY --from=frontend /build/dist ./web/dist
ARG APP_BUILD_VERSION=
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X vpn-sub/internal/backup.buildVersion=${APP_BUILD_VERSION}" -o /out/server ./cmd/server

# ============ 阶段三：最小运行时 ============
FROM alpine:3.24

# 安装当前 Alpine 分支的运行时安全补丁并更新 CA 证书存储。
RUN apk upgrade --no-cache \
 && apk add --no-cache ca-certificates su-exec \
 && test -s /etc/ssl/certs/ca-certificates.crt

# 入口准备数据目录后降权，业务进程始终以非 root 用户运行。
# 固定高位 UID/GID，避免 Alpine 自动分配的低位系统账号编号。
RUN addgroup -S -g 10001 app && adduser -S -u 10001 -G app app
COPY --from=backend /out/server /server
# 预建 /public 目录结构（安装包/站点资源，Build2 填充内容）；数据卷承载全部持久化
ENV DATA_DIR=/data
RUN mkdir -p /data && chown -R app:app /data
VOLUME ["/data"]
EXPOSE 8080
COPY --chmod=0755 docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["/server"]
