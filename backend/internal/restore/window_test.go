package restore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/dataclear"
	"vpn-sub/internal/proxytrust"
	"vpn-sub/internal/setup"
	"vpn-sub/internal/store"
	"vpn-sub/internal/user"
	"vpn-sub/migrations"
)

const testAudience = "https://restore.example.org/vpn"

func newWindowTarget(t *testing.T, dir string) (*Window, *config.Service) {
	t.Helper()
	lg := slog.New(slog.DiscardHandler)
	st, err := store.Open(dir, "app-prod.db", store.WithLogger(lg))
	must(t, err)
	t.Cleanup(func() { must(t, st.Close()) })
	must(t, st.Migrate(t.Context(), migrations.FS))
	cfg := config.NewService(st, lg)
	must(t, cfg.Set(t.Context(), config.KeyAppMode, "prod"))
	return NewWindow(st, backup.NewService(st, dir, "prod", lg), dir, "prod", lg), cfg
}

func TestRestoreWindowEmptyTargets(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
		file string
		want bool
	}{
		{name: "fresh", want: true},
		{name: "sqlite stats", sql: "ANALYZE", want: true},
		{name: "empty directory", file: "contents/empty/", want: true},
		{name: "configured without user", sql: "INSERT INTO system_config(key,value) VALUES ('configured','true')"},
		{name: "empty mode marker", sql: "UPDATE system_config SET value=NULL WHERE key='app_mode'"},
		{name: "modified preset", sql: "UPDATE proxy_groups SET enabled=0 WHERE id=1"},
		{name: "removed preset", sql: "DELETE FROM proxy_groups WHERE id=1"},
		{name: "business settings", sql: "INSERT INTO provider_traffic_settings(id,enabled,home_enabled) VALUES (1,0,0)"},
		{name: "unsupported schema", sql: "CREATE TABLE extra(a TEXT)"},
		{name: "unsupported version", sql: "INSERT INTO schema_migrations(version) VALUES (999)"},
		{name: "unknown root file", file: "existing.dat"},
		{name: "public residue", file: "public/installers/old.apk"},
		{name: "version residue", file: "contents/old"},
		{name: "unresolved private file", file: ".restore/switch.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			w, _ := newWindowTarget(t, dir)
			if tc.sql != "" {
				execFixture(t, w.store, tc.sql)
			}
			if tc.file != "" {
				name := filepath.Join(dir, tc.file)
				if tc.file[len(tc.file)-1] == '/' {
					must(t, os.MkdirAll(name, 0o700))
				} else {
					must(t, os.MkdirAll(filepath.Dir(name), 0o700))
					must(t, os.WriteFile(name, []byte("retain"), 0o600))
				}
			}
			_, err := w.command(t.Context(), "open")
			if tc.want && err != nil || !tc.want && !errors.Is(err, store.ErrSetupData) {
				t.Fatalf("开窗结果: %v", err)
			}
			if !tc.want && tc.file != "" {
				got, err := os.ReadFile(filepath.Join(dir, tc.file))
				must(t, err)
				if string(got) != "retain" {
					t.Fatal("冲突检查改动了原文件")
				}
			}
		})
	}
	t.Run("clear", func(t *testing.T) {
		w, cfg := newWindowTarget(t, t.TempDir())
		trust, err := proxytrust.Parse("off", "")
		must(t, err)
		req := httptest.NewRequest("POST", "https://restore.example.org", nil)
		must(t, setup.NewService(w.store, cfg, w.log, trust).CompleteQuickStart(t.Context(), req))
		clearService := dataclear.NewService(w.store, w.dataDir, w.log)
		must(t, clearService.ClearAll(t.Context(), dataclear.ConfirmWordReset))
		_, err = w.command(t.Context(), "open")
		must(t, err)
	})
}

