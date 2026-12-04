package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/config"
)

// enableTestOidc 为 ticket exchange 测试准备最小可用 OIDC 配置（不做真实网络请求）。
func enableTestOidc(t *testing.T, srv *Server) {
	t.Helper()
	ctx := context.Background()
	for k, v := range map[string]string{
		"oidc_configured":    "true",
		"oidc_provider_type": "mock",
		"oidc_params_mock":   "{}",
	} {
		if err := srv.cfg.Set(ctx, k, v); err != nil {
			t.Fatalf("写入测试配置 %s 失败: %v", k, err)
		}
	}
}

func exchangeWithTicket(srv *Server, ticket string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/auth/oidc/exchange", nil)
	req.AddCookie(&http.Cookie{Name: "oidc_login_ticket", Value: ticket})
	w := httptest.NewRecorder()
	srv.Engine().ServeHTTP(w, req)
	return w
}

// TestOidcExchangeTicketHTTP 换票成功 200 且严格一次性；过期/未知 401；清理失败按 500 暴露。
func TestOidcExchangeTicketHTTP(t *testing.T) {
	srv := newDownloadTestServer(t)
	enableTestOidc(t, srv)
	ctx := context.Background()
	validTicket, err := srv.oidcSvc.IssueLoginTicket(ctx, "session-1")
	if err != nil {
		t.Fatalf("签发有效 ticket 失败: %v", err)
	}
	w := exchangeWithTicket(srv, validTicket)
	if w.Code != http.StatusOK {
		t.Fatalf("换票应 200: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Data.Token != "session-1" {
		t.Fatalf("换票响应异常: %v %s", err, w.Body.String())
	}
	if w2 := exchangeWithTicket(srv, validTicket); w2.Code != http.StatusUnauthorized {
		t.Fatalf("二次换票应 401: %d", w2.Code)
	}

	if _, err := srv.store.DB().Exec(`INSERT INTO oidc_login_tickets (ticket, session_token, expires_at) VALUES ('t-expired','session-2',?)`, time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("插入过期 ticket 失败: %v", err)
	}
	if w := exchangeWithTicket(srv, "t-expired"); w.Code != http.StatusUnauthorized {
		t.Fatalf("过期 ticket 应 401: %d", w.Code)
	}

	failTicket, err := srv.oidcSvc.IssueLoginTicket(ctx, "session-3")
	if err != nil {
		t.Fatalf("签发删除失败 ticket 失败: %v", err)
	}
	if _, err := srv.store.DB().Exec(`
		CREATE TRIGGER fail_ticket_delete_http BEFORE DELETE ON oidc_login_tickets
		BEGIN
			SELECT RAISE(ABORT, 'fail ticket delete');
		END;`); err != nil {
		t.Fatalf("创建删除失败触发器失败: %v", err)
	}
	if w := exchangeWithTicket(srv, failTicket); w.Code != http.StatusInternalServerError {
		t.Fatalf("删除清理失败应 500 而非 401: %d %s", w.Code, w.Body.String())
	}
}

func TestOIDCBrowserPathsWithAppPrefix(t *testing.T) {
	srv := newDownloadTestServer(t)
	enableTestOidc(t, srv)
	if err := srv.cfg.Set(t.Context(), config.KeyFrontendURL, "https://restore.example.test/vpn"); err != nil {
		t.Fatal(err)
	}
	trust := mustPolicy(t, "auto")
	h := &OidcHandler{cfg: srv.cfg, oidcSvc: srv.oidcSvc, trust: trust}
	engine := gin.New()
	engine.GET(config.OidcCallbackPath, h.callback)
	engine.POST(oidcExchangePath, h.exchange)
	if err := registerStatic(engine, t.TempDir(), trust); err != nil {
		t.Fatal(err)
	}

	request := func(method, route, host, remote string, prefixes ...string) *http.Request {
		req := httptest.NewRequest(method, route, nil)
		req.Host, req.RemoteAddr = host, remote
		req.Header.Set("X-Forwarded-Proto", "https")
		for _, prefix := range prefixes {
			req.Header.Add("X-Forwarded-Prefix", prefix)
		}
		return req
	}
	for _, tc := range []struct {
		name, host, remote, redirectPrefix, base string
		header                                   []string
	}{
		{"可信前缀", "restore.example.test", "127.0.0.1:8081", "/vpn", "/vpn/", []string{"/vpn/"}},
		{"同主机独立根回调", "restore.example.test:443", "127.0.0.1:8081", "/vpn", "/", nil},
		{"独立回调主机", "other.example.test", "127.0.0.1:8081", "", "/", nil},
		{"不可信前缀", "restore.example.test", "198.51.100.2:8081", "", "/", []string{"/vpn"}},
		{"重复前缀", "restore.example.test", "127.0.0.1:8081", "", "/", []string{"/vpn", "/other"}},
		{"无效前缀", "restore.example.test", "127.0.0.1:8081", "", "/", []string{"//other.example.test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, request(http.MethodGet, config.OidcCallbackPath, tc.host, tc.remote, tc.header...))
			if w.Code != http.StatusFound || w.Header().Get("Location") != tc.redirectPrefix+"/login?oidc_error=state_mismatch" {
				t.Fatalf("OIDC 回调错误跳转: %d %s", w.Code, w.Header().Get("Location"))
			}
			w = httptest.NewRecorder()
			engine.ServeHTTP(w, request(http.MethodGet, "/login/callback", tc.host, tc.remote, tc.header...))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `<base href="`+tc.base+`">`) {
				t.Fatalf("SPA 路径前缀错误: %d %s", w.Code, w.Body.String())
			}
		})
	}

	ticket, err := srv.oidcSvc.IssueLoginTicket(t.Context(), "session-prefixed")
	if err != nil {
		t.Fatal(err)
	}
	req := request(http.MethodPost, oidcExchangePath, "restore.example.test", "127.0.0.1:8081", "/vpn")
	req.AddCookie(&http.Cookie{Name: oidcLoginTicket, Value: ticket})
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "session-prefixed") ||
		len(cookies) != 1 || cookies[0].Path != "/vpn"+oidcExchangePath || cookies[0].MaxAge >= 0 ||
		!cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("OIDC 换票或 Cookie 清理作用域错误: %d %s", w.Code, w.Body.String())
	}
}
