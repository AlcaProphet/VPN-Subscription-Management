package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/admission"
)

const legacyBackupPath = "/api/admin/settings/backup"

func embeddedPage(c *gin.Context) bool {
	switch c.FullPath() {
	case "/health", "/assets/*filepath":
		return true
	case "":
		p := c.Request.URL.Path
		return c.Request.Method == http.MethodGet && !strings.HasPrefix(p, "/api/") &&
			!strings.HasPrefix(p, "/public/") && p != "/public"
	default:
		return false
	}
}

// backupGate 放在会读库的通用中间件之前。备份端点仍经过实时会话和角色校验。
func backupGate(gate *admission.Gate) gin.HandlerFunc {
	return func(c *gin.Context) {
		if embeddedPage(c) || isBackupsPath(c.FullPath()) || (c.Request.Method == http.MethodGet && c.FullPath() == legacyBackupPath) {
			c.Next()
			return
		}
		ctx, release, err := gate.Business(c.Request.Context())
		if err != nil {
			c.Header("Retry-After", "5")
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, Response{Code: http.StatusServiceUnavailable, Message: admission.ErrPaused.Error()})
			return
		}
		defer release()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// endTransferOnDrain 中断因客户端慢速读写而阻塞的传输。业务提交保持自己的上下文。
func endTransferOnDrain(c *gin.Context, read bool) func() {
	draining := admission.DrainSignal(c.Request.Context())
	if draining == nil {
		return func() {}
	}
	controller := http.NewResponseController(c.Writer)
	setDeadline := controller.SetWriteDeadline
	if read {
		setDeadline = controller.SetReadDeadline
	}
	stop, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-draining:
			if err := setDeadline(time.Now()); err != nil {
				// 不支持 deadline 的测试或代理 writer 仍受排空时限约束。
			}
		case <-stop:
		}
	}()
	return func() {
		close(stop)
		<-exited
	}
}
