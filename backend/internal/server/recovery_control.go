package server

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/config"
	"vpn-sub/internal/proxytrust"
	"vpn-sub/internal/restore"
)

type RecoveryOption func(*setupRestoreHandler)

func WithRecoveryWindow(window *restore.Window, wake func()) RecoveryOption {
	return func(h *setupRestoreHandler) { h.window, h.wake = window, wake }
}

// NewRecoveryControl 装配与业务路径无关的控制面。即使业务库无法打开也可查询恢复。
func NewRecoveryControl(window *restore.Window, state func() string, lg *slog.Logger, mode string, trust *proxytrust.Policy, port string) (*Server, error) {
	engine := gin.New()
	if err := applyTrustProxy(engine, trust); err != nil {
		return nil, err
	}
	cfg := config.NewService(nil, lg)
	h := &setupRestoreHandler{window: window, trust: trust}
	engine.Use(requestLogger(lg), panicRecovery(lg), securityHeaders(), restoreNoStore(), loggerContextMiddleware(lg))
	engine.Use(func(c *gin.Context) {
		switch c.FullPath() {
		case "/health", "/assets/*filepath", "/api/system/status", restorePath + "/availability", restorePath + "/status":
			c.Next()
			return
		}
		if c.Request.Method == http.MethodGet && isSPAPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		c.Header("Retry-After", "5")
		c.Header("Cache-Control", "no-store")
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, Response{Code: http.StatusServiceUnavailable, Message: restore.ErrSwitchUnresolved.Error()})
	})
	registerHealth(engine)
	engine.GET("/api/system/status", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		OK(c, gin.H{"app_mode": mode, "recovery_state": state(), "business_ready": false, "configured": false, "emergency": false})
	})
	engine.GET(restorePath+"/availability", func(c *gin.Context) { OK(c, gin.H{"available": window.Available()}) })
	engine.GET(restorePath+"/status", h.status)
	if err := registerStatic(engine, "", trust); err != nil {
		return nil, err
	}
	return &Server{engine: engine, httpSrv: newHTTPServer(":"+port, engine, cfg)}, nil
}
