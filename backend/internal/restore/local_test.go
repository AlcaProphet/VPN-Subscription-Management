//go:build linux || darwin

package restore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreLocalCommandLongDataDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("long", 35))
	w, _ := newWindowTarget(t, dir)
	stop, err := w.ListenLocal()
	must(t, err)
	t.Cleanup(func() {
		if stop != nil {
			must(t, stop())
		}
	})
	socket := filepath.Join(dir, ".restore", controlDirectory, socketName)
	info, err := os.Lstat(socket)
	must(t, err)
	if info.Mode() != os.ModeSocket|0o600 {
		t.Fatalf("运维 socket 权限: %v", info.Mode())
	}
	if _, err := reopenTestWindow(w).ListenLocal(); !errors.Is(err, ErrWindowBusy) {
		t.Fatalf("第二个进程取得同一控制目录: %v", err)
	}
	code, err := RunLocalCommand(t.Context(), dir, "open")
	must(t, err)
	grant, err := w.Authorize(t.Context(), code, testAudience, "local")
	must(t, err)
	_, err = RunLocalCommand(t.Context(), dir, "close")
	must(t, err)
	must(t, stop())
	stop = nil
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("服务退出后仍有 socket: %v", err)
	}
	w = reopenTestWindow(w)
	stop, err = w.ListenLocal()
	must(t, err)
	status, err := w.Status(t.Context(), grant.Value, testAudience)
	must(t, err)
	if status.State != string(canceled) {
		t.Fatalf("重启后恢复终态错误: %+v", status)
	}
}
