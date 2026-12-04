package restore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"vpn-sub/internal/config"
	"vpn-sub/internal/platform"
	"vpn-sub/internal/store"
	"vpn-sub/internal/version"
	"vpn-sub/migrations"
)

const switchContents = "proxies: []\n"
const switchInstaller = "step10 installer"

func switchArchive(t *testing.T) []byte {
	t.Helper()
	st, _, dir := newRestoreSource(t, migrations.FS)
	execFixture(t, st, `INSERT INTO subscriptions(id,slug,name,platform_id) VALUES (1,'step10','Step 10',1)`)
	lg := slog.New(slog.DiscardHandler)
	versions := version.NewService(st, dir, lg)
	_, _, err := versions.CreateVersion(t.Context(), version.OwnerSubscription, 1,
		version.TextContent{Text: []byte(switchContents), Name: "step10.yaml"}, version.CreateOptions{Activate: true})
	must(t, err)
	_, err = platform.NewService(st, dir, versions, lg).UploadInstaller(t.Context(), 1, strings.NewReader(switchInstaller), "step10.bin")
	must(t, err)
	return prepareRetryArchiveBytes(t, st, dir)
}

func prepareSwitch(t *testing.T, payload []byte, missing bool) (*Window, Grant, [3]os.FileInfo) {
	t.Helper()
	ctx := t.Context()
	w, _ := newWindowTarget(t, t.TempDir())
	if !missing {
		for _, name := range []string{"contents/original", "public/original"} {
			must(t, os.MkdirAll(filepath.Join(w.dataDir, name), 0o755))
		}
	}
	must(t, os.Mkdir(filepath.Join(w.dataDir, ".backups"), 0o700))
	must(t, os.WriteFile(filepath.Join(w.dataDir, ".backups", "old.backup"), []byte("retained"), 0o600))
	code, err := w.command(ctx, "open")
	must(t, err)
	grant, err := w.Authorize(ctx, code, testAudience, "operator")
	must(t, err)
	must(t, w.Upload(ctx, grant.Value, testAudience, "operator", int64(len(payload)), "",
		func(context.Context) (io.Reader, func()) { return bytes.NewReader(payload), func() {} }))
	awakened := 0
	must(t, w.Commit(ctx, grant.Value, testAudience, func() { awakened++ }))
	if err := w.Commit(ctx, grant.Value, testAudience, func() { awakened++ }); err == nil || awakened != 1 {
		t.Fatalf("重复受理提交: count=%d err=%v", awakened, err)
	}
	var ids [3]os.FileInfo
	for i, item := range switchItems {
		ids[i], err = os.Lstat(filepath.Join(w.dataDir, item.live))
		if !(missing && i != 0 && errors.Is(err, os.ErrNotExist)) {
			must(t, err)
		}
	}
	return w, grant, ids
}

