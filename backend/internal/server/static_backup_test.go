//go:build linux || darwin

package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestPublicFilesAreIsolatedFromPrivateBackupStorage(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	public := filepath.Join(dir, "public")
	private := filepath.Join(dir, ".backups")
	must(os.MkdirAll(filepath.Join(public, "installers"), 0o755))
	must(os.Mkdir(private, 0o700))
	must(os.WriteFile(filepath.Join(private, "secret.vpnbackup"), []byte("private archive"), 0o600))
	must(os.WriteFile(filepath.Join(public, "installers", "app.zip"), []byte("installation"), 0o644))
	must(os.Symlink("../.backups", filepath.Join(public, "archive")))
	engine := gin.New()
	must(registerStatic(engine, dir, nil))
	for _, route := range []string{"/public/archive/secret.vpnbackup", "/public/.backups/secret.vpnbackup"} {
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, route, nil))
		if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "private archive") {
			t.Fatalf("公开路径 %s 返回了私有内容或意外状态：%d", route, response.Code)
		}
	}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/public/installers/app.zip", nil)
	request.Header.Set("Range", "bytes=0-2")
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusPartialContent || response.Body.String() != "ins" ||
		response.Header().Get("Content-Disposition") != "attachment; filename=app.zip" ||
		response.Header().Get("Cache-Control") != "public, max-age=86400" {
		t.Fatalf("公开安装包的附件、范围或缓存属性异常：%d %v", response.Code, response.Header())
	}
	must(os.Rename(public, filepath.Join(dir, "previous-public")))
	must(os.Symlink(private, public))
	response = httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/public/secret.vpnbackup", nil))
	if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "private archive") {
		t.Fatal("公开根可经符号链接读取私有归档")
	}
}
