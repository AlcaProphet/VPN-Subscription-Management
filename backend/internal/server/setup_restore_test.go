package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
)

func TestSetupRestoreOIDCCallbackDispatch(t *testing.T) {
	srv := newTestServer(t)
	for _, query := range []string{
		"?state=restore.fixture&code=fixture-private-code",
		"?state=ordinary&state=restore.fixture&code=fixture-private-code",
	} {
		response := doReq(t, srv, http.MethodGet, "https://restore.example.org"+config.OidcCallbackPath+query)
		if response.Code != http.StatusUnauthorized || response.Header().Get("Cache-Control") != "no-store" ||
			response.Header().Get("Referrer-Policy") != "no-referrer" || strings.Contains(response.Body.String(), "fixture-private-code") {
			t.Fatalf("候选回调走错入口: %d %v %s", response.Code, response.Header(), response.Body)
		}
	}
}

func TestSetupRestoreExternalBinding(t *testing.T) {
	for _, tc := range []struct {
		mode, addr, origin, prefix, want string
	}{
		{"auto", "10.0.0.1:1234", "https://restore.example.org", "/vpn", "https://restore.example.org/vpn"},
		{"auto", "198.51.100.2:1234", "https://restore.example.org", "/vpn", ""},
		{"off", "10.0.0.1:1234", "https://restore.example.org", "/vpn", ""},
		{"auto", "10.0.0.1:1234", "https://different.example.org", "/vpn", ""},
		{"auto", "10.0.0.1:1234", "", "/vpn", ""},
		{"auto", "10.0.0.1:1234", "https://restore.example.org", "/vpn/../bad", ""},
		{"auto", "10.0.0.1:1234", "https://restore.example.org", "/vpn;bad", ""},
	} {
		h := &setupRestoreHandler{trust: mustPolicy(t, tc.mode)}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "http://internal"+restorePath+"/authorize", nil)
		c.Request.RemoteAddr = tc.addr
		c.Request.Header.Set("Origin", tc.origin)
		c.Request.Header.Set("X-Forwarded-Proto", "https")
		c.Request.Header.Set("X-Forwarded-Host", "restore.example.org:443")
		c.Request.Header.Set("X-Forwarded-Prefix", tc.prefix)
		binding, cookiePath, ok := h.externalBinding(c, true)
		if binding != tc.want || ok != (tc.want != "") || ok && cookiePath != tc.prefix+restorePath {
			t.Fatalf("入口 %q %q 得到 %q %q（%v）", tc.mode, tc.origin, binding, cookiePath, ok)
		}
	}
}

func TestSetupRestoreUploadProgressDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name          string
		run, idle     time.Duration
		progress, hit bool
	}{
		{"no progress", 31 * time.Second, 31 * time.Second, false, true},
		{"slow minute", 61 * time.Second, time.Second, false, true},
		{"full speed", 61 * time.Second, time.Second, true, false},
		{"total deadline", 3*time.Hour + time.Second, time.Second, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			reader := timedRestoreBody{Reader: strings.NewReader("x"), ctx: t.Context(),
				deadline: func(time.Time) error { return nil }, start: now.Add(-tc.run),
				window: now.Add(-tc.run), lastRead: now.Add(-tc.idle)}
			if tc.progress {
				reader.windowSize = 60 * 64 * 1024
			}
			n, err := reader.Read(make([]byte, 1))
			if tc.hit && !errors.Is(err, backup.ErrUploadTimeout) || !tc.hit && (err != nil || n != 1) {
				t.Fatalf("读取返回 %d, %v", n, err)
			}
		})
	}
}
