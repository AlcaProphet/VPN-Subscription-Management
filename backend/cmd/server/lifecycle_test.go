package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/log"
	"vpn-sub/internal/proxytrust"
	"vpn-sub/internal/restore"
	"vpn-sub/internal/setup"
	"vpn-sub/internal/store"
	"vpn-sub/internal/user"
	"vpn-sub/migrations"
)

func TestProductionReloadKeepsHTTPAndOperation(t *testing.T) {
	ctx := t.Context()
	lg := slog.New(slog.DiscardHandler)
	sourceDir := t.TempDir()
	st, err := store.Open(sourceDir, "app-prod.db", store.WithLogger(lg))
	requireLifecycle(t, err)
	t.Cleanup(func() { requireLifecycle(t, st.Close()) })
	requireLifecycle(t, st.Migrate(ctx, migrations.FS))
	cfg := config.NewService(st, lg)
	requireLifecycle(t, cfg.Set(ctx, config.KeyAppMode, "prod"))
	trust, err := proxytrust.Parse("on", "")
	requireLifecycle(t, err)
	requireLifecycle(t, setup.NewService(st, cfg, lg, trust).CompleteQuickStart(ctx,
		httptest.NewRequest("POST", "https://restore.example.test", nil)))
	_, err = user.NewService(st, cfg, lg).Register(ctx, "synthetic-admin", "admin@example.test", "local-only-password")
	requireLifecycle(t, err)

	var archive []byte
	requireLifecycle(t, backup.NewService(st, sourceDir, "prod", lg).WithArchive(ctx, backup.Online, "", "step10",
		backup.PlainGzip, "", func(_ context.Context, _ backup.Manifest, path string) error {
			content, err := os.ReadFile(path)
			archive = content
			return err
		}))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	requireLifecycle(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	base := "http://" + listener.Addr().String()
	requireLifecycle(t, listener.Close())
	appCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	runtime := log.NewRuntime("error", "json", log.NewRingBuffer())
	runtime.Logger = lg
	app := application{mode: "prod", dataDir: t.TempDir(), port: strconv.Itoa(port), trust: trust, runtime: runtime}
	exited := make(chan error, 1)
	go func() { exited <- app.run(appCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-exited:
			requireLifecycle(t, err)
		case <-time.After(12 * time.Second):
			t.Error("正式服务未停止")
		}
	})
	client := &http.Client{Timeout: 2 * time.Second}
	t.Cleanup(client.CloseIdleConnections)

	var cookie *http.Cookie
	request := func(method, path string, body []byte, contentType string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Forwarded-Host", "restore.example.test")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Prefix", "/vpn")
		req.Header.Set("Origin", "https://restore.example.test")
		req.Header.Set("Content-Type", contentType)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		return client.Do(req)
	}

	var code string
	waitLifecycle(t, func() bool {
		var err error
		code, err = restore.RunLocalCommand(ctx, app.dataDir, "open")
		return err == nil
	})
	var result struct {
		Data struct {
			ID    string `json:"operation_id"`
			State string `json:"state"`
			Ready bool   `json:"business_ready"`
			Token string `json:"token"`
		} `json:"data"`
	}
	read := func(method, path string, body []byte, contentType string, expected int) *http.Response {
		t.Helper()
		resp, err := request(method, path, body, contentType)
		requireLifecycle(t, err)
		raw, err := io.ReadAll(resp.Body)
		requireLifecycle(t, errors.Join(err, resp.Body.Close()))
		if resp.StatusCode != expected {
			t.Fatalf("%s %s returned %d: %s", method, path, resp.StatusCode, raw)
		}
		result.Data.State, result.Data.Ready = "", false
		requireLifecycle(t, json.Unmarshal(raw, &result))
		return resp
	}
	const prefix = "/api/setup/restore"
	grantBody, err := json.Marshal(map[string]string{"code": code})
	requireLifecycle(t, err)
	authorization := read("POST", prefix+"/authorize", grantBody, "application/json", 200)
	for _, candidate := range authorization.Cookies() {
		if candidate.Name == "vpn_restore" {
			cookie = candidate
		}
	}
	if cookie == nil || !cookie.Secure || !cookie.HttpOnly {
		t.Fatal("未收到受保护的恢复 Cookie")
	}
	read("POST", prefix+"/upload", archive, "application/octet-stream", 200)
	read("GET", prefix+"/status", nil, "", 200)
	id := result.Data.ID
	if id == "" || result.Data.State != "ready_to_commit" {
		t.Fatalf("候选未就绪: %+v", result.Data)
	}
	read("POST", prefix+"/commit", nil, "", 202)
	waitLifecycle(t, func() bool {
		read("GET", "/health", nil, "", 200)
		read("GET", prefix+"/status", nil, "", 200)
		return result.Data.State == "succeeded" && result.Data.Ready
	})
	if result.Data.ID != id {
		t.Fatal("服务重载丢失原操作授权")
	}
	read("POST", "/api/auth/login", []byte(`{"email":"admin@example.test","password":"local-only-password"}`), "application/json", 200)
	if result.Data.Token == "" {
		t.Fatal("服务重载后原账号登录没有会话")
	}
}

func requireLifecycle(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func waitLifecycle(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("等待服务代次切换超时")
}
