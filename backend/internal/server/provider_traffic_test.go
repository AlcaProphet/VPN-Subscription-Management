package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/config"
	"vpn-sub/internal/dataclear"
	"vpn-sub/internal/emergency"
	applog "vpn-sub/internal/log"
	"vpn-sub/internal/providertraffic"
	"vpn-sub/internal/store"
	"vpn-sub/internal/user"
	"vpn-sub/migrations"
)

func newProviderTrafficTestServer(t *testing.T, level string) (*Server, *applog.RingBuffer) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(dataDir, "test.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	baseLogger := applog.New("error", "console")
	cfg := config.NewService(st, baseLogger)
	if err := cfg.Set(context.Background(), config.KeySigningKey, "test-signing-key-0123456789abcdef"); err != nil {
		t.Fatalf("写入签名密钥失败: %v", err)
	}
	if err := cfg.Set(context.Background(), config.KeyConfigured, "true"); err != nil {
		t.Fatalf("置位 Setup 状态失败: %v", err)
	}
	users := user.NewService(st, cfg, baseLogger)
	buf := applog.NewRingBuffer()
	runtime := applog.NewRuntime(level, "json", buf)
	streamSvc := applog.NewStreamService(buf, runtime.Logger)
	srv, err := New(st, cfg, users, runtime, "dev", mustPolicy(t, "off"), "0", dataDir, streamSvc)
	if err != nil {
		t.Fatalf("装配 server 失败: %v", err)
	}
	t.Cleanup(func() {
		if srv.providerTraffic != nil {
			srv.providerTraffic.Stop()
		}
		srv.mailDispatcher.Stop()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.mailResultLog.Stop(ctx)
	})
	return srv, buf
}

// newProviderTrafficTestConfig 构造仅含 system_config 的轻量配置源，供 stub 路由测试实时读取模式。
func newProviderTrafficTestConfig(t *testing.T) *config.Service {
	t.Helper()
	st, err := store.Open(t.TempDir(), "test.db")
	if err != nil {
		t.Fatalf("打开配置测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fsys := fstest.MapFS{
		"0001_config.sql": &fstest.MapFile{Data: []byte(
			`CREATE TABLE system_config (key TEXT PRIMARY KEY, value TEXT, updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP);`)},
	}
	if err := st.Migrate(context.Background(), fsys); err != nil {
		t.Fatalf("配置测试库迁移失败: %v", err)
	}
	cfg := config.NewService(st, applog.New("error", "console"))
	if err := cfg.Set(context.Background(), config.KeyConfigured, "true"); err != nil {
		t.Fatalf("置位 Setup 状态失败: %v", err)
	}
	return cfg
}

func providerTrafficRequireStatus(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("状态码 = %d，期望 %d: %s", w.Code, want, w.Body.String())
	}
}

func assertProviderTrafficNoStore(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q，期望 no-store", got)
	}
}

type providerTrafficBeforeRead struct {
	io.Reader
	before func()
}

func (r *providerTrafficBeforeRead) Read(p []byte) (int, error) {
	if r.before != nil {
		r.before()
		r.before = nil
	}
	return r.Reader.Read(p)
}

