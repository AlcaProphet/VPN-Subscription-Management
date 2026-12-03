//go:build darwin || linux

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vpn-sub/internal/backup"
)

func TestBackupHTTPAdmissionOnlineAndMaintenance(t *testing.T) {
	srv := newFullMigrationServerInMode(t, "prod")
	const email = "snapshot-admin@example.com"
	const password = "synthetic-password"
	admin := regUser(t, srv, "snapshot-admin", email, password)
	login := map[string]string{"email": email, "password": password}
	w := profileReq(t, srv, http.MethodPost, "/api/admin/shares?mode=text", admin, map[string]string{
		"name": "快照分享", "text": "synthetic share content",
	})
	var share struct {
		Data struct{ Slug, Token string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &share); w.Code != http.StatusOK || err != nil || share.Data.Token == "" {
		t.Fatalf("创建分享失败: %d %v %s", w.Code, err, w.Body)
	}
	download := "/share/" + share.Data.Slug + "/download?token=" + share.Data.Token
	publicDir := filepath.Join(filepath.Dir(srv.store.DBPath()), "public")
	if err := os.Mkdir(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publicDir, "fixture.txt"), []byte("synthetic public"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []backup.Mode{backup.Online, backup.Maintenance} {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		paused, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		srv.backups.SetCredentialCheck(func() func(context.Context, *sql.DB) (bool, error) {
			close(paused)
			select {
			case <-resume:
			case <-ctx.Done():
			}
			return nil
		})
		finished := make(chan error, 1)
		go func() {
			finished <- srv.backups.WithSnapshot(ctx, mode, func(context.Context, backup.FixedSnapshot) error { return nil })
		}()
		select {
		case <-paused:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}

		want := http.StatusOK
		if mode == backup.Maintenance {
			want = http.StatusServiceUnavailable
		}
		for _, req := range []struct {
			method, path, token string
			body                any
		}{
			{http.MethodPost, "/api/auth/login", "", login},
			{http.MethodGet, "/api/auth/me", admin, nil},
			{http.MethodGet, download, "", nil},
			{http.MethodGet, "/public/fixture.txt", "", nil},
		} {
			w := profileReq(t, srv, req.method, req.path, req.token, req.body)
			if w.Code != want {
				t.Errorf("%s %s: %d，预期 %d: %s", mode, strings.Split(req.path, "?")[0], w.Code, want, w.Body)
			}
			if mode == backup.Maintenance && (w.Header().Get("Retry-After") == "" || w.Header().Get("Cache-Control") != "no-store") {
				t.Errorf("维护响应缺少 Retry-After 或 no-store: %v", w.Header())
			}
		}
		if mode == backup.Maintenance {
			conn, err := srv.store.DB().Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"/health", "/settings", "/api/auth/me"} {
				req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
				w := httptest.NewRecorder()
				srv.Engine().ServeHTTP(w, req)
				want := http.StatusOK
				if strings.HasPrefix(path, "/api/") {
					want = http.StatusServiceUnavailable
				}
				if w.Code != want || ctx.Err() != nil {
					t.Errorf("%s 应在业务共享连接占用时立即返回 %d，实际 %d / %v", path, want, w.Code, ctx.Err())
				}
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
		}
		for _, check := range []struct {
			token string
			want  int
		}{{"", http.StatusUnauthorized}, {admin, http.StatusConflict}} {
			w := profileReq(t, srv, http.MethodGet, legacyBackupPath, check.token, nil)
			if w.Code != check.want {
				t.Errorf("%s 控制面状态: %d，预期 %d", mode, w.Code, check.want)
			}
		}
		if mode == backup.Maintenance {
			for _, check := range []struct {
				role string
				want int
			}{{"user", http.StatusForbidden}, {"admin", http.StatusConflict}} {
				if _, err := srv.store.DB().Exec(`UPDATE users SET role = ? WHERE email = ?`, check.role, email); err != nil {
					t.Fatal(err)
				}
				w := profileReq(t, srv, http.MethodGet, legacyBackupPath, admin, nil)
				if w.Code != check.want {
					t.Errorf("控制面未按当前角色 %s 校验: %d", check.role, w.Code)
				}
			}
		}
		release()
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	srv.backups.SetCredentialCheck(srv.providerTraffic.CaptureSnapshotCredentialCheck)
	if w := profileReq(t, srv, http.MethodGet, legacyBackupPath, admin, nil); w.Code != http.StatusOK ||
		w.Header().Get("Content-Type") != "application/gzip" || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") ||
		!strings.HasSuffix(w.Header().Get("Content-Disposition"), `.tar.gz"`) {
		t.Fatalf("业务恢复后的旧备份响应不符: %d %v", w.Code, w.Header())
	}
	var downloads int
	if err := srv.store.DB().QueryRow(`SELECT count(*) FROM access_logs WHERE resource_slug = ?`, share.Data.Slug).Scan(&downloads); err != nil || downloads != 1 {
		t.Fatalf("在线下载写访问记录、维护拒绝写入的结果错误: %d %v", downloads, err)
	}
}

type observedUpload struct {
	io.ReadCloser
	begin func()
}

func (r observedUpload) Read(buffer []byte) (int, error) {
	r.begin()
	return r.ReadCloser.Read(buffer)
}

func TestMaintenanceDrainsSSEAndSlowUploadOverHTTP(t *testing.T) {
	srv := newFullMigrationServerInMode(t, "prod")
	admin := regUser(t, srv, "stream-admin", "stream-admin@example.com", "synthetic-password")
	reading := make(chan struct{})
	markRead := sync.OnceFunc(func() { close(reading) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			r.Body = observedUpload{ReadCloser: r.Body, begin: markRead}
		}
		srv.Engine().ServeHTTP(w, r)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	open := func(method, path string, body io.Reader) *http.Request {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+admin)
		return req
	}
	stream, err := server.Client().Do(open(http.MethodGet, "/api/admin/logs/stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != http.StatusOK {
		t.Fatal(stream.StatusCode)
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	upload := open(http.MethodPost, "/api/admin/shares", reader)
	upload.Header.Set("Content-Type", "multipart/form-data; boundary=synthetic")
	uploaded := make(chan struct{})
	go func() {
		defer close(uploaded)
		resp, err := server.Client().Do(upload)
		if err == nil {
			if closeErr := resp.Body.Close(); closeErr != nil {
				t.Error(closeErr)
			}
			if resp.StatusCode < 400 {
				t.Errorf("未结束收包的上传被接受: %d", resp.StatusCode)
			}
		}
	}()
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("上传未进入读取阶段")
	}
	if err := srv.backups.WithSnapshot(ctx, backup.Maintenance, func(context.Context, backup.FixedSnapshot) error { return nil }); err != nil {
		t.Fatalf("SSE 或慢速上传阻止排空: %v", err)
	}
	if _, err := io.Copy(io.Discard, stream.Body); ctx.Err() != nil || (err != nil && err != io.ErrUnexpectedEOF) {
		t.Fatalf("维护期间 SSE 未结束: %v / %v", err, ctx.Err())
	}
	select {
	case <-uploaded:
	case <-ctx.Done():
		t.Fatal("慢速上传未退出")
	}
}