func checkSwitchResult(t *testing.T, w *Window, grant Grant, ids [3]os.FileInfo, committed bool) {
	t.Helper()
	result, err := NewSwitcher(w).Recover()
	must(t, err)
	if !result.Pending || result.Committed != committed {
		t.Fatalf("恢复结果 %+v，期望 committed=%t", result, committed)
	}
	status, err := w.Status(t.Context(), grant.Value, testAudience)
	must(t, err)
	expected := rolledBack
	if committed {
		expected = succeeded
	}
	if status.State != string(expected) || status.BusinessReady {
		t.Fatalf("操作状态: %+v", status)
	}
	for i, item := range switchItems {
		got, err := os.Lstat(filepath.Join(w.dataDir, item.live))
		if !committed && ids[i] == nil {
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("原来缺失的 %s 被创建: %v", item.live, err)
			}
			continue
		}
		must(t, err)
		if ids[i] != nil && os.SameFile(ids[i], got) == committed {
			t.Fatalf("%s 来自错误的数据代次", item.live)
		}
	}
	if committed {
		data, err := os.OpenRoot(w.dataDir)
		must(t, err)
		must(t, ensureNoSidecars(data, prodDB))
		must(t, data.Close())
	}
	st, err := store.Open(w.dataDir, prodDB)
	must(t, err)
	defer func() { must(t, st.Close()) }()
	var check string
	must(t, st.DB().QueryRow("PRAGMA integrity_check").Scan(&check))
	if check != "ok" {
		t.Fatal(check)
	}
	if committed {
		must(t, result.VerifyReload(t.Context(), st, config.NewService(st, w.log)))
		b, err := version.NewService(st, w.dataDir, w.log).ReadCurrent(t.Context(), version.OwnerSubscription, 1)
		must(t, err)
		if string(b) != switchContents {
			t.Fatalf("版本内容: %q", b)
		}
		p, err := platform.NewService(st, w.dataDir, nil, w.log).Get(t.Context(), 1)
		must(t, err)
		if len(p.InstallerFiles) != 1 {
			t.Fatalf("安装包条目: %+v", p.InstallerFiles)
		}
		b, err = os.ReadFile(filepath.Join(w.dataDir, "public", "installers", p.InstallerFiles[0].File))
		must(t, err)
		if string(b) != switchInstaller {
			t.Fatalf("安装包: %q", b)
		}
	} else {
		must(t, st.CheckSetupEmpty(t.Context(), migrations.FS, config.KeyAppMode))
	}
	b, err := os.ReadFile(filepath.Join(w.dataDir, ".backups/old.backup"))
	must(t, err)
	if string(b) != "retained" {
		t.Fatal("私有备份被修改")
	}
	if resultAgain, err := NewSwitcher(w).Recover(); err != nil || committed && resultAgain != result {
		t.Fatalf("重复恢复 %+v: %v", resultAgain, err)
	}
	must(t, NewSwitcher(w).CompleteReload())
	if r, err := NewSwitcher(w).Recover(); r.Pending || err != nil {
		t.Fatalf("已清理记录再次触发恢复: %+v %v", r, err)
	}
}

func TestSwitchPersistenceFailures(t *testing.T) {
	payload := switchArchive(t)
	// 先记录真实成功路径的每一个持久边界，再分别在动作前、后注入失败。
	w, grant, ids := prepareSwitch(t, payload, false)
	sw := NewSwitcher(w)
	var points []string
	sw.inject = func(point string, run func() error) error {
		points = append(points, point)
		return run()
	}
	must(t, sw.Switch(t.Context(), w.store))
	w.BindTarget(nil, nil)
	checkSwitchResult(t, w, grant, ids, true)
	for _, point := range points {
		for _, after := range []bool{false, true} {
			name := "before/" + point
			if after {
				name = "after/" + point
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				w, grant, ids := prepareSwitch(t, payload, false)
				sw := NewSwitcher(w)
				sw.inject = func(at string, run func() error) error {
					if at != point {
						return run()
					}
					if after {
						if err := run(); err != nil {
							return err
						}
					}
					return syscall.ENOSPC
				}
				old := w.store
				if err := sw.Switch(t.Context(), old); !errors.Is(err, syscall.ENOSPC) {
					t.Fatalf("未命中故障点 %s: %v", point, err)
				}
				must(t, old.Close())
				w.BindTarget(nil, nil)
				committed := point == "commit/directory_sync" || point == "commit/rename" && after
				checkSwitchResult(t, w, grant, ids, committed)
			})
		}
	}
}

func TestSwitchProcessExit(t *testing.T) {
	if point := os.Getenv("B44_SWITCH_CRASH_POINT"); point != "" {
		dir := os.Getenv("B44_SWITCH_DATADIR")
		st, err := store.Open(dir, prodDB)
		must(t, err)
		w := NewWindow(st, nil, dir, "prod", slog.New(slog.DiscardHandler))
		sw := NewSwitcher(w)
		sw.inject = func(at string, run func() error) error {
			if err := run(); err != nil {
				return err
			}
			if at == point {
				os.Exit(91)
			}
			return nil
		}
		must(t, sw.Switch(t.Context(), st))
		t.Fatalf("未到达退出点 %s", point)
	}
	payload := switchArchive(t)
	for _, point := range []string{"original/checkpoint", "prepare/file_sync", "prepare/rename", "move/1/rename", "move/2/rename", "move/4/rename",
		"move/5/journal/directory_sync", "move/6/rename", "candidate/readiness", "commit/file_sync", "commit/rename", "commit/directory_sync"} {
		t.Run(point, func(t *testing.T) {
			w, grant, ids := prepareSwitch(t, payload, strings.Contains(point, "move/4/"))
			must(t, w.store.Close())
			w.BindTarget(nil, nil)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSwitchProcessExit$")
			cmd.Env = append(os.Environ(), "B44_SWITCH_CRASH_POINT="+point, "B44_SWITCH_DATADIR="+w.dataDir)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 91 {
				t.Fatalf("子进程未在指定点退出: %v\n%s", err, out)
			}
			checkSwitchResult(t, w, grant, ids, point == "commit/rename" || point == "commit/directory_sync")
		})
	}
}

