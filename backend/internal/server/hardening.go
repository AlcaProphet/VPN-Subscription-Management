package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/config"
)

// isRequestBodyTooLarge 判断错误是否由 MaxBytesReader 的路由请求体上限触发。
func isRequestBodyTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

// newHTTPServer 构造带超时配置的 http.Server；超时值从 system_config 启动时读取。
func newHTTPServer(addr string, handler http.Handler, cfg *config.Service) *http.Server {
	ctx := context.Background()
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: time.Duration(cfg.GetInt(ctx, "http_read_header_timeout_sec", 5)) * time.Second,
		ReadTimeout:       time.Duration(cfg.GetInt(ctx, "http_read_timeout_sec", 60)) * time.Second,
		WriteTimeout:      time.Duration(cfg.GetInt(ctx, "http_write_timeout_sec", 300)) * time.Second,
		IdleTimeout:       time.Duration(cfg.GetInt(ctx, "http_idle_timeout_sec", 120)) * time.Second,
	}
}

// bodyLimitMiddleware 按路由分级限制请求体。
func bodyLimitMiddleware(cfg *config.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if embeddedPage(c) {
			c.Next()
			return
		}
		// 在请求体、鉴权与应急门禁之前设置，覆盖提前返回的响应。
		if path := c.Request.URL.Path; path == providerTrafficHomePath || path == providerTrafficAdminPath ||
			strings.HasPrefix(path, providerTrafficAdminPath+"/") {
			c.Header("Cache-Control", "no-store")
		}
		path := c.FullPath()
		ctx := c.Request.Context()
		var limit int64
		switch {
		case path == restoreUpload:
			// 专用流式接收在授权和卷容量检查后计算实际字节上限。
			c.Next()
			return
		case isRestorePath(path), isBackupsPath(path):
			limit = 16 << 10
		case strings.HasPrefix(path, "/api/admin/platforms/:id/installers"):
			limit = 320 << 20 // 300MB 文件 + multipart 余量
		case strings.Contains(path, "/versions") || strings.Contains(path, "/custom") ||
			strings.Contains(path, "/api/admin/shares") || strings.Contains(path, "/api/admin/rules"):
			limit = 55 << 20 // 50MB 内容 + multipart/文本余量
		default:
			limit = int64(cfg.GetInt(ctx, "http_max_body_mb", 4)) << 20
		}
		if c.Request.ContentLength > limit {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"code": 413, "message": "请求体过大"})
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		c.Next()
	}
}

func restoreNoStore() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isRestorePath(c.Request.URL.Path) || isBackupsPath(c.Request.URL.Path) || c.FullPath() == config.OidcCallbackPath {
			c.Header("Cache-Control", "no-store")
		}
		if c.FullPath() == config.OidcCallbackPath {
			c.Header("Referrer-Policy", "no-referrer")
		}
		c.Next()
	}
}

// clearWriteDeadline 供 SSE、备份和公开大文件等长传输端点清除 WriteTimeout。
func clearWriteDeadline(c *gin.Context) {
	if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Time{}); err != nil {
		// 当前 ResponseWriter 不支持 deadline 时保持原设置，不阻断长传输。
	}
}

// boundUpload 给大文件读取保留独立期限，维护排空时提前结束慢速上传。
func boundUpload(c *gin.Context) func() {
	if err := http.NewResponseController(c.Writer).SetReadDeadline(time.Now().Add(3 * time.Hour)); err != nil {
		// 当前 ResponseWriter 不支持 deadline 时保持原设置。
	}
	return endTransferOnDrain(c, true)
}
