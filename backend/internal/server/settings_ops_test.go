package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestRetiredSettingsRoutesRejectWithoutReadingBody(t *testing.T) {
	srv := newFullMigrationServerInMode(t, "prod")
	assertRetired := func(method, path, token string) {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Body = io.NopCloser(retiredRequestBody{onRead: func() {
			t.Errorf("%s %s 读取了已退役接口的请求体", method, path)
		}})
		req.ContentLength = int64(len("synthetic request body"))
		req.Header.Set("Content-Type", "application/octet-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		before := serverSystemConfigSnapshot(t, srv.store)
		w := httptest.NewRecorder()
		srv.Engine().ServeHTTP(w, req)
		if w.Code != http.StatusNotFound || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") ||
			w.Header().Get("Content-Disposition") != "" || !strings.Contains(w.Body.String(), "接口不存在") {
			t.Fatalf("%s %s：HTTP %d，响应头 %v，响应 %s", method, path, w.Code, w.Header(), w.Body)
		}
		if !reflect.DeepEqual(before, serverSystemConfigSnapshot(t, srv.store)) {
			t.Fatalf("%s %s 改写了配置", method, path)
		}
		if err := req.Body.Close(); err != nil {
			t.Fatal(err)
		}
	}
	assertRetired(http.MethodPost, "/api/setup/import", "")
	admin := regUser(t, srv, "retired-admin", "retired-admin@example.test", "synthetic-password")
	assertRetired(http.MethodPost, "/api/admin/settings/export", admin)
	assertRetired(http.MethodPost, "/api/admin/settings/import", admin)
	assertRetired(http.MethodGet, "/api/admin/settings/backup", admin)
}

type retiredRequestBody struct {
	onRead func()
}

func (r retiredRequestBody) Read([]byte) (int, error) {
	r.onRead()
	return 0, io.EOF
}
