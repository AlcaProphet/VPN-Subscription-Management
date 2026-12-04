package server

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/proxytrust"
	"vpn-sub/internal/restore"
	"vpn-sub/internal/setup"
	"vpn-sub/internal/store"
)

const (
	restorePath   = "/api/setup/restore"
	restoreUpload = restorePath + "/upload"
	restoreCookie = "vpn_restore"
)

type setupRestoreHandler struct {
	window *restore.Window
	trust  *proxytrust.Policy
	wake   func()
}

func registerSetupRestore(engine *gin.Engine, h *setupRestoreHandler) {
	g := engine.Group(restorePath)
	g.GET("/availability", func(c *gin.Context) { OK(c, gin.H{"available": h.window.Available()}) })
	g.POST("/authorize", h.authorize)
	g.GET("/status", h.status)
	g.POST("/upload", h.upload)
	g.PUT("/address", h.adjust)
	g.POST("/cancel", h.cancel)
	g.POST("/oidc/start", h.startOIDC)
	g.POST("/commit", h.commit)
}

func isRestorePath(value string) bool {
	return value == restorePath || strings.HasPrefix(value, restorePath+"/")
}

// 同一初始化锁覆盖鉴权后实际执行的数据写入及清空后的文件删除。
func setupInitializationGate(window *restore.Window, restoreHandler *setupRestoreHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		if restoreHandler != nil && isRestoreOIDCCallback(c) {
			restoreHandler.completeOIDC(c)
			c.Abort()
			return
		}
		switch c.FullPath() {
		case "/api/setup/quickstart", "/api/setup/oidc", "/api/setup/oidc/test", "/api/setup/import",
			"/api/auth/register", "/api/auth/oidc/login", config.OidcCallbackPath,
			"/api/auth/oidc/mock/login", "/api/auth/oidc/bind", "/api/auth/oidc/exchange",
			"/api/admin/settings/clear_all", "/api/admin/settings/import",
			"/api/emergency/reinitialize", "/api/emergency/reset_password":
			release, err := window.BeginInitialization()
			if err != nil {
				c.Header("Cache-Control", "no-store")
				restoreFail(c, err)
				c.Abort()
				return
			}
			defer release()
		}
		c.Next()
	}
}

var restorePrefix = regexp.MustCompile(`^/[A-Za-z0-9._~/\-]+$`)

// externalBinding 使用当前请求经信任策略得到的 HTTPS 入口。浏览器
// Origin 只包含 scheme 和 authority，Cookie 和授权还限定实际代理前缀。
func (h *setupRestoreHandler) externalBinding(c *gin.Context, change bool) (audience, cookiePath string, ok bool) {
	r := c.Request
	trusted := h.trust != nil && h.trust.Trusted(r.RemoteAddr)
	origin, err := url.Parse(setup.DeriveFrontendURL(r, trusted))
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" ||
		origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" {
		return "", "", false
	}
	origin.Host = strings.ToLower(origin.Host)
	if origin.Port() == "443" {
		origin.Host = strings.TrimSuffix(origin.Host, ":443")
	}
	base := origin.String()
	if change && (len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != base) {
		return "", "", false
	}
	prefix := ""
	if trusted {
		prefix = strings.TrimSuffix(r.Header.Get("X-Forwarded-Prefix"), "/")
		if prefix != "" && (len(prefix) > 1024 || !restorePrefix.MatchString(prefix) || path.Clean(prefix) != prefix) {
			return "", "", false
		}
	}
	return base + prefix, prefix + restorePath, true
}

func (h *setupRestoreHandler) binding(c *gin.Context, change bool) (string, string, bool) {
	audience, _, ok := h.externalBinding(c, change)
	if !ok {
		Fail(c, http.StatusForbidden, "恢复请求须使用同源 HTTPS 入口")
		return "", "", false
	}
	cookie, err := c.Request.Cookie(restoreCookie)
	if err != nil {
		restoreFail(c, restore.ErrOperationAuth)
		return "", "", false
	}
	return cookie.Value, audience, true
}