func TestRestoreWindowAuthorizationLifecycle(t *testing.T) {
	w, _ := newWindowTarget(t, t.TempDir())
	now := time.Now().UTC()
	w.now = func() time.Time { return now }
	code, err := w.command(t.Context(), "open")
	must(t, err)
	now = now.Add(codeTTL)
	_, err = w.Authorize(t.Context(), code, testAudience, "expired")
	if !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("过期操作码: %v", err)
	}
	code, err = w.command(t.Context(), "issue")
	must(t, err)
	var wg sync.WaitGroup
	type exchange struct {
		grant Grant
		err   error
	}
	outcomes := make(chan exchange, 8)
	for i := range cap(outcomes) {
		wg.Go(func() {
			g, err := w.Authorize(t.Context(), code, testAudience, fmt.Sprint(i))
			outcomes <- exchange{g, err}
		})
	}
	wg.Wait()
	close(outcomes)
	var grant Grant
	for result := range outcomes {
		if result.err == nil {
			if grant.Value != "" {
				t.Fatal("操作码被重复兑换")
			}
			grant = result.grant
		} else if !errors.Is(result.err, ErrOperationAuth) {
			t.Fatal(result.err)
		}
	}
	if grant.Value == "" {
		t.Fatal("没有成功兑换")
	}
	first, err := w.Status(t.Context(), grant.Value, testAudience)
	must(t, err)
	if first.State != string(authorized) || first.ID == "" || first.UploadLimit == 0 {
		t.Fatalf("首次授权状态: %+v", first)
	}
	data, err := os.ReadFile(filepath.Join(w.dataDir, ".restore", controlDirectory, recordName))
	must(t, err)
	if bytes.Contains(data, []byte(grant.Value)) || bytes.Contains(data, []byte(code)) {
		t.Fatal("操作记录出现凭据原值")
	}
	w = reopenTestWindow(w)
	_, err = w.Authorize(t.Context(), code, testAudience, "replay")
	if !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("重启后可重放: %v", err)
	}
	_, err = w.Status(t.Context(), grant.Value, "https://other.example.org/vpn")
	if !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("跨入口授权: %v", err)
	}
	other, _ := newWindowTarget(t, t.TempDir())
	_, err = other.command(t.Context(), "open")
	must(t, err)
	_, err = other.Status(t.Context(), grant.Value, testAudience)
	if !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("跨目标授权: %v", err)
	}
	code, err = w.command(t.Context(), "reauthorize")
	must(t, err)
	_, err = w.Status(t.Context(), grant.Value, testAudience)
	if !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("重新授权后旧凭据仍生效: %v", err)
	}
	grant, err = w.Authorize(t.Context(), code, testAudience, "renewed")
	must(t, err)
	second, err := w.Status(t.Context(), grant.Value, testAudience)
	must(t, err)
	if second.ID != first.ID {
		t.Fatal("重新授权分配了其他操作")
	}
	now = now.Add(windowTTL)
	terminal, err := w.Status(t.Context(), grant.Value, testAudience)
	must(t, err)
	if terminal.State != string(expired) || terminal.UploadLimit != 0 || terminal.ID != first.ID {
		t.Fatalf("过期后终态: %+v", terminal)
	}
	if err := w.Cancel(grant.Value, testAudience); !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("终态可变更: %v", err)
	}
	release, err := w.BeginInitialization()
	must(t, err)
	release()
	_, err = w.command(t.Context(), "open")
	must(t, err)
	w = reopenTestWindow(w)
	terminal, err = w.Status(t.Context(), grant.Value, testAudience)
	must(t, err)
	if terminal.State != string(expired) || terminal.ID != first.ID {
		t.Fatalf("重开后未保留过期终态: %+v", terminal)
	}
	now = now.Add(resultTTL)
	_, err = w.Status(t.Context(), grant.Value, testAudience)
	if !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("过期后仍可查询: %v", err)
	}
}

func reopenTestWindow(w *Window) *Window {
	next := NewWindow(w.store, w.backups, w.dataDir, w.mode, w.log)
	next.now = w.now
	return next
}

