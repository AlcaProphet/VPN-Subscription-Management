//go:build linux || darwin

package backup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vpn-sub/internal/admission"
	"vpn-sub/internal/config"
	"vpn-sub/internal/custom"
	"vpn-sub/internal/dataclear"
	"vpn-sub/internal/platform"
	"vpn-sub/internal/rule"
	"vpn-sub/internal/subscription"
	"vpn-sub/internal/token"
	"vpn-sub/internal/user"
	"vpn-sub/internal/version"
)

func snapshotBarrier(t *testing.T) (chan struct{}, func(), func()) {
	t.Helper()
	reached, proceed := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(open)
	wait := func() { close(reached); <-proceed }
	return reached, wait, open
}

func awaitSnapshot[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("等待快照屏障超时")
		var zero T
		return zero
	}
}

func assertWorkEmpty(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(filepath.Join(dir, workDirectory))
	mustBackup(t, err)
	if len(files) != 0 {
		t.Fatalf("工作区残留: %v", files)
	}
}

func TestSnapshotBacksCommittedVersionsAfterEvictionAndRollback(t *testing.T) {
	st, svc, dir := newTestBackup(t)
	versions := version.NewService(st, dir, svc.log)
	for range 4 {
		_, _, err := versions.CreateVersion(t.Context(), version.OwnerSubscription, 1, version.BytesContent("历史"), version.CreateOptions{Activate: true})
		mustBackup(t, err)
	}
	for _, commit := range []bool{false, true} {
		req, leave, err := st.Admission().Business(t.Context())
		mustBackup(t, err)
		defer leave()
		reached, hold, release := snapshotBarrier(t)
		mutation := make(chan error, 1)
		rollback := errors.New("合成事务回滚")
		go func() {
			_, _, err := versions.CreateVersion(t.Context(), version.OwnerSubscription, 1, version.BytesContent("新版本"),
				version.CreateOptions{Activate: true, AfterCreate: func(*sql.Tx, int64, []byte) error {
					hold()
					if !commit {
						return rollback
					}
					return nil
				}})
			mutation <- err
		}()
		awaitSnapshot(t, reached)
		fixed := make(chan []string, 1)
		finished := make(chan error, 1)
		go func() {
			finished <- svc.WithSnapshot(t.Context(), Maintenance, func(ctx context.Context, snap FixedSnapshot) error {
				var paths []string
				for _, f := range snap.files.files {
					paths = append(paths, f.path)
				}
				fixed <- paths
				return snap.managed.VerifyCandidate(ctx, snap.work.root)
			})
		}()
		awaitSnapshot(t, admission.DrainSignal(req))
		leave()
		select {
		case <-fixed:
			t.Fatal("版本事务收尾前已进入归档阶段")
		default:
		}
		release()
		if err := awaitSnapshot(t, mutation); (!commit && !errors.Is(err, rollback)) || (commit && err != nil) {
			t.Fatalf("版本提交结果错误: %v", err)
		}
		mustBackup(t, awaitSnapshot(t, finished))
		paths := strings.Join(awaitSnapshot(t, fixed), "|")
		if strings.Contains(paths, "/v6") != commit || strings.Contains(paths, "/v1|") == commit {
			t.Fatalf("固定版本与回滚或驱逐结果不符: %s", paths)
		}
		assertWorkEmpty(t, dir)
	}
}