func (h *setupRestoreHandler) authorize(c *gin.Context) {
	audience, cookiePath, ok := h.externalBinding(c, true)
	if !ok {
		Fail(c, http.StatusForbidden, "恢复请求须使用同源 HTTPS 入口")
		return
	}
	var req struct {
		Code string `json:"code" binding:"required,len=43"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		req.Code = ""
	}
	grant, err := h.window.Authorize(c.Request.Context(), req.Code, audience, c.ClientIP())
	if err != nil {
		restoreFail(c, err)
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{Name: restoreCookie, Value: grant.Value, Path: cookiePath,
		Expires: grant.Until, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	OK(c, nil)
}

func (h *setupRestoreHandler) status(c *gin.Context) {
	grant, audience, ok := h.binding(c, false)
	if !ok {
		return
	}
	status, err := h.window.Status(c.Request.Context(), grant, audience)
	if err != nil {
		restoreFail(c, err)
		return
	}
	OK(c, status)
}

func (h *setupRestoreHandler) upload(c *gin.Context) {
	grant, audience, ok := h.binding(c, true)
	if !ok {
		return
	}
	// 文件是原始请求体。可选密码作为 UTF-8 字节的 base64url 值经请求头传递。
	header := c.GetHeader("X-Restore-Password")
	if c.ContentType() != "application/octet-stream" {
		Fail(c, http.StatusBadRequest, "上传参数无效")
		return
	}
	password, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		Fail(c, http.StatusBadRequest, "上传参数无效")
		return
	}
	err = h.window.Upload(c.Request.Context(), grant, audience, c.ClientIP(), c.Request.ContentLength, string(password),
		func(ctx context.Context) (io.Reader, func()) { return restoreUploadBody(ctx, c) })
	if err != nil {
		restoreFail(c, err)
		return
	}
	OK(c, nil)
}

func (h *setupRestoreHandler) adjust(c *gin.Context) {
	grant, audience, ok := h.binding(c, true)
	if !ok {
		return
	}
	var req struct {
		FrontendURL  string                     `json:"frontend_url" binding:"max=4096"`
		CallbackMode config.RestoreCallbackMode `json:"callback_mode"`
		CallbackURL  string                     `json:"callback_url" binding:"max=4096"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, "地址参数无效")
		return
	}
	err := h.window.Adjust(c.Request.Context(), grant, audience, config.RestoreAddressChange{
		FrontendURL: req.FrontendURL, CallbackMode: req.CallbackMode, CallbackURL: req.CallbackURL})
	if err != nil {
		restoreFail(c, err)
		return
	}
	OK(c, nil)
}

func (h *setupRestoreHandler) cancel(c *gin.Context) {
	grant, audience, ok := h.binding(c, true)
	if !ok {
		return
	}
	if err := h.window.Cancel(grant, audience); err != nil {
		restoreFail(c, err)
		return
	}
	OK(c, nil)
}

func (h *setupRestoreHandler) commit(c *gin.Context) {
	grant, audience, ok := h.binding(c, true)
	if !ok {
		return
	}
	if h.wake == nil {
		restoreFail(c, h.window.CheckCommit(c.Request.Context(), grant, audience))
		return
	}
	if err := h.window.Commit(c.Request.Context(), grant, audience, h.wake); err != nil {
		restoreFail(c, err)
		return
	}
	c.JSON(http.StatusAccepted, Response{Data: gin.H{"state": "switching"}})
}