func TestRestoreWindowTerminalResultsSurviveReopen(t *testing.T) {
	w, _ := newWindowTarget(t, t.TempDir())
	ctx := t.Context()
	now := time.Now().UTC()
	w.now = func() time.Time { return now }
	open := func() (Grant, Status) {
		t.Helper()
		code, err := w.command(ctx, "open")
		must(t, err)
		grant, err := w.Authorize(ctx, code, testAudience, "operator")
		must(t, err)
		status, err := w.Status(ctx, grant.Value, testAudience)
		must(t, err)
		return grant, status
	}
	first, firstStatus := open()
	must(t, w.Cancel(first.Value, testAudience))
	root, err := openControl(w.dataDir, false)
	must(t, err)
	t.Cleanup(func() { must(t, root.Close()) })
	firstRecord, err := readWindow(root)
	must(t, err)
	// 模拟已经保存旧终态，尚未发布新窗口时中断。
	must(t, saveTerminalResult(root, firstRecord, now))
	code, err := w.command(ctx, "reauthorize")
	must(t, err)
	if _, err := w.Status(ctx, first.Value, testAudience); !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("废弃凭据从中断留下的归档重新生效: %v", err)
	}
	first, err = w.Authorize(ctx, code, testAudience, "operator")
	must(t, err)
	now = now.Add(time.Minute)
	second, secondStatus := open()
	_, err = w.command(ctx, "close")
	must(t, err)
	third, thirdStatus := open()
	w = reopenTestWindow(w)
	assertResult := func(grant Grant, id string) {
		t.Helper()
		status, err := w.Status(ctx, grant.Value, testAudience)
		must(t, err)
		if status.ID != id || status.State != string(canceled) || status.UploadLimit != 0 || status.Addresses != nil {
			t.Fatalf("终态结果错误: %+v", status)
		}
	}
	now = now.Add(resultTTL - time.Minute - time.Nanosecond)
	assertResult(first, firstStatus.ID)
	assertResult(second, secondStatus.ID)
	if _, err := w.Status(ctx, first.Value, "https://restore.example.org/another"); !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("其他入口可以读取已关闭窗口: %v", err)
	}
	if err := w.CheckCommit(ctx, second.Value, testAudience); !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("旧窗口可以提交: %v", err)
	}
	if err := w.Cancel(first.Value, testAudience); !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("旧窗口可以取消当前操作: %v", err)
	}
	status, err := w.Status(ctx, third.Value, testAudience)
	must(t, err)
	if status.ID != thirdStatus.ID || status.State != string(authorized) {
		t.Fatalf("当前操作受旧窗口查询影响: %+v", status)
	}
	now = now.Add(time.Nanosecond)
	if _, err := w.Status(ctx, first.Value, testAudience); !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("超过 30 分钟仍能读取终态: %v", err)
	}
	_, err = scanTerminalResults(root, now, nil)
	must(t, err)
	if _, err := root.Lstat(resultPrefix + firstRecord.ID + resultSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("已到期的终态文件未清除: %v", err)
	}
	assertResult(second, secondStatus.ID)
}

func TestRestoreWindowReopenDoesNotReviveRevokedResult(t *testing.T) {
	w, _ := newWindowTarget(t, t.TempDir())
	ctx := t.Context()
	code, err := w.command(ctx, "open")
	must(t, err)
	grant, err := w.Authorize(ctx, code, testAudience, "operator")
	must(t, err)
	must(t, w.Cancel(grant.Value, testAudience))
	root, err := openControl(w.dataDir, false)
	must(t, err)
	t.Cleanup(func() { must(t, root.Close()) })
	current, err := readWindow(root)
	must(t, err)
	must(t, saveTerminalResult(root, current, w.now()))
	_, err = w.command(ctx, "reauthorize")
	must(t, err)
	// 旧归档来自一次未完成的开窗，新操作码尚未兑换即再次开窗。
	_, err = w.command(ctx, "open")
	must(t, err)
	w = reopenTestWindow(w)
	if _, err := w.Status(ctx, grant.Value, testAudience); !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("旧归档使已撤销的凭据复活: %v", err)
	}
}