func TestProviderTrafficWriteRechecksMode(t *testing.T) {
	for _, lateState := range []string{"advanced", "setup"} {
		for _, operation := range []string{"total", "binding", "unbind"} {
			t.Run(lateState+"/"+operation, func(t *testing.T) {
				srv, _ := newProviderTrafficTestServer(t, "error")
				token := regUser(t, srv, "pt-mode-admin", "pt-mode-admin@example.com", "password123")
				ctx := context.Background()
				host := createProviderTrafficHost(t, srv, token, "synthetic-initial", "1001")
				revision := host.Revision
				traffic := providertraffic.NewService(srv.store, srv.cfg, srv.log)
				before, err := traffic.GetSettings(ctx)
				if err != nil {
					t.Fatal(err)
				}
				path := providerTrafficV2TestPath
				method := http.MethodPut
				fields := map[string]any{"enabled": true, "home_enabled": true, "interval_minutes": 15}
				switch operation {
				case "binding":
					path += "/hosts/kiwivm/" + host.ID
					fields = map[string]any{
						"enabled": true, "instance_id": "1002", "revision": revision, "name": host.Name,
						"half_remaining": false, "credential": "synthetic-replacement",
					}
				case "unbind":
					path += "/hosts/kiwivm/" + host.ID
					method = http.MethodDelete
					fields = map[string]any{"revision": revision}
				}
				payload, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				body := &providerTrafficBeforeRead{
					Reader: bytes.NewReader(payload),
					before: func() {
						if lateState == "advanced" {
							w := profileReq(t, srv, http.MethodPut, "/api/admin/settings/advanced", token, map[string]any{
								"advanced_mode": true, "collect_interval_minutes": 1,
							})
							providerTrafficRequireStatus(t, w, http.StatusOK)
						} else if err := srv.cfg.Set(ctx, config.KeyConfigured, "false"); err != nil {
							t.Fatal(err)
						}
					},
				}
				req := httptest.NewRequest(method, path, body)
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				srv.Engine().ServeHTTP(w, req)
				after, err := traffic.GetSettings(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(before, after) {
					t.Errorf("禁止写入时设置已改变: before=%+v after=%+v", before, after)
				}
				providerTrafficRequireStatus(t, w, http.StatusForbidden)
				assertProviderTrafficNoStore(t, w)
			})
		}
	}
}

// TestProviderTrafficRunLifecycle 覆盖正常服务先启动采集器、退出停止及监听失败停止。
func TestProviderTrafficRunLifecycle(t *testing.T) {
	t.Run("starts before serving and stops on cancel", func(t *testing.T) {
		srv, _ := newProviderTrafficTestServer(t, "error")
		adminToken := regUser(t, srv, "pt-life-admin", "pt-life-admin@example.com", "password123")
		addr := freeProviderTrafficLoopbackAddr(t)
		srv.httpSrv.Addr = addr

		ctx, cancel := context.WithCancel(context.Background())
		runErr := make(chan error, 1)
		go func() { runErr <- srv.Run(ctx) }()

		waitForProviderTrafficHealth(t, "http://"+addr+"/health")
		// 采集器已启动（总开关关闭 -> 409 未启用，而不是未启动的 500）。
		w := profileReq(t, srv, http.MethodPost, providerTrafficV2TestPath+"/hosts/kiwivm/unused/refresh", adminToken,
			map[string]string{"revision": "unused-revision"})
		providerTrafficRequireStatus(t, w, http.StatusConflict)

		cancel()
		select {
		case err := <-runErr:
			if err != nil {
				t.Fatalf("正常退出返回错误: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("等待正常退出超时")
		}
		if err := srv.providerTraffic.Start(context.Background()); !errors.Is(err, providertraffic.ErrCollectorStopped) {
			t.Fatalf("退出后采集器未停止: %v", err)
		}
	})

	t.Run("listen failure stops collector", func(t *testing.T) {
		srv, _ := newProviderTrafficTestServer(t, "error")
		srv.httpSrv.Addr = ":-1"
		if err := srv.Run(context.Background()); err == nil {
			t.Fatal("非法监听地址应返回错误")
		}
		if err := srv.providerTraffic.Start(context.Background()); !errors.Is(err, providertraffic.ErrCollectorStopped) {
			t.Fatalf("监听失败后采集器未停止: %v", err)
		}
	})
}

func freeProviderTrafficLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("分配回环端口失败: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("释放回环端口失败: %v", err)
	}
	return addr
}

func waitForProviderTrafficHealth(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待健康检查超时: %s", url)
}

const providerTrafficV2TestPath = providerTrafficAdminPath + "/v2"

func trafficResponse[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	providerTrafficRequireStatus(t, w, status)
	assertProviderTrafficNoStore(t, w)
	var resp struct {
		Code int `json:"code"`
		Data T   `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Code != 0 {
		t.Fatalf("无效的成功响应: %s (%v)", w.Body.String(), err)
	}
	return resp.Data
}

func readTrafficSettings(t *testing.T, srv *Server, token string) providerTrafficSettingsView {
	t.Helper()
	w := profileReq(t, srv, http.MethodGet, providerTrafficAdminPath, token, nil)
	return trafficResponse[providerTrafficSettingsView](t, w, http.StatusOK)
}

func readTrafficHome(t *testing.T, srv *Server, token string) providerTrafficHomeView {
	t.Helper()
	w := profileReq(t, srv, http.MethodGet, providerTrafficHomePath, token, nil)
	return trafficResponse[providerTrafficHomeView](t, w, http.StatusOK)
}

func createProviderTrafficHost(t *testing.T, srv *Server, token, credential, instanceID string) providerTrafficHostView {
	t.Helper()
	w := profileReq(t, srv, http.MethodPost, providerTrafficV2TestPath+"/hosts/kiwivm", token, map[string]any{
		"name": "KiwiVM 主机", "instance_id": instanceID, "half_remaining": true, "enabled": true, "credential": credential,
	})
	settings := trafficResponse[providerTrafficSettingsView](t, w, http.StatusOK)
	for _, host := range settings.Hosts {
		if host.InstanceID == instanceID {
			if host.Enabled || !host.CredentialConfigured || host.Revision == "" || host.Status != "waiting" {
				t.Fatalf("新主机状态异常: %+v", host)
			}
			return host
		}
	}
	t.Fatalf("响应缺少新主机 %s: %+v", instanceID, settings)
	return providerTrafficHostView{}
}

func updateTrafficHost(t *testing.T, srv *Server, token string, host providerTrafficHostView, fields map[string]any) providerTrafficHostView {
	t.Helper()
	body := map[string]any{
		"name": host.Name, "instance_id": host.InstanceID, "enabled": host.Enabled,
		"half_remaining": host.HalfRemaining, "revision": host.Revision,
	}
	for key, value := range fields {
		body[key] = value
	}
	path := providerTrafficV2TestPath + "/hosts/" + host.Provider + "/" + host.ID
	w := profileReq(t, srv, http.MethodPut, path, token, body)
	settings := trafficResponse[providerTrafficSettingsView](t, w, http.StatusOK)
	for _, current := range settings.Hosts {
		if current.ID == host.ID {
			return current
		}
	}
	t.Fatalf("响应缺少已修改主机 %s", host.ID)
	return providerTrafficHostView{}
}

func setTrafficSite(t *testing.T, srv *Server, token string, enabled, home bool, minutes int) providerTrafficSettingsView {
	t.Helper()
	w := profileReq(t, srv, http.MethodPut, providerTrafficV2TestPath, token, map[string]any{
		"enabled": enabled, "home_enabled": home, "interval_minutes": minutes,
	})
	settings := trafficResponse[providerTrafficSettingsView](t, w, http.StatusOK)
	if settings.Enabled != enabled || settings.HomeEnabled != home || settings.IntervalMinutes != minutes {
		t.Fatalf("站点设置回读错误: %+v", settings)
	}
	return settings
}

func registerTrafficMember(t *testing.T, srv *Server) string {
	t.Helper()
	if err := srv.cfg.Set(context.Background(), config.KeyAllowSelfreg, "true"); err != nil {
		t.Fatal(err)
	}
	return regUser(t, srv, "pt-member", "pt-member@example.com", "password123")
}

func checkTrafficResponse(t *testing.T, w *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	providerTrafficRequireStatus(t, w, status)
	assertProviderTrafficNoStore(t, w)
	if message != "" && !strings.Contains(w.Body.String(), message) {
		t.Fatalf("响应缺少预期提示 %q: %s", message, w.Body.String())
	}
}

// TestProviderTrafficLegacyWritesAreInert 使用已开启的迁移式配置逐条检查旧写入口。
func TestProviderTrafficLegacyWritesAreInert(t *testing.T) {
	var outbound atomic.Int32
	interceptProviderTrafficHTTP(t, func(req *http.Request) (*http.Response, error) {
		outbound.Add(1)
		return nil, errors.New("旧写入口尝试出站")
	})
	srv, _ := newProviderTrafficTestServer(t, "error")
	admin := regUser(t, srv, "pt-admin", "pt-admin@example.com", "password123")
	member := registerTrafficMember(t, srv)
	ctx := context.Background()
	if err := srv.providerTraffic.Start(ctx); err != nil {
		t.Fatal(err)
	}
	svc := providertraffic.NewService(srv.store, srv.cfg, srv.log)
	for _, provider := range []providertraffic.Provider{providertraffic.ProviderKiwiVM, providertraffic.ProviderVPS} {
		if _, err := svc.SaveBinding(ctx, providertraffic.SaveBindingInput{
			Provider: provider, Enabled: true, InstanceID: "1001",
			Credential: providertraffic.CredentialInput{Value: "synthetic-" + string(provider)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.SaveSiteSettings(ctx, true, true, 15); err != nil {
		t.Fatal(err)
	}
	before, err := svc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		method, suffix string
		body           map[string]any
	}{
		{http.MethodPut, "", map[string]any{"enabled": false}},
		{http.MethodPut, "/kiwivm", map[string]any{"enabled": false, "instance_id": "1001", "revision": before.Hosts[0].EditRevision}},
		{http.MethodDelete, "/kiwivm", map[string]any{"revision": before.Hosts[0].EditRevision}},
		{http.MethodPost, "/kiwivm/refresh", map[string]any{"revision": before.Hosts[0].EditRevision}},
		{http.MethodPost, "/hosts/kiwivm", map[string]any{"name": "新主机", "enabled": true, "instance_id": "1002", "half_remaining": false, "revision": nil, "credential": "synthetic-new"}},
		{http.MethodPut, "/hosts/kiwivm/kiwivm", map[string]any{"name": "新主机名", "enabled": true, "instance_id": "1001", "half_remaining": false, "revision": before.Hosts[0].EditRevision}},
		{http.MethodDelete, "/hosts/kiwivm/kiwivm", map[string]any{"revision": before.Hosts[0].EditRevision}},
		{http.MethodPost, "/hosts/kiwivm/kiwivm/refresh", map[string]any{"revision": before.Hosts[0].EditRevision}},
		{http.MethodPut, "/accounts/vps", map[string]any{"revision": before.VPSRevision, "credential": "synthetic-replacement"}},
		{http.MethodDelete, "/accounts/vps", map[string]any{"revision": before.VPSRevision}},
	}
	for _, tc := range tests {
		t.Run(tc.method+tc.suffix, func(t *testing.T) {
			path := providerTrafficAdminPath + tc.suffix
			checkTrafficResponse(t, profileReq(t, srv, tc.method, path, "", tc.body), http.StatusUnauthorized, "")
			checkTrafficResponse(t, profileReq(t, srv, tc.method, path, member, tc.body), http.StatusForbidden, "")
			checkTrafficResponse(t, profileReq(t, srv, tc.method, path, admin, tc.body), http.StatusConflict, "请刷新页面后重试")
			stale := maps.Clone(tc.body)
			stale["revision"] = "stale-revision"
			checkTrafficResponse(t, profileReq(t, srv, tc.method, path, admin, stale),
				http.StatusConflict, "请刷新页面后重试")
			after, err := svc.GetSettings(ctx)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("旧入口有写入副作用: %+v (%v)", after, err)
			}
		})
	}
	if outbound.Load() != 0 {
		t.Fatalf("旧入口触发了 %d 次上游请求", outbound.Load())
	}
	readLegacyResult := func() *providerTrafficAdminResultView {
		return readTrafficSettings(t, srv, admin).Providers[0].Result
	}
	if result := readLegacyResult(); result != nil {
		t.Fatalf("等待首采时兼容 result 应为空: %+v", result)
	}
	sampledAt := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	if err := svc.SaveLatestSnapshot(ctx, "kiwivm", before.Hosts[0].Revision, sampledAt,
		&providertraffic.TrafficSample{Remaining: 0, Unit: providertraffic.UnitGiB}, ""); err != nil {
		t.Fatal(err)
	}
	if result := readLegacyResult(); result == nil || result.Status != "ok" || result.Remaining == nil ||
		*result.Remaining != 0 || result.SampledAt != sampledAt.Format(time.RFC3339) {
		t.Fatalf("兼容 result 未保留成功零值: %+v", result)
	}
	if err := svc.SaveLatestSnapshot(ctx, "kiwivm", before.Hosts[0].Revision, sampledAt.Add(time.Minute),
		nil, providertraffic.UpstreamUnavailable); err != nil {
		t.Fatal(err)
	}
	if result := readLegacyResult(); result == nil || result.Status != "error" || result.Message == "" ||
		result.Hint == "" || result.Remaining != nil || result.SampledAt != "" {
		t.Fatalf("兼容 result 的失败字段异常: %+v", result)
	}
}

func TestProviderTrafficFormalPermissionsAndLimits(t *testing.T) {
	srv, _ := newProviderTrafficTestServer(t, "error")
	admin := regUser(t, srv, "pt-admin", "pt-admin@example.com", "password123")
	member := registerTrafficMember(t, srv)
	ctx := context.Background()
	if err := srv.cfg.Set(ctx, "http_max_body_mb", "1"); err != nil {
		t.Fatal(err)
	}
	routes := []struct{ method, suffix string }{
		{http.MethodPut, ""},
		{http.MethodPost, "/hosts/kiwivm"},
		{http.MethodPut, "/hosts/kiwivm/host"},
		{http.MethodDelete, "/hosts/kiwivm/host"},
		{http.MethodPost, "/hosts/kiwivm/host/refresh"},
		{http.MethodGet, "/hosts/kiwivm/host/refresh/task?revision=stale-revision"},
		{http.MethodPost, "/accounts/vps"},
		{http.MethodPut, "/accounts/vps/account"},
		{http.MethodDelete, "/accounts/vps/account"},
	}
	for _, route := range routes {
		t.Run(route.method+route.suffix, func(t *testing.T) {
			path := providerTrafficV2TestPath + route.suffix
			checkTrafficResponse(t, profileReq(t, srv, route.method, path, "", nil), http.StatusUnauthorized, "")
			checkTrafficResponse(t, profileReq(t, srv, route.method, path, member, nil), http.StatusForbidden, "")
			large := map[string]string{"padding": strings.Repeat("x", 1<<20)}
			checkTrafficResponse(t, profileReq(t, srv, route.method, path, admin, large), http.StatusRequestEntityTooLarge, "")
		})
	}
	checkTrafficResponse(t, profileReq(t, srv, http.MethodGet, providerTrafficHomePath, "", nil), http.StatusUnauthorized, "")
	checkTrafficResponse(t, profileReq(t, srv, http.MethodGet, providerTrafficAdminPath, member, nil), http.StatusForbidden, "")
	host := createProviderTrafficHost(t, srv, admin, "synthetic-mode-key", "1901")
	setTrafficSite(t, srv, admin, false, true, 15)
	updateTrafficHost(t, srv, admin, host, map[string]any{"enabled": true})
	if home := readTrafficHome(t, srv, member); len(home.Usage) != 1 || !home.Usage[0].Paused || home.Total != 0 {
		t.Fatalf("基础模式首页投影异常: %+v", home)
	}

	for _, mode := range []struct{ key, unavailable, available string }{
		{config.KeyAdvancedMode, "true", "false"},
		{config.KeyConfigured, "false", "true"},
	} {
		t.Run(mode.key, func(t *testing.T) {
			if err := srv.cfg.Set(ctx, mode.key, mode.unavailable); err != nil {
				t.Fatal(err)
			}
			for _, route := range routes {
				w := profileReq(t, srv, route.method, providerTrafficV2TestPath+route.suffix, admin, nil)
				checkTrafficResponse(t, w, http.StatusForbidden, "当前模式不可用")
			}
			home := readTrafficHome(t, srv, member)
			if home.List == nil || home.Usage == nil || len(home.List) != 0 || len(home.Usage) != 0 || home.Total != 0 {
				t.Fatalf("当前模式应返回兼容及正式空列表: %+v", home)
			}
			settings := readTrafficSettings(t, srv, admin)
			if settings.Available || settings.Providers == nil || settings.Hosts == nil || settings.Accounts == nil ||
				len(settings.Providers)+len(settings.Hosts)+len(settings.Accounts)+len(settings.Catalog) != 0 {
				t.Fatalf("当前模式应返回不可用结构: %+v", settings)
			}
			if err := srv.cfg.Set(ctx, mode.key, mode.available); err != nil {
				t.Fatal(err)
			}
		})
	}
	if _, err := srv.store.DB().Exec("UPDATE users SET role = 'admin' WHERE email = 'pt-member@example.com'"); err != nil {
		t.Fatal(err)
	}
	readTrafficSettings(t, srv, member)
	if _, err := srv.store.DB().Exec("UPDATE users SET status = 'disabled' WHERE email = 'pt-member@example.com'"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{providerTrafficHomePath, providerTrafficAdminPath, providerTrafficV2TestPath + routes[5].suffix} {
		checkTrafficResponse(t, profileReq(t, srv, http.MethodGet, path, member, nil), http.StatusUnauthorized, "")
	}
}

func TestProviderTrafficEmergencyNoStore(t *testing.T) {
	lg := applog.New("error", "console")
	dir := t.TempDir()
	cfg := config.NewService(nil, lg)
	clearSvc := dataclear.NewService(nil, dir, lg)
	em := emergency.NewService(emergency.TriggerDBCorrupt, false, nil, cfg, clearSvc, dir, "test.db", lg)
	srv, err := NewEmergency(nil, cfg, em, lg, "prod", mustPolicy(t, "off"), "0", dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		providerTrafficHomePath, providerTrafficAdminPath, providerTrafficV2TestPath + "/hosts/kiwivm/host/refresh/task",
	} {
		checkTrafficResponse(t, profileReq(t, srv, http.MethodGet, path, "", nil), http.StatusServiceUnavailable, "应急恢复模式")
	}
	for _, path := range []string{providerTrafficAdminPath, providerTrafficV2TestPath} {
		checkTrafficResponse(t, profileReq(t, srv, http.MethodPut, path, "", nil), http.StatusServiceUnavailable, "应急恢复模式")
	}
}

func TestProviderTrafficFormalAccountsAndHosts(t *testing.T) {
	srv, buf := newProviderTrafficTestServer(t, "debug")
	admin := regUser(t, srv, "pt-admin", "pt-admin@example.com", "password123")
	ctx := context.Background()
	settings := readTrafficSettings(t, srv, admin)
	if !settings.Available || settings.IntervalMinutes != 15 || settings.MinInterval != 5 || settings.MaxInterval != 1440 ||
		settings.Enabled || settings.HomeEnabled || len(settings.Providers) != 2 || settings.Providers[0].Provider != "kiwivm" ||
		settings.Providers[1].Provider != "vps" || settings.Providers[0].InstanceID != nil || len(settings.Catalog) != 2 ||
		settings.Catalog[0].ID != providertraffic.ProviderKiwiVM || !settings.Catalog[0].Metrics.Used ||
		settings.Catalog[1].CredentialScope != providertraffic.CredentialAccount || settings.Catalog[1].Metrics.Used {
		t.Fatalf("默认设置或平台目录异常: %+v", settings)
	}

	const legacySecret = "synthetic-original-vps-secret"
	const firstSecret = "synthetic-new-vps-secret"
	const secondSecret = "synthetic-replacement-vps-secret"
	accountPath := providerTrafficV2TestPath + "/accounts/vps"
	hostPath := providerTrafficV2TestPath + "/hosts/vps"
	createAccount := func(name, instance, credential string) *httptest.ResponseRecorder {
		return profileReq(t, srv, http.MethodPost, accountPath, admin, map[string]any{
			"name": name, "credential": credential,
			"host": map[string]any{"name": "V.PS 主机", "instance_id": instance, "half_remaining": false, "enabled": true},
		})
	}
	accountResult := createAccount("正式账号", "2001", firstSecret)
	settings = trafficResponse[providerTrafficSettingsView](t, accountResult, http.StatusOK)
	if len(settings.Accounts) != 1 || len(settings.Hosts) != 1 || settings.Hosts[0].Enabled ||
		settings.Accounts[0].ID != settings.Hosts[0].AccountID || settings.VPSAccount.Configured || settings.VPSAccount.Revision != "" {
		t.Fatalf("新账号或旧单账号投影异常: %+v", settings)
	}
	account, first := settings.Accounts[0], settings.Hosts[0]
	checkTrafficResponse(t, createAccount("重复实例", "2001", "synthetic-rollback"), http.StatusConflict, "该实例已添加")
	checkTrafficResponse(t, createAccount("重复令牌", "2002", firstSecret), http.StatusConflict, "使用已有")
	if got := readTrafficSettings(t, srv, admin); !reflect.DeepEqual(got, settings) {
		t.Fatalf("冲突请求有落库副作用: %+v", got)
	}

	traffic := providertraffic.NewService(srv.store, srv.cfg, srv.log)
	if _, err := traffic.SaveBinding(ctx, providertraffic.SaveBindingInput{
		Provider: providertraffic.ProviderVPS, InstanceID: "2003", Enabled: true,
		Credential: providertraffic.CredentialInput{Value: legacySecret},
	}); err != nil {
		t.Fatal(err)
	}
	settings = readTrafficSettings(t, srv, admin)
	if !settings.VPSAccount.Configured || settings.VPSAccount.Revision == account.Revision ||
		len(settings.Accounts) != 2 || settings.Providers[1].InstanceID == nil || *settings.Providers[1].InstanceID != "2003" {
		t.Fatalf("旧单账号字段未限定在迁移账号: %+v", settings)
	}

	w := profileReq(t, srv, http.MethodPost, hostPath, admin, map[string]any{
		"name": "复用账号", "instance_id": "2004", "half_remaining": true, "account_id": account.ID,
	})
	settings = trafficResponse[providerTrafficSettingsView](t, w, http.StatusOK)
	second := settings.Hosts[len(settings.Hosts)-1]
	if second.Enabled || second.AccountID != account.ID || second.InstanceID != "2004" {
		t.Fatalf("复用账号创建的主机状态异常: %+v", second)
	}
	move := updateTrafficHost(t, srv, admin, second, map[string]any{"account_id": settings.Accounts[1].ID})
	if move.AccountID != settings.Accounts[1].ID || move.Revision == second.Revision {
		t.Fatalf("换绑账号没有更新主机修订: %+v", move)
	}
	w = profileReq(t, srv, http.MethodDelete, accountPath+"/"+account.ID, admin, map[string]string{"revision": account.Revision})
	checkTrafficResponse(t, w, http.StatusConflict, "请先解除")
	w = profileReq(t, srv, http.MethodPut, accountPath+"/"+account.ID, admin, map[string]string{
		"revision": account.Revision, "name": "改名后的账号", "credential": secondSecret,
	})
	settings = trafficResponse[providerTrafficSettingsView](t, w, http.StatusOK)
	current := settings.Accounts[0]
	if current.Name != "改名后的账号" || current.Revision == account.Revision || current.ID != account.ID ||
		settings.Hosts[0].Revision == first.Revision || settings.Hosts[len(settings.Hosts)-1].Revision != move.Revision {
		t.Fatalf("账号换证修订未限定于目标主机: %+v", settings)
	}
	w = profileReq(t, srv, http.MethodDelete, hostPath+"/"+first.ID, admin, map[string]string{"revision": first.Revision})
	checkTrafficResponse(t, w, http.StatusConflict, "绑定修订冲突")
	w = profileReq(t, srv, http.MethodDelete, hostPath+"/"+first.ID, admin, map[string]string{"revision": settings.Hosts[0].Revision})
	trafficResponse[providerTrafficSettingsView](t, w, http.StatusOK)
	w = profileReq(t, srv, http.MethodDelete, accountPath+"/"+account.ID, admin, map[string]string{"revision": current.Revision})
	settings = trafficResponse[providerTrafficSettingsView](t, w, http.StatusOK)
	if len(settings.Accounts) != 1 || settings.Accounts[0].ID == account.ID {
		t.Fatalf("解除最后一台主机后未删除账号: %+v", settings)
	}

	var ciphertext string
	if err := srv.store.DB().QueryRow("SELECT credential_ciphertext FROM provider_traffic_accounts").Scan(&ciphertext); err != nil || ciphertext == "" {
		t.Fatalf("未读到已保存的合成凭据密文: %v", err)
	}
	for _, secret := range []string{firstSecret, secondSecret, legacySecret, ciphertext} {
		for _, body := range []string{accountResult.Body.String(), w.Body.String(), profileReq(t, srv, http.MethodGet, providerTrafficAdminPath, admin, nil).Body.String()} {
			if strings.Contains(body, secret) {
				t.Fatal("管理响应泄露凭据")
			}
		}
		for _, entry := range buf.History() {
			if strings.Contains(entry.Message+entry.Attrs, secret) {
				t.Fatal("调试日志泄露凭据")
			}
		}
	}
}

type providerTrafficRoundTripper func(*http.Request) (*http.Response, error)

func (fn providerTrafficRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func interceptProviderTrafficHTTP(t *testing.T, fn providerTrafficRoundTripper) {
	t.Helper()
	original := http.DefaultTransport
	http.DefaultTransport = fn
	t.Cleanup(func() { http.DefaultTransport = original })
}

type providerTrafficUpstreamReply struct {
	status int
	body   string
}

func TestProviderTrafficTasksAndHomeSnapshots(t *testing.T) {
	replies := make(chan chan providerTrafficUpstreamReply, 4)
	interceptProviderTrafficHTTP(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.64clouds.com" || req.Method != http.MethodPost {
			return nil, errors.New("意外出站目标")
		}
		reply := make(chan providerTrafficUpstreamReply, 1)
		select {
		case replies <- reply:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		select {
		case msg := <-reply:
			return &http.Response{StatusCode: msg.status, Body: io.NopCloser(strings.NewReader(msg.body)), Header: make(http.Header)}, nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	srv, buf := newProviderTrafficTestServer(t, "debug")
	admin := regUser(t, srv, "pt-admin", "pt-admin@example.com", "password123")
	member := registerTrafficMember(t, srv)
	if err := srv.providerTraffic.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	const secret = "synthetic-task-credential"
	const upstreamError = "synthetic-original-upstream-error"
	const instanceID = "902107"
	homeBefore := readTrafficHome(t, srv, member)
	if homeBefore.List == nil || homeBefore.Usage == nil || homeBefore.Total != 0 || len(homeBefore.Usage) != 0 {
		t.Fatalf("默认首页异常: %+v", homeBefore)
	}
	setTrafficSite(t, srv, admin, true, true, 15)
	host := createProviderTrafficHost(t, srv, admin, secret, instanceID)
	select {
	case <-replies:
		t.Fatal("保存停用主机触发了出站请求")
	default:
	}
	host = updateTrafficHost(t, srv, admin, host, map[string]any{"enabled": true})
	nextUpstream := func() chan providerTrafficUpstreamReply {
		t.Helper()
		select {
		case reply := <-replies:
			return reply
		case <-time.After(3 * time.Second):
			t.Fatal("等待合成上游请求超时")
			return nil
		}
	}
	first := nextUpstream()
	home := readTrafficHome(t, srv, member)
	if len(home.List) != 1 || home.Total != 1 || home.List[0].Status != "waiting" ||
		home.List[0].Remaining != nil || home.List[0].SampledAt != "" ||
		len(home.Usage) != 1 || home.Usage[0].LatestSuccess != nil || home.Usage[0].ProviderLabel != "Bandwagon" {
		t.Fatalf("首次采集中的首页兼容字段异常: %+v", home)
	}
	refreshPath := providerTrafficV2TestPath + "/hosts/kiwivm/" + host.ID + "/refresh"
	submit := func(revision string) providerTrafficTaskView {
		t.Helper()
		w := profileReq(t, srv, http.MethodPost, refreshPath, admin, map[string]string{"revision": revision})
		task := trafficResponse[providerTrafficTaskView](t, w, http.StatusAccepted)
		if task.ID == "" || task.HostID != host.ID || task.Revision != revision ||
			(task.Status != providertraffic.TaskQueued && task.Status != providertraffic.TaskRunning) || task.Result != nil {
			t.Fatalf("任务受理响应异常: %+v", task)
		}
		return task
	}
	w := profileReq(t, srv, http.MethodPost, refreshPath, admin, map[string]string{"revision": "stale-revision"})
	checkTrafficResponse(t, w, http.StatusConflict, "绑定修订冲突")
	w = profileReq(t, srv, http.MethodPost, refreshPath, admin, map[string]string{"revision": host.Revision, "extra": "extra"})
	checkTrafficResponse(t, w, http.StatusBadRequest, "")
	queued := submit(host.Revision)
	duplicate := submit(host.Revision)
	if queued.Status != providertraffic.TaskQueued || duplicate.ID != queued.ID {
		t.Fatalf("在途首采后排队或重复点击去重失败: %+v %+v", queued, duplicate)
	}
	readTask := func(task providerTrafficTaskView, want providertraffic.CollectionTaskStatus) providerTrafficTaskView {
		t.Helper()
		path := refreshPath + "/" + task.ID + "?revision=" + task.Revision
		deadline := time.Now().Add(3 * time.Second)
		for {
			w := profileReq(t, srv, http.MethodGet, path, admin, nil)
			got := trafficResponse[providerTrafficTaskView](t, w, http.StatusOK)
			if got.Status == want {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("任务未进入 %s: %+v", want, got)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	readTask(queued, providertraffic.TaskQueued)
	for _, path := range []string{
		refreshPath + "/" + queued.ID + "?revision=stale-revision",
		strings.Replace(refreshPath, "/kiwivm/", "/vps/", 1) + "/" + queued.ID + "?revision=" + queued.Revision,
		strings.Replace(refreshPath, "/kiwivm/", "/unknown/", 1) + "/" + queued.ID + "?revision=" + queued.Revision,
		strings.Replace(refreshPath, host.ID, "other-host", 1) + "/" + queued.ID + "?revision=" + queued.Revision,
		refreshPath + "/other-task?revision=" + queued.Revision,
	} {
		checkTrafficResponse(t, profileReq(t, srv, http.MethodGet, path, admin, nil), http.StatusNotFound, "未找到该采集任务")
	}
	checkTrafficResponse(t, profileReq(t, srv, http.MethodGet, refreshPath+"/"+queued.ID, admin, nil), http.StatusBadRequest, "参数校验失败")
	first <- providerTrafficUpstreamReply{http.StatusOK, `{"error":0,"plan_monthly_data":4294967296,"data_counter":0,"monthly_data_multiplier":1}`}
	second := nextUpstream()
	readTask(queued, providertraffic.TaskRunning)
	home = readTrafficHome(t, srv, member)
	if len(home.List) != 1 || home.List[0].Status != "ok" || home.List[0].Remaining == nil || *home.List[0].Remaining != 2 ||
		len(home.Usage) != 1 || !home.Usage[0].HalfRemaining {
		t.Fatalf("成功首页投影或折半数值异常: %+v", home)
	}
	firstValue := home.Usage[0].LatestSuccess
	if firstValue == nil || firstValue.Remaining != 2 || firstValue.Used == nil || *firstValue.Used != 0 ||
		firstValue.Total == nil || *firstValue.Total != 4 || firstValue.Unit != "GiB" || firstValue.SampledAt == "" ||
		firstValue.SampledAt != home.List[0].SampledAt {
		t.Fatalf("正式首页没有保留完整采集数值和时间: %+v", firstValue)
	}

	second <- providerTrafficUpstreamReply{http.StatusUnauthorized, upstreamError}
	failed := readTask(queued, providertraffic.TaskFailed)
	if failed.Result == nil || failed.Result.Status != "error" || failed.Result.Hint == "" ||
		failed.Result.Remaining != nil || failed.LatestSuccess != nil {
		t.Fatalf("上游拒绝凭据未投影为安全的任务失败: %+v", failed)
	}
	rawHome := profileReq(t, srv, http.MethodGet, providerTrafficHomePath, member, nil)
	home = trafficResponse[providerTrafficHomeView](t, rawHome, http.StatusOK)
	if len(home.List) != 1 || home.List[0].Status != "error" || home.List[0].Message != "服务商凭据被拒绝" ||
		home.List[0].Remaining != nil || home.List[0].SampledAt != "" || home.List[0].Unit != "" ||
		home.Usage[0].Status != "error" || !reflect.DeepEqual(home.Usage[0].LatestSuccess, firstValue) {
		t.Fatalf("失败时旧字段及最近成功值异常: %+v", home)
	}
	adminHost := readTrafficSettings(t, srv, admin).Hosts[0]
	if adminHost.ErrorCategory != providertraffic.UpstreamCredentialRejected || adminHost.AttemptedAt == "" ||
		adminHost.Result == nil || adminHost.Result.Hint == "" || !reflect.DeepEqual(adminHost.LatestSuccess, firstValue) {
		t.Fatalf("管理员快照未包含安全诊断或最近成功值: %+v", adminHost)
	}
	for _, field := range []string{`"hint"`, `"error_category"`, `"attempted_at"`, `"account_id"`, `"instance_id"`, `"credential_configured"`, `"revision"`, instanceID, host.Revision} {
		if strings.Contains(rawHome.Body.String(), field) {
			t.Fatalf("成员首页暴露管理员字段: %q", field)
		}
	}
	setTrafficSite(t, srv, admin, true, false, 15)
	if hidden := readTrafficHome(t, srv, member); hidden.Total != 0 || len(hidden.List) != 0 || len(hidden.Usage) != 0 {
		t.Fatalf("采集开启时关闭首页展示应清空两种投影: %+v", hidden)
	}
	setTrafficSite(t, srv, admin, true, true, 15)

	// HTTP 请求取消后已受理的后台采集继续提交。
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, refreshPath, strings.NewReader(`{"revision":"`+host.Revision+`"}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+admin)
	w = httptest.NewRecorder()
	srv.Engine().ServeHTTP(w, req)
	cancel()
	succeeded := trafficResponse[providerTrafficTaskView](t, w, http.StatusAccepted)
	third := nextUpstream()
	third <- providerTrafficUpstreamReply{http.StatusOK, `{"error":0,"plan_monthly_data":4294967296,"data_counter":4294967296,"monthly_data_multiplier":1}`}
	complete := readTask(succeeded, providertraffic.TaskSucceeded)
	if complete.Result == nil || complete.Result.Remaining == nil || *complete.Result.Remaining != 0 ||
		complete.LatestSuccess == nil || complete.LatestSuccess.Used == nil || *complete.LatestSuccess.Used != 4 ||
		complete.LatestSuccess.Remaining != 0 {
		t.Fatalf("终态缺少已提交的零值或完整指标: %+v", complete)
	}
	home = readTrafficHome(t, srv, member)
	if !reflect.DeepEqual(home.Usage[0].LatestSuccess, complete.LatestSuccess) {
		t.Fatalf("任务终态发布前应已提交首页快照: %+v", home)
	}

	oldRevision := host.Revision
	discarded := submit(oldRevision)
	fourth := nextUpstream()
	host = updateTrafficHost(t, srv, admin, host, map[string]any{"name": "改名后的主机"})
	fourth <- providerTrafficUpstreamReply{http.StatusOK, `{"error":0,"plan_monthly_data":4294967296,"data_counter":0,"monthly_data_multiplier":1}`}
	late := readTask(discarded, providertraffic.TaskDiscarded)
	if late.Result != nil || late.LatestSuccess != nil || late.Revision != oldRevision || host.Revision == oldRevision {
		t.Fatalf("迟到任务的修订关联或结果丢弃异常: %+v", late)
	}
	w = profileReq(t, srv, http.MethodGet, refreshPath+"/"+discarded.ID+"?revision="+host.Revision, admin, nil)
	checkTrafficResponse(t, w, http.StatusNotFound, "")
	setTrafficSite(t, srv, admin, false, true, 15)
	home = readTrafficHome(t, srv, member)
	if home.Total != 0 || len(home.List) != 0 || len(home.Usage) != 1 || !home.Usage[0].Paused ||
		!reflect.DeepEqual(home.Usage[0].LatestSuccess, complete.LatestSuccess) {
		t.Fatalf("暂停后的首页兼容列表或原快照异常: %+v", home)
	}
	setTrafficSite(t, srv, admin, false, false, 15)
	home = readTrafficHome(t, srv, member)
	if len(home.Usage) != 0 || home.Total != 0 {
		t.Fatalf("关闭展示后应清空两种投影: %+v", home)
	}
	setTrafficSite(t, srv, admin, false, true, 15)
	updateTrafficHost(t, srv, admin, host, map[string]any{"enabled": false})
	if home = readTrafficHome(t, srv, member); len(home.Usage) != 0 || home.Total != 0 {
		t.Fatalf("停用主机未从两种投影移除: %+v", home)
	}
	for _, sensitive := range []string{secret, upstreamError} {
		records := []string{rawHome.Body.String(), profileReq(t, srv, http.MethodGet, providerTrafficAdminPath, admin, nil).Body.String(),
			profileReq(t, srv, http.MethodGet, refreshPath+"/"+queued.ID+"?revision="+queued.Revision, admin, nil).Body.String()}
		for _, entry := range buf.History() {
			records = append(records, entry.Message+" "+entry.Attrs)
		}
		for _, record := range records {
			if strings.Contains(record, sensitive) {
				t.Fatal("响应或日志泄露合成凭据或原始上游错误")
			}
		}
	}
	select {
	case <-replies:
		t.Fatal("重复点击、读取、改名或首页开关触发意外的额外请求")
	default:
	}
}

type providerTrafficRequestStub struct {
	providerTrafficCollector
	providerTrafficSettingsReader
	writes int
}

func (s *providerTrafficRequestStub) SaveSiteSettings(context.Context, bool, bool, int) (providertraffic.Settings, error) {
	s.writes++
	return providertraffic.Settings{}, nil
}

func (s *providerTrafficRequestStub) ProviderCatalog() []providertraffic.ProviderMetadata {
	return []providertraffic.ProviderMetadata{}
}

func (s *providerTrafficRequestStub) GetSettings(context.Context) (providertraffic.Settings, error) {
	return providertraffic.Settings{}, errors.New("database is locked")
}

func TestProviderTrafficRequestDecodingAndSafeError(t *testing.T) {
	cfg := newProviderTrafficTestConfig(t)
	if err := cfg.Set(context.Background(), "http_max_body_mb", "1"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(context.Background(), "debug_mode", "true"); err != nil {
		t.Fatal(err)
	}
	stub := &providerTrafficRequestStub{}
	engine := gin.New()
	engine.Use(bodyLimitMiddleware(cfg), debugContextMiddleware(cfg))
	noop := func(c *gin.Context) { c.Next() }
	RegisterProviderTrafficRoutes(engine, &ProviderTrafficHandler{settingsSvc: stub, collector: stub, cfg: cfg}, noop, noop)
	const object = `{"enabled":true,"home_enabled":false,"interval_minutes":15}`
	whitespace := strings.Repeat(" ", (1<<20)-len(object))
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"valid exact limit", object + whitespace, http.StatusOK},
		{"second object", object + " " + object, http.StatusBadRequest},
		{"trailing unicode whitespace", object + "\u00a0", http.StatusBadRequest},
		{"oversize whitespace", object + whitespace + " ", http.StatusRequestEntityTooLarge},
		{"oversize invalid tail", object + "x" + whitespace, http.StatusRequestEntityTooLarge},
		{"null body", "null", http.StatusBadRequest},
		{"null interval", `{"enabled":true,"home_enabled":true,"interval_minutes":null}`, http.StatusBadRequest},
		{"fractional interval", `{"enabled":true,"home_enabled":true,"interval_minutes":5.5}`, http.StatusBadRequest},
		{"null switch", `{"enabled":true,"home_enabled":null,"interval_minutes":15}`, http.StatusBadRequest},
		{"missing switch", `{"enabled":true,"interval_minutes":15}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := stub.writes
			req := httptest.NewRequest(http.MethodPut, providerTrafficV2TestPath, struct{ io.Reader }{strings.NewReader(tc.body)})
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			checkTrafficResponse(t, w, tc.want, "")
			if (stub.writes != before) != (tc.want == http.StatusOK) {
				t.Fatalf("请求通过校验的情况与写入次数不符: %d -> %d", before, stub.writes)
			}
		})
	}

	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, providerTrafficAdminPath, nil))
	checkTrafficResponse(t, w, http.StatusInternalServerError, "服务器内部错误")
	if strings.Contains(w.Body.String(), "database is locked") {
		t.Fatal("调试模式对外暴露了内部错误详情")
	}
}

func TestProviderTrafficFormalValidation(t *testing.T) {
	srv, _ := newProviderTrafficTestServer(t, "error")
	admin := regUser(t, srv, "pt-admin", "pt-admin@example.com", "password123")
	before := readTrafficSettings(t, srv, admin)
	for _, minutes := range []int{4, 1441} {
		w := profileReq(t, srv, http.MethodPut, providerTrafficV2TestPath, admin, map[string]any{
			"enabled": true, "home_enabled": true, "interval_minutes": minutes,
		})
		checkTrafficResponse(t, w, http.StatusBadRequest, "采集周期必须为 5 到 1440 分钟")
	}
	for _, tc := range []struct {
		name, provider string
		fields         map[string]any
		want           int
	}{
		{"unknown provider", "unknown", nil, http.StatusBadRequest},
		{"invalid instance", "kiwivm", map[string]any{"instance_id": "01"}, http.StatusBadRequest},
		{"invalid name", "kiwivm", map[string]any{"name": " "}, http.StatusBadRequest},
		{"null credential", "kiwivm", map[string]any{"credential": nil}, http.StatusBadRequest},
		{"blank credential", "kiwivm", map[string]any{"credential": " "}, http.StatusBadRequest},
		{"missing credential", "kiwivm", nil, http.StatusBadRequest},
		{"missing VPS account", "vps", nil, http.StatusConflict},
		{"VPS credential on host", "vps", map[string]any{"account_id": "missing", "credential": "synthetic-token"}, http.StatusBadRequest},
		{"revision on create", "kiwivm", map[string]any{"revision": "old", "credential": "synthetic-key"}, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := map[string]any{"name": "主机", "instance_id": "1002", "half_remaining": false}
			for k, v := range tc.fields {
				fields[k] = v
			}
			w := profileReq(t, srv, http.MethodPost, providerTrafficV2TestPath+"/hosts/"+tc.provider, admin, fields)
			checkTrafficResponse(t, w, tc.want, "")
		})
	}
	if got := readTrafficSettings(t, srv, admin); !reflect.DeepEqual(got, before) {
		t.Fatalf("无效请求有落库副作用: %+v", got)
	}
	host := createProviderTrafficHost(t, srv, admin, "synthetic-key", "1003")
	path := providerTrafficV2TestPath + "/hosts/kiwivm/" + host.ID
	w := profileReq(t, srv, http.MethodPut, path, admin, map[string]any{
		"name": host.Name, "instance_id": "1004", "half_remaining": false, "enabled": false, "revision": host.Revision,
	})
	checkTrafficResponse(t, w, http.StatusBadRequest, "更换实例必须填写凭据")
	w = profileReq(t, srv, http.MethodPut, path, admin, map[string]any{
		"name": host.Name, "instance_id": host.InstanceID, "half_remaining": false, "enabled": true, "revision": "stale",
	})
	checkTrafficResponse(t, w, http.StatusConflict, "绑定修订冲突")
	setTrafficSite(t, srv, admin, false, false, 5)
	setTrafficSite(t, srv, admin, false, false, 1440)
}