func TestSnapshotWaitsForPostCommitClear(t *testing.T) {
	st, svc, dir := newTestBackup(t)
	clear := dataclear.NewService(st, dir, svc.log)
	reached, hold, release := snapshotBarrier(t)
	clear.SetClearHooks(func(context.Context) error { return nil }, func(_ context.Context, cleared bool) {
		if cleared {
			hold()
		}
	})
	cleared := make(chan error, 1)
	go func() { cleared <- clear.ClearAll(t.Context(), dataclear.ConfirmWordReset) }()
	awaitSnapshot(t, reached)
	var n int
	mustBackup(t, st.DB().QueryRow(`SELECT count(*) FROM versions`).Scan(&n))
	if n != 0 {
		t.Fatal("屏障应在数据库提交之后")
	}
	icon := filepath.Join(dir, "public/site/icon.png")
	if _, err := os.Stat(icon); err != nil {
		t.Fatalf("屏障应在文件清理之前: %v", err)
	}
	consume := func(_ context.Context, _ FixedSnapshot) error { t.Error("清理尚未完成"); return nil }
	svc.drainLimit = 20 * time.Millisecond
	if err := svc.WithSnapshot(t.Context(), Online, consume); !errors.Is(err, ErrDrainTimeout) {
		t.Fatalf("排空超时响应错误: %v", err)
	}
	assertWorkEmpty(t, dir)
	release()
	mustBackup(t, awaitSnapshot(t, cleared))
	mustBackup(t, svc.WithSnapshot(t.Context(), Online, func(ctx context.Context, snap FixedSnapshot) error {
		if len(snap.files.files) != 0 {
			t.Errorf("清空后仍引用业务文件: %v", snap.files.files)
		}
		return snap.managed.VerifyCandidate(ctx, snap.work.root)
	}))
	assertWorkEmpty(t, dir)
}

func TestSnapshotOldIconRemediationAndCopy(t *testing.T) {
	for _, reset := range []bool{false, true} {
		st, svc, dir := newTestBackup(t)
		cfg := config.NewService(st, svc.log)
		admin := config.NewAdminService(cfg, st, nil, dir, "prod", svc.log, nil)
		name := filepath.Join(dir, "public/site/icon.png")
		mustBackup(t, os.WriteFile(name, []byte("<html>旧图标"), 0o644))
		err := svc.WithSnapshot(t.Context(), Maintenance, func(context.Context, FixedSnapshot) error {
			t.Error("图标类型不符时开始归档")
			return nil
		})
		if !errors.Is(err, config.ErrSiteIconTypeMismatch) || !strings.Contains(PublicError(err), "替换站点图标或恢复默认图标") {
			t.Fatalf("修正提示缺失: %v / %s", err, PublicError(err))
		}
		assertWorkEmpty(t, dir)
		if reset {
			mustBackup(t, admin.DeleteSiteIcon(t.Context()))
		} else {
			mustBackup(t, admin.SaveSiteInfo(t.Context(), "原图标", strings.NewReader("\x89PNG\r\n\x1a\n原图标"), "icon.png"))
		}
		mustBackup(t, svc.WithSnapshot(t.Context(), Maintenance, func(ctx context.Context, snap FixedSnapshot) error {
			if snap.SnapshotAt.IsZero() || snap.SnapshotAt.After(snap.ResumedAt) || snap.ResumedAt.After(time.Now()) {
				t.Errorf("固定与恢复计时异常: %v %v", snap.SnapshotAt, snap.ResumedAt)
			}
			if reset {
				if _, err := snap.work.root.Stat("public/site/icon.png"); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("默认图标不应加入业务文件: %v", err)
				}
				return nil
			}
			// 归档期间同一路径的原地覆盖已获准入，副本仍持有快照时字节。
			if err := admin.SaveSiteInfo(ctx, "新图标", strings.NewReader("\x89PNG\r\n\x1a\n新图标"), "icon.png"); err != nil {
				return err
			}
			icon, err := snap.work.root.ReadFile("public/site/icon.png")
			if err == nil && !strings.HasSuffix(string(icon), "原图标") {
				t.Errorf("快照图标被原地覆写: %q", icon)
			}
			return err
		}))
		assertWorkEmpty(t, dir)
	}
}

func TestSnapshotShutdownCancelsSlotAndResumesBusiness(t *testing.T) {
	st, svc, dir := newTestBackup(t)
	ctx, release, err := st.Admission().Business(t.Context())
	mustBackup(t, err)
	defer release()
	done := make(chan error, 1)
	go func() {
		done <- svc.WithSnapshot(t.Context(), Maintenance, func(context.Context, FixedSnapshot) error { return io.ErrUnexpectedEOF })
	}()
	awaitSnapshot(t, admission.DrainSignal(ctx))
	if err := svc.WithSnapshot(t.Context(), Online, func(context.Context, FixedSnapshot) error { return nil }); !errors.Is(err, ErrBusy) {
		t.Fatalf("第二个作业应冲突: %v", err)
	}
	awaitSnapshot(t, svc.Stop())
	if err := awaitSnapshot(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("退出没有取消快照: %v", err)
	}
	assertWorkEmpty(t, dir)
	_, businessDone, err := st.Admission().Business(t.Context())
	mustBackup(t, err)
	businessDone()
	if err := svc.WithSnapshot(t.Context(), Online, func(context.Context, FixedSnapshot) error { return nil }); !errors.Is(err, ErrStopped) {
		t.Fatalf("服务退出后仍接收作业: %v", err)
	}
}