func TestRestoreWindowUploadRestartAndCommitRecheck(t *testing.T) {
	ctx := t.Context()
	source, _, dir := newRestoreSource(t, migrations.FS)
	payload := prepareRetryArchiveBytes(t, source, dir)
	w, _ := newWindowTarget(t, t.TempDir())
	code, err := w.command(ctx, "open")
	must(t, err)
	grant, err := w.Authorize(ctx, code, testAudience, "operator")
	must(t, err)
	body := func(data []byte) func(context.Context) (io.Reader, func()) {
		return func(context.Context) (io.Reader, func()) { return bytes.NewReader(data), func() {} }
	}
	err = w.Upload(ctx, grant.Value, testAudience, "operator", 1<<30+1, "", body(nil))
	if !errors.Is(err, backup.ErrArchiveLimit) {
		t.Fatalf("上传过大: %v", err)
	}
	err = w.Upload(ctx, grant.Value, testAudience, "operator", -1, "", body([]byte("invalid")))
	if !errors.Is(err, backup.ErrArchiveInvalid) {
		t.Fatalf("上传损坏: %v", err)
	}
	must(t, w.Upload(ctx, grant.Value, testAudience, "operator", int64(len(payload)), "", body(payload)))
	err = w.Upload(ctx, grant.Value, testAudience, "operator", int64(len(payload)), "", body(payload))
	if !errors.Is(err, ErrOperationRate) {
		t.Fatalf("上传限流: %v", err)
	}
	w = reopenTestWindow(w)
	status, err := w.Status(ctx, grant.Value, testAudience)
	must(t, err)
	if status.State != string(CandidateReadyToCommit) {
		t.Fatalf("重启后候选丢失: %+v", status)
	}
	must(t, w.Adjust(ctx, grant.Value, testAudience, config.RestoreAddressChange{FrontendURL: "https://changed.example.org"}))
	w = reopenTestWindow(w)
	status, err = w.Status(ctx, grant.Value, testAudience)
	must(t, err)
	if status.Addresses == nil || status.Addresses.FrontendURL != "https://changed.example.org" {
		t.Fatalf("重启后修正丢失: %+v", status)
	}
	if err := w.CheckCommit(ctx, grant.Value, testAudience); !errors.Is(err, ErrSwitchUnavailable) {
		t.Fatalf("空目标提交重查: %v", err)
	}
	residue := filepath.Join(w.dataDir, "unexpected")
	w.mu.Lock()
	rechecking, rechecked := make(chan struct{}), make(chan error, 1)
	go func() {
		close(rechecking)
		rechecked <- w.CheckCommit(ctx, grant.Value, testAudience)
	}()
	<-rechecking
	writeErr := os.WriteFile(residue, []byte("keep"), 0o600)
	w.mu.Unlock()
	must(t, writeErr)
	if err := <-rechecked; !errors.Is(err, store.ErrSetupData) {
		t.Fatalf("提交未重新检查业务卷: %v", err)
	}
	must(t, w.Cancel(grant.Value, testAudience))
	status, err = w.Status(ctx, grant.Value, testAudience)
	must(t, err)
	if status.State != string(canceled) || status.UploadLimit != 0 {
		t.Fatalf("取消后状态: %+v", status)
	}
	if _, err := os.Stat(filepath.Join(w.dataDir, ".restore", controlDirectory, transferName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("取消后私有候选未清理: %v", err)
	}
}

func TestRestoreWindowWaitsForFirstRegistration(t *testing.T) {
	w, cfg := newWindowTarget(t, t.TempDir())
	release, err := w.BeginInitialization()
	must(t, err)
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		close(started)
		_, err := w.command(t.Context(), "open")
		done <- err
	}()
	<-started
	_, err = user.NewService(w.store, cfg, w.log).Register(t.Context(), "local", "local@example.org", "test-only-password")
	release()
	must(t, err)
	if err := <-done; !errors.Is(err, store.ErrSetupData) {
		t.Fatalf("开窗越过首账号写入: %v", err)
	}
}

func TestRestoreWindowWaitsForSetupAndClear(t *testing.T) {
	for _, action := range []string{"quickstart", "oidc", "clear"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			w, cfg := newWindowTarget(t, t.TempDir())
			trust, err := proxytrust.Parse("off", "")
			must(t, err)
			req := httptest.NewRequest("POST", "https://restore.example.org", nil)
			setupSvc := setup.NewService(w.store, cfg, w.log, trust)
			if action == "clear" {
				must(t, setupSvc.CompleteQuickStart(ctx, req))
				must(t, os.Mkdir(filepath.Join(w.dataDir, "public"), 0o700))
				must(t, os.WriteFile(filepath.Join(w.dataDir, "public", "clear.fixture"), nil, 0o600))
			}
			release, err := w.BeginInitialization()
			must(t, err)
			started, done := make(chan struct{}), make(chan error, 1)
			go func() {
				close(started)
				_, err := w.command(ctx, "open")
				done <- err
			}()
			<-started
			switch action {
			case "quickstart":
				err = setupSvc.CompleteQuickStart(ctx, req)
			case "oidc":
				err = setupSvc.CompleteOidcSetup(ctx, req, "generic", func(tx *sql.Tx) error {
					return cfg.SetTx(ctx, tx, "oidc_provider_type", "generic")
				})
			case "clear":
				err = dataclear.NewService(w.store, w.dataDir, w.log).ClearAll(ctx, dataclear.ConfirmWordReset)
			}
			release()
			must(t, err)
			err = <-done
			if action == "clear" {
				must(t, err)
			} else if !errors.Is(err, store.ErrSetupData) {
				t.Fatalf("开窗越过 %s 的初始化写入: %v", action, err)
			}
		})
	}
}

