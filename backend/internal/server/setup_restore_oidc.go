package server

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/config"
	"vpn-sub/internal/restore"
)

const restoreOIDCCookie = "vpn_restore_oidc"

func isRestoreOIDCCallback(c *gin.Context) bool {
	if c.FullPath() != config.OidcCallbackPath {
		return false
	}
	for _, state := range c.Request.URL.Query()["state"] {
		if strings.HasPrefix(state, restore.OIDCStatePrefix) {
			return true
		}
	}
	return false
}

func (h *setupRestoreHandler) startOIDC(c *gin.Context) {
	audience, setupPath, ok := h.externalBinding(c, true)
	if !ok {
		Fail(c, http.StatusForbidden, "恢复请求须使用同源 HTTPS 入口")
		return
	}
	grant, err := c.Request.Cookie(restoreCookie)
	if err != nil {
		restoreFail(c, restore.ErrOperationAuth)
		return
	}
	start, err := h.window.StartOIDC(c.Request.Context(), grant.Value, audience)
	if err != nil {
		restoreFail(c, err)
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{Name: restoreOIDCCookie, Value: start.Browser.Value,
		Path:    strings.TrimSuffix(setupPath, restorePath) + config.OidcCallbackPath,
		Expires: start.Browser.Until, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	OK(c, gin.H{"authorization_url": start.AuthorizationURL})
}

func (h *setupRestoreHandler) completeOIDC(c *gin.Context) {
	audience, setupPath, ok := h.externalBinding(c, false)
	if !ok {
		Fail(c, http.StatusForbidden, "恢复请求须使用同源 HTTPS 入口")
		return
	}
	query := c.Request.URL.Query()
	browser, err := c.Request.Cookie(restoreOIDCCookie)
	if err != nil || len(query["state"]) != 1 {
		restoreFail(c, restore.ErrOIDCState)
		return
	}
	code := ""
	if !query.Has("error") && len(query["code"]) == 1 && len(query["iss"]) <= 1 {
		code = query.Get("code")
	}
	if err := h.window.CompleteOIDC(c.Request.Context(), audience, browser.Value, query.Get("state"), query.Get("iss"), code); err != nil {
		restoreFail(c, err)
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{Name: restoreOIDCCookie, MaxAge: -1,
		Path:   strings.TrimSuffix(setupPath, restorePath) + config.OidcCallbackPath,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	c.Redirect(http.StatusSeeOther, audience+"/setup?restore=1")
}