func TestOnlineSnapshotCoordinatesSwitchInstallerAndUserCascade(t *testing.T) {
	st, svc, dir := newTestBackup(t)
	ctx := t.Context()
	versions := version.NewService(st, dir, svc.log)
	platforms := platform.NewService(st, dir, versions, svc.log)
	tokens := token.NewService(st, svc.log)
	cfg := config.NewService(st, svc.log)
	users := user.NewAdminService(st, user.NewService(st, cfg, svc.log), tokens, nil, cfg, versions, svc.log)
	customs := custom.NewService(st, versions, tokens, svc.log)
	rules := rule.NewService(st, versions, tokens, subscription.NewService(st, versions, svc.log), svc.log)
	backupExec(t, st.DB(), `INSERT INTO users (id, username, user_source) VALUES (7, 'snapshot-user', 'local')`)
	personal, err := customs.Upsert(ctx, 7, 1, version.BytesContent("个人订阅"))
	mustBackup(t, err)
	second, _, err := versions.CreateVersion(ctx, version.OwnerSubscription, 1, version.BytesContent("第二版"), version.CreateOptions{})
	mustBackup(t, err)
	body := bytes.Repeat([]byte("abcd"), (2*copyCheckBytes+64)/4)
	installers, err := platforms.UploadInstaller(ctx, 1, bytes.NewReader(body), "sample.zip")
	mustBackup(t, err)
	installer := installers[0].File
	writes := []func(context.Context) error{
		func(ctx context.Context) error {
			return versions.SwitchVersion(ctx, version.OwnerSubscription, 1, second.No)
		},
		func(ctx context.Context) error { return platforms.DeleteInstallerFile(ctx, 1, installer) },
		func(ctx context.Context) error { return users.Delete(ctx, 8, 7) },
	}
	svc.SetCredentialCheck(func() func(context.Context, *sql.DB) (bool, error) {
		deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := rules.Create(deadline, "新建空规则", "empty-rule", "shadowrocket", nil, nil); err != nil {
			t.Errorf("在线阶段纯数据库写入失败: %v", err)
		}
		for i, write := range writes {
			deadline, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
			err := write(deadline)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("固定阶段的文件变更 %d 未等待恢复: %v", i, err)
			}
		}
		return nil
	})
	mustBackup(t, svc.WithSnapshot(ctx, Online, func(ctx context.Context, snap FixedSnapshot) error {
		for _, write := range writes {
			if err := write(ctx); err != nil {
				return err
			}
		}
		fixedInstaller, err := snap.work.root.ReadFile("public/installers/" + installer)
		if err != nil || !bytes.Equal(body, fixedInstaller) {
			t.Errorf("删除源安装包后固定字节不一致: %v", err)
		}
		db, err := sql.Open("sqlite", filepath.Join(snap.work.root.Name(), "app.db"))
		if err != nil {
			return err
		}
		defer db.Close()
		var current, foundPersonal int64
		if err := db.QueryRow(`SELECT current_version FROM subscriptions WHERE id = 1`).Scan(&current); err != nil || current != 1 {
			t.Errorf("副本所见的当前版本不一致: %d %v", current, err)
		}
		if err := db.QueryRow(`SELECT id FROM custom_subscriptions WHERE user_id = 7`).Scan(&foundPersonal); err != nil || foundPersonal != personal.ID {
			t.Errorf("删除源用户后副本的个人订阅丢失: %d %v", foundPersonal, err)
		}
		return snap.managed.VerifyCandidate(ctx, snap.work.root)
	}))
	assertWorkEmpty(t, dir)
}