func restoreFail(c *gin.Context, err error) {
	for _, status := range []struct {
		code  int
		known error
	}{
		{http.StatusUnauthorized, restore.ErrOperationAuth},
		{http.StatusUnauthorized, restore.ErrOIDCState},
		{http.StatusConflict, restore.ErrOIDCEntry},
		{http.StatusBadRequest, restore.ErrOIDCLogin},
		{http.StatusTooManyRequests, restore.ErrOperationRate},
		{http.StatusConflict, restore.ErrWindowBusy},
		{http.StatusConflict, restore.ErrOperationState},
		{http.StatusConflict, restore.ErrSwitchUnavailable},
		{http.StatusConflict, restore.ErrWindowUnavailable},
		{http.StatusBadRequest, config.ErrRestoreAddresses},
		{http.StatusRequestEntityTooLarge, backup.ErrArchiveLimit},
		{http.StatusRequestEntityTooLarge, backup.ErrDatabaseLimit},
		{http.StatusRequestEntityTooLarge, backup.ErrExpandedLimit},
		{http.StatusRequestTimeout, backup.ErrUploadTimeout},
	} {
		if errors.Is(err, status.known) {
			Fail(c, status.code, status.known.Error())
			return
		}
	}
	switch {
	case errors.Is(err, store.ErrSetupData):
		Fail(c, http.StatusConflict, err.Error())
	case errors.Is(err, backup.ErrInsufficientSpace):
		Fail(c, http.StatusConflict, restore.UploadErrorMessage(err))
	case errors.Is(err, restore.ErrWindowRecord):
		FailSanitized(c, http.StatusInternalServerError, restore.ErrWindowRecord.Error(), nil)
	case errors.Is(err, backup.ErrCandidateStorage):
		FailSanitized(c, http.StatusInternalServerError, backup.ErrCandidateStorage.Error(), nil)
	case errors.Is(err, backup.ErrArchiveInvalid), errors.Is(err, backup.ErrArchiveLegacy),
		errors.Is(err, backup.ErrArchiveVersion), errors.Is(err, backup.ErrMode), errors.Is(err, config.ErrMockModeRestricted),
		errors.Is(err, restore.ErrNoAdmin), errors.Is(err, restore.ErrDomain), errors.Is(err, restore.ErrUnconfigured),
		errors.Is(err, store.ErrCandidateSQLite), errors.Is(err, store.ErrCandidateSchema), errors.Is(err, store.ErrCandidateVersion),
		errors.Is(err, store.ErrCandidateLegacy), errors.Is(err, store.ErrCandidateNewer),
		errors.Is(err, store.ErrCandidateReference), errors.Is(err, store.ErrCandidateMigration):
		Fail(c, http.StatusBadRequest, restore.UploadErrorMessage(err))
	default:
		FailSanitized(c, http.StatusInternalServerError, "恢复操作未完成，请检查恢复工作区后重试", nil)
	}
}

type timedRestoreBody struct {
	io.Reader
	ctx        context.Context
	deadline   func(time.Time) error
	start      time.Time
	window     time.Time
	lastRead   time.Time
	windowSize int64
}

func restoreUploadBody(ctx context.Context, c *gin.Context) (io.Reader, func()) {
	clearWriteDeadline(c)
	control := http.NewResponseController(c.Writer)
	now := time.Now()
	body := &timedRestoreBody{Reader: c.Request.Body, ctx: ctx, deadline: control.SetReadDeadline,
		start: now, window: now, lastRead: now}
	closed := make(chan struct{})
	interrupt := context.AfterFunc(ctx, func() {
		defer close(closed)
		if err := control.SetReadDeadline(time.Now()); err != nil {
			// 无 deadline 支持的接入由请求上下文和应用字节上限结束。
		}
	})
	return body, func() {
		if !interrupt() {
			<-closed
		}
	}
}

func (r *timedRestoreBody) Read(p []byte) (int, error) {
	const minuteBytes = 60 * 64 * 1024
	now := time.Now()
	if now.Sub(r.window) >= time.Minute {
		if r.windowSize < minuteBytes {
			return 0, backup.ErrUploadTimeout
		}
		r.window, r.windowSize = now, 0
	}
	end := r.start.Add(3 * time.Hour)
	if idle := r.lastRead.Add(30 * time.Second); idle.Before(end) {
		end = idle
	}
	if slow := r.window.Add(time.Minute); r.windowSize < minuteBytes && slow.Before(end) {
		end = slow
	}
	if err := r.deadline(end); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, backup.ErrUploadTimeout
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if !now.Before(end) {
		return 0, backup.ErrUploadTimeout
	}
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.windowSize += int64(n)
		r.lastRead = time.Now()
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return n, backup.ErrUploadTimeout
	}
	return n, err
}
