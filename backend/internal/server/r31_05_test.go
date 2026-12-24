package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

func serverSystemConfigSnapshot(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.DB().Query(`SELECT key, value FROM system_config`)
	if err != nil {
		t.Fatalf("读取 system_config 失败: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatalf("扫描 system_config 失败: %v", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 system_config 失败: %v", err)
	}
	return out
}

func TestR3105AddressSaveImmediateAndClearHTTP(t *testing.T) {
	srv := newDownloadTestServer(t)
	token := regUser(t, srv, "r3105-address-admin", "r3105-address-admin@example.com", "password123")
	put := func(body map[string]any) *httptest.ResponseRecorder {
		return profileReq(t, srv, http.MethodPut, "/api/admin/settings/oidc", token, body)
	}
	get := func() map[string]any {
		w := profileReq(t, srv, http.MethodGet, "/api/admin/settings/oidc", token, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("GET OIDC 失败: %d %s", w.Code, w.Body.String())
		}
		var resp struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析 OIDC 响应失败: %v", err)
		}
		return resp.Data
	}
	w := put(map[string]any{
		"provider_type": "generic", "base_url": "https://idp.example.com", "realm": "",
		"client_id": "client", "client_secret": "secret",
		"frontend_url": "https://app.example.com", "callback_url": "",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("保存 OIDC 失败: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "need_restart") {
		t.Fatalf("保存响应不应再返回 need_restart: %s", w.Body.String())
	}
	if got := get(); got["frontend_url"] != "https://app.example.com" {
		t.Fatalf("前端地址应即时生效: %+v", got)
	}

	independent := "https://callback.example.com/api/auth/oidc/callback"
	w = put(map[string]any{
		"provider_type": "generic", "base_url": "https://idp.example.com", "realm": "",
		"client_id": "client", "client_secret": "", "callback_url": independent,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("保存独立回调失败: %d %s", w.Code, w.Body.String())
	}
	if got := get(); got["callback_url"] != independent {
		t.Fatalf("独立回调应优先保存并回显: %+v", got)
	}

	// 错误路径拒绝且不改变已存独立回调。
	w = put(map[string]any{
		"provider_type": "generic", "base_url": "https://idp.example.com", "realm": "",
		"client_id": "client", "client_secret": "", "callback_url": "https://callback.example.com/wrong",
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("错误回调路径应 400: %d %s", w.Code, w.Body.String())
	}
	if got := get(); got["callback_url"] != independent {
		t.Fatalf("拒绝后独立回调不应变化: %+v", got)
	}

	// 显式清除：空 callback_url 不修改，clear_callback_url=true 才清除并回退推导。
	w = put(map[string]any{
		"provider_type": "generic", "base_url": "https://idp.example.com", "realm": "",
		"client_id": "client", "client_secret": "", "frontend_url": "https://new.example.com",
		"callback_url": "", "clear_callback_url": true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("清除独立回调失败: %d %s", w.Code, w.Body.String())
	}
	got := get()
	if got["callback_url"] != "" || got["frontend_url"] != "https://new.example.com" {
		t.Fatalf("清除后应回退推导且前端地址即时更新: %+v", got)
	}
}

// TestR3105CallbackRouteMatchesConstant 真实注册回调路由必须与地址校验使用的常量一致。
func TestR3105CallbackRouteMatchesConstant(t *testing.T) {
	srv := newDownloadTestServer(t)
	for _, route := range srv.Engine().Routes() {
		if route.Method == http.MethodGet && route.Path == config.OidcCallbackPath {
			return
		}
	}
	t.Fatalf("未找到真实回调路由 GET %s", config.OidcCallbackPath)
}

// TestR3105AddressSaveImmediateHomeConsumer 通过管理端保存 frontend_url 后，首页下载链接消费者立即使用新地址。
func TestR3105AddressSaveImmediateHomeConsumer(t *testing.T) {
	srv := newDownloadTestServer(t)
	token := regUser(t, srv, "r3105-home-admin", "r3105-home-admin@example.com", "password123")
	seedPlatformWithVersion(t, srv, "yaml")
	w := profileReq(t, srv, http.MethodPut, "/api/admin/settings/oidc", token, map[string]any{
		"provider_type": "generic", "base_url": "https://idp.example.com", "realm": "",
		"client_id": "client", "client_secret": "secret",
		"frontend_url": "https://new-site.example.com", "callback_url": "",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("保存 frontend_url 失败: %d %s", w.Code, w.Body.String())
	}
	if _, err := srv.store.DB().Exec(`UPDATE users SET role='user' WHERE id=1`); err != nil {
		t.Fatalf("降级测试用户失败: %v", err)
	}
	resp := profileReq(t, srv, http.MethodGet, "/api/home/platforms", token, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("首页平台列表失败: %d %s", resp.Code, resp.Body.String())
	}
	var got struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析首页响应失败: %v", err)
	}
	if len(got.Data.List) != 1 {
		t.Fatalf("首页平台数量异常: %+v", got.Data.List)
	}
	downloadURL, _ := got.Data.List[0]["download_url"].(string)
	if !strings.HasPrefix(downloadURL, "https://new-site.example.com/") {
		t.Fatalf("下载链接应立即使用新 frontend_url: %q", downloadURL)
	}
}