func TestRestoreWindowRecordFailuresAndUnresolvedSwitch(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	w, _ := newWindowTarget(t, dir)
	now := time.Now().UTC()
	w.now = func() time.Time { return now }
	w.mode = "dev"
	if _, err := w.command(ctx, "open"); !errors.Is(err, ErrWindowUnavailable) {
		t.Fatalf("Dev 可开窗: %v", err)
	}
	w.mode = "prod"
	code, err := w.command(ctx, "open")
	must(t, err)
	base := filepath.Join(dir, ".restore", controlDirectory)
	obstacle := filepath.Join(base, recordNext)
	must(t, os.Mkdir(obstacle, 0o700))
	must(t, os.WriteFile(filepath.Join(obstacle, "obstacle"), nil, 0o600))
	if _, err := w.Authorize(ctx, code, testAudience, "exchange"); err == nil {
		t.Fatal("持久写入失败仍交付授权")
	}
	must(t, os.RemoveAll(obstacle))
	w = reopenTestWindow(w)
	grant, err := w.Authorize(ctx, code, testAudience, "exchange")
	must(t, err)
	must(t, os.Chmod(base, 0o500))
	if _, err := w.BeginInitialization(); !errors.Is(err, ErrWindowRecord) {
		t.Fatalf("私有目录权限异常仍进入初始化: %v", err)
	}
	must(t, os.Chmod(base, 0o700))
	root, err := openControl(dir, false)
	must(t, err)
	defer func() { must(t, root.Close()) }()
	record, err := readWindow(root)
	must(t, err)
	record.Phase = receiving
	must(t, writeWindow(root, record))
	must(t, root.Mkdir(transferName, 0o700))
	w = reopenTestWindow(w)
	status, err := w.Status(ctx, grant.Value, testAudience)
	must(t, err)
	if status.State != string(authorized) || status.Error == "" {
		t.Fatalf("重启未将中断上传恢复为可重试状态: %+v", status)
	}
	record.Phase = switching
	must(t, writeWindow(root, record))
	now = now.Add(windowTTL + time.Minute)
	if _, err := w.command(ctx, "open"); !errors.Is(err, ErrWindowBusy) {
		t.Fatalf("未决切换允许开窗: %v", err)
	}
	if _, err := w.command(ctx, "close"); !errors.Is(err, ErrWindowBusy) {
		t.Fatalf("未决切换允许跳过收尾: %v", err)
	}
	if _, err := w.BeginInitialization(); !errors.Is(err, ErrWindowBusy) {
		t.Fatalf("切换中过期允许初始化: %v", err)
	}
	must(t, root.WriteFile(recordName, []byte("{broken"), 0o600))
	if _, err := w.command(ctx, "open"); !errors.Is(err, ErrWindowRecord) {
		t.Fatalf("损坏记录可开窗: %v", err)
	}
	data, err := root.ReadFile(recordName)
	must(t, err)
	if string(data) != "{broken" {
		t.Fatal("损坏记录未保留")
	}
}

func TestRestoreWindowCancelActiveUpload(t *testing.T) {
	ctx := t.Context()
	w, _ := newWindowTarget(t, t.TempDir())
	code, err := w.command(ctx, "open")
	must(t, err)
	grant, err := w.Authorize(ctx, code, testAudience, "authorize")
	must(t, err)
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- w.Upload(ctx, grant.Value, testAudience, "upload", -1, "", func(ctx context.Context) (io.Reader, func()) {
			close(started)
			return blockedUpload{ctx}, func() {}
		})
	}()
	<-started
	status, err := w.Status(ctx, grant.Value, testAudience)
	must(t, err)
	if status.State != string(receiving) {
		t.Fatalf("未展示接收状态: %+v", status)
	}
	if err := w.Upload(ctx, grant.Value, testAudience, "other", -1, "", nil); !errors.Is(err, ErrOperationState) {
		t.Fatalf("并发上传未拒绝: %v", err)
	}
	must(t, w.Cancel(grant.Value, testAudience))
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("取消未结束在途上传: %v", err)
	}
	status, err = w.Status(ctx, grant.Value, testAudience)
	must(t, err)
	if status.State != string(canceled) {
		t.Fatalf("在途上传覆盖终态: %+v", status)
	}
}

type blockedUpload struct{ ctx context.Context }

func (r blockedUpload) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}
