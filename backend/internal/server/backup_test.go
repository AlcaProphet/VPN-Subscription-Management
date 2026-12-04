package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"vpn-sub/internal/backup"
)

func backupResponse[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("备份响应：HTTP %d，期望 %d，缓存头 %q，响应 %q", w.Code, status, w.Header().Get("Cache-Control"), w.Body)
	}
	var resp struct{ Data T }
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Data
}

func backupTLSRequest(ctx context.Context, method, path, bearer string, cookie *http.Cookie) *http.Request {
	r := httptest.NewRequestWithContext(ctx, method, "https://backup.example.test"+path, nil)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Origin", "https://backup.example.test")
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	return r
}

func TestBackupJobsAndNativeDownloadHTTP(t *testing.T) {
	srv := newFullMigrationServerInMode(t, "prod")
	admin := regUser(t, srv, "backup-admin", "backup-admin@example.test", "synthetic-login-password")
	makeRequest := func(method, path, token string, body any) *httptest.ResponseRecorder {
		return profileReq(t, srv, method, path, token, body)
	}
	serve := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.Engine().ServeHTTP(w, r)
		return w
	}
	backupResponse[any](t, makeRequest(http.MethodGet, backupsPath+"/jobs", "", nil), http.StatusUnauthorized)
	backupResponse[any](t, makeRequest(http.MethodPost, backupsPath+"/jobs", admin, map[string]string{"password": "short"}), http.StatusBadRequest)
	pause, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	srv.backups.SetCredentialCheck(func() func(context.Context, *sql.DB) (bool, error) {
		close(pause)
		<-resume
		return nil
	})
	// 让第一个 HTTP 请求完整结束，随后从其他请求查询同一任务。
	submit := func() backup.Job {
		return backupResponse[backup.Job](t, makeRequest(http.MethodPost, backupsPath+"/jobs", admin,
			map[string]string{"mode": "maintenance", "envelope": "gzip"}), http.StatusAccepted)
	}
	job := submit()
	recordPath := backupsPath + "/jobs/" + job.ID
	select {
	case <-pause:
	case <-time.After(5 * time.Second):
		t.Fatal("维护快照未进入暂停")
	}
	backupResponse[any](t, makeRequest(http.MethodPost, backupsPath+"/jobs", admin, map[string]string{"envelope": "gzip"}), http.StatusConflict)
	inProgress := backupResponse[backup.Job](t, makeRequest(http.MethodGet, recordPath, admin, nil), http.StatusOK)
	if inProgress.State != backup.JobSnapshotting || makeRequest(http.MethodGet, "/api/auth/me", admin, nil).Code != http.StatusServiceUnavailable {
		t.Fatal("维护期间控制面和业务准入异常")
	}
	release()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		job = backupResponse[backup.Job](t, makeRequest(http.MethodGet, recordPath, admin, nil), http.StatusOK)
		if job.State == backup.JobReady {
			break
		}
		if job.State == backup.JobFailed {
			t.Fatal(job.Error)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job.State != backup.JobReady || job.ArtifactID == "" || job.ResumedAt.IsZero() {
		t.Fatalf("备份未发布: %+v", job)
	}
	artifactPath := backupsPath + "/artifacts/" + job.ArtifactID
	downloadPath := artifactPath + "/download"
	got := backupResponse[struct{ List []backup.Artifact }](t, makeRequest(http.MethodGet, backupsPath+"/artifacts", admin, nil), http.StatusOK)
	if len(got.List) != 1 || got.List[0].ID != job.ArtifactID || got.List[0].SnapshotAt != job.SnapshotAt {
		t.Fatalf("历史与任务不一致: %+v / %+v", got, job)
	}
	if r := makeRequest(http.MethodGet, "/public/backup-"+job.ArtifactID+".vpnbackup", "", nil); r.Code != http.StatusNotFound {
		t.Fatalf("私有备份可能从公开路径读取：%d", r.Code)
	}
	backupResponse[any](t, serve(backupTLSRequest(t.Context(), http.MethodGet, downloadPath+"?ticket=ordinary", admin, nil)), http.StatusUnauthorized)
	backupResponse[any](t, makeRequest(http.MethodPost, artifactPath+"/download-ticket", admin, nil), http.StatusForbidden)

	issue := func() *http.Cookie {
		w := serve(backupTLSRequest(t.Context(), http.MethodPost, artifactPath+"/download-ticket", admin, nil))
		data := backupResponse[struct {
			URL string `json:"download_url"`
		}](t, w, http.StatusOK)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Name != backupDownloadName || cookies[0].Path != downloadPath ||
			!cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteLaxMode ||
			cookies[0].Domain != "" || cookies[0].MaxAge != 60 || data.URL != downloadPath ||
			strings.Contains(w.Body.String(), cookies[0].Value) || strings.Contains(w.Body.String(), admin) {
			t.Fatal("下载 Cookie 属性或交接响应不符合合同")
		}
		return cookies[0]
	}
	download := func(p string, cookie *http.Cookie) *http.Request {
		return backupTLSRequest(t.Context(), http.MethodGet, p, "", cookie)
	}
	cookie := issue()
	other := backupsPath + "/artifacts/" + uuid.NewString() + "/download"
	backupResponse[any](t, serve(download(other, cookie)), http.StatusUnauthorized)
	crossSite := download(downloadPath, cookie)
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	backupResponse[any](t, serve(crossSite), http.StatusUnauthorized)

	// 在处理器已经打开档案并持有租约时断开客户端写入。
	blocked := &backupBlockingWriter{ResponseRecorder: httptest.NewRecorder(), opened: make(chan struct{}), stop: make(chan struct{})}
	unblock := sync.OnceFunc(func() { close(blocked.stop) })
	defer unblock()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		srv.Engine().ServeHTTP(blocked, download(downloadPath, cookie))
	}()
	select {
	case <-blocked.opened:
	case <-time.After(5 * time.Second):
		t.Fatal("未开始传输")
	}
	backupResponse[any](t, serve(download(downloadPath, cookie)), http.StatusUnauthorized)
	backupResponse[any](t, makeRequest(http.MethodDelete, artifactPath, admin, nil), http.StatusConflict)
	unblock()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("断流后未释放下载租约")
	}
	next := issue()
	w := serve(download(downloadPath, next))
	a := got.List[0]
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="`+a.FileName+`"` ||
		w.Header().Get("Content-Length") != strconv.FormatInt(a.Size, 10) || int64(w.Body.Len()) != a.Size {
		t.Fatalf("重试未取回原产物：HTTP %d，%v", w.Code, w.Header())
	}
	candidate, err := srv.backups.ExtractArchive(t.Context(), bytes.NewReader(w.Body.Bytes()), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Close(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct {
		sql, undo string
		status    int
	}{
		{"role='user'", "role='admin'", http.StatusForbidden},
		{"status='disabled'", "status='active'", http.StatusUnauthorized},
		{"credential_version=credential_version+1", "", http.StatusUnauthorized},
	} {
		cookie := issue()
		if _, err := srv.store.DB().Exec("UPDATE users SET " + change.sql); err != nil {
			t.Fatal(err)
		}
		backupResponse[any](t, serve(download(downloadPath, cookie)), change.status)
		if change.undo != "" {
			if _, err := srv.store.DB().Exec("UPDATE users SET " + change.undo); err != nil {
				t.Fatal(err)
			}
		}
	}
}

type backupBlockingWriter struct {
	*httptest.ResponseRecorder
	opened chan struct{}
	stop   chan struct{}
}

func (w *backupBlockingWriter) Write([]byte) (int, error) {
	close(w.opened)
	<-w.stop
	return 0, io.ErrClosedPipe
}

func TestBackupTicketExpiresAndCannotCrossExternalPrefix(t *testing.T) {
	tickets := downloadTickets{entries: make(map[[32]byte]downloadTicket)}
	now := time.Now()
	audience := "https://backup.example.test/vpn" + backupsPath + "/artifacts/first/download"
	token, expiration, err := tickets.issue(audience, "synthetic-session", now)
	if err != nil {
		t.Fatal(err)
	}
	if got := tickets.consume(token, strings.Replace(audience, "/vpn", "/another", 1), now); got != "" {
		t.Fatal("不同前缀消费了票据")
	}
	if got := tickets.consume(token, audience, expiration); got != "" || len(tickets.entries) != 0 {
		t.Fatal("过期票据可用或仍留在注册表")
	}
	h := backupHandler{trust: mustPolicy(t, "auto")}
	r := httptest.NewRequest(http.MethodPost, "http://upstream.example"+backupsPath, nil)
	r.RemoteAddr = "127.0.0.1:9354"
	r.Header.Set("X-Forwarded-Host", "backup.example.test")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Prefix", "/vpn")
	r.Header.Set("Origin", "https://backup.example.test")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = r
	_, p, ok := h.downloadBinding(c)
	if !ok || !strings.HasPrefix(p, "/vpn"+backupsPath) {
		t.Fatalf("可信前缀未纳入 Cookie 路径: %q", p)
	}
	r.RemoteAddr = "198.51.100.12:9354"
	if _, _, ok := h.downloadBinding(c); ok {
		t.Fatal("接受了不可信代理声明的 HTTPS")
	}
}

func TestBackupStorageFailureLeavesNormalHTTPAvailable(t *testing.T) {
	srv := newFullMigrationServerInMode(t, "prod")
	admin := regUser(t, srv, "backup-admin", "backup-admin@example.test", "synthetic-login-password")
	dir := filepath.Join(filepath.Dir(srv.store.DBPath()), ".backups")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	backupResponse[any](t, profileReq(t, srv, http.MethodGet, backupsPath+"/jobs", admin, nil), http.StatusServiceUnavailable)
	if w := profileReq(t, srv, http.MethodGet, "/api/auth/me", admin, nil); w.Code != http.StatusOK {
		t.Fatalf("归档挂载异常影响正常业务: %d", w.Code)
	}
}