func TestSwitchRollbackWithMissingOriginalPaths(t *testing.T) {
	w, grant, _ := prepareSwitch(t, switchArchive(t), true)
	must(t, w.store.Close())
	must(t, os.Remove(filepath.Join(w.dataDir, prodDB)))
	w.BindTarget(nil, nil)
	sw := NewSwitcher(w)
	sw.inject = func(point string, run func() error) error {
		if point == "candidate/readiness" {
			return syscall.EIO
		}
		return run()
	}
	if err := sw.withRoots(func(data, control *os.Root) error {
		r, err := readWindow(control)
		if err != nil {
			return err
		}
		return sw.prepareAndMove(t.Context(), data, control, r)
	}); !errors.Is(err, syscall.EIO) {
		t.Fatalf("未进入回滚前的就绪检查: %v", err)
	}
	result, err := NewSwitcher(w).Recover()
	must(t, err)
	if !result.Pending || result.Committed {
		t.Fatalf("恢复结果: %+v", result)
	}
	status, err := w.Status(t.Context(), grant.Value, testAudience)
	must(t, err)
	if status.State != string(rolledBack) {
		t.Fatalf("操作状态: %+v", status)
	}
	for _, item := range switchItems {
		if _, err := os.Lstat(filepath.Join(w.dataDir, item.live)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("原本缺失的路径仍存在 %s: %v", item.live, err)
		}
	}
	must(t, NewSwitcher(w).CompleteReload())
}

func TestSwitchAmbiguousAndCleanupRetry(t *testing.T) {
	payload := switchArchive(t)
	t.Run("外部路径归属冲突", func(t *testing.T) {
		w, grant, ids := prepareSwitch(t, payload, false)
		sw := NewSwitcher(w)
		sw.inject = func(point string, run func() error) error {
			if point == "candidate/readiness" {
				return syscall.EIO
			}
			return run()
		}
		if err := sw.Switch(t.Context(), w.store); !errors.Is(err, syscall.EIO) {
			t.Fatalf("未暂停在提交前: %v", err)
		}
		w.BindTarget(nil, nil)
		public := filepath.Join(w.dataDir, "public")
		foreign := filepath.Join(w.dataDir, "foreign-public")
		must(t, os.Rename(public, foreign))
		must(t, os.Mkdir(public, 0o700))
		if _, err := sw.Recover(); !errors.Is(err, ErrSwitchUnresolved) {
			t.Fatalf("未阻止归属冲突: %v", err)
		}
		if err := CheckIdle(w.dataDir); !errors.Is(err, ErrSwitchUnresolved) {
			t.Fatalf("应急清理未禁止: %v", err)
		}
		must(t, os.Remove(public))
		must(t, os.Rename(foreign, public))
		checkSwitchResult(t, w, grant, ids, false)
	})
	for _, point := range []string{"recover/directory_sync", "result/write", "cleanup/rollback", "cleanup/transfer", "cleanup/switch.next", "cleanup/directory_sync"} {
		t.Run(point, func(t *testing.T) {
			w, grant, ids := prepareSwitch(t, payload, false)
			sw := NewSwitcher(w)
			must(t, sw.Switch(t.Context(), w.store))
			w.BindTarget(nil, nil)
			sw.inject = func(at string, run func() error) error {
				if at == point {
					return syscall.EROFS
				}
				return run()
			}
			for range 2 {
				if _, err := sw.Recover(); !errors.Is(err, syscall.EROFS) {
					t.Fatalf("丢失故障诊断: %v", err)
				}
			}
			if err := CheckIdle(w.dataDir); !errors.Is(err, ErrSwitchUnresolved) {
				t.Fatalf("清理中可以应急重置: %v", err)
			}
			checkSwitchResult(t, w, grant, ids, true)
		})
	}
}
