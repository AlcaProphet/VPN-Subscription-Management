package restore

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"vpn-sub/internal/auth"
	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/download"
	"vpn-sub/internal/oidc"
	"vpn-sub/internal/store"
	"vpn-sub/internal/user"
	"vpn-sub/internal/version"
	"vpn-sub/migrations"
)

func TestPrepareCandidatePreservesSchedulePasswordAndRenewsGeneration(t *testing.T) {
	st, cfg, source := newRestoreSource(t, migrations.FS)
	ctx, logger := t.Context(), slog.New(slog.DiscardHandler)
	svc := backup.NewService(st, source, "prod", logger)
	password := "synthetic-scheduled-secret"
	plan := backup.SchedulePlan{Enabled: true, Cron: "30 1 * * *", Timezone: "America/New_York", RetentionDays: 7, Envelope: backup.AgeV1}
	must(t, backup.NewSchedule(st, cfg, backup.NewJobs(svc, "")).Save(ctx, backup.ScheduleUpdate{SchedulePlan: plan, Password: &password}))
	type storedSchedule struct {
		backup.SchedulePlan
		Generation string `json:"generation"`
		Ciphertext string `json:"password_ciphertext"`
	}
	read := func(cfg *config.Service) storedSchedule {
		t.Helper()
		raw, err := cfg.Get(ctx, config.KeyBackupSchedule)
		must(t, err)
		var settings storedSchedule
		must(t, json.Unmarshal([]byte(raw), &settings))
		return settings
	}
	before := read(cfg)
	seen := map[string]bool{before.Generation: true}
	for _, envelope := range []backup.Envelope{backup.PlainGzip, backup.AgeV1} {
		t.Run(string(envelope), func(t *testing.T) {
			archive, _ := extractFixture(t, st, source, envelope)
			candidate, _, err := Prepare(t.Context(), archive)
			must(t, err)
			target := openPreparedTestStore(t, candidate)
			targetCfg := config.NewService(target, logger)
			restored := read(targetCfg)
			key, err := targetCfg.GetSigningKey(t.Context())
			must(t, err)
			plain, err := config.Decrypt(restored.Ciphertext, key)
			must(t, err)
			pending, err := store.TakeoverPending(t.Context(), target.DB())
			must(t, err)
			if restored.SchedulePlan != plan || restored.Ciphertext != before.Ciphertext || string(plain) != password || seen[restored.Generation] || !pending {
				t.Fatal("候选应保留计划和业务密文，更新判重代次并等待接管")
			}
			seen[restored.Generation] = true
		})
	}
}

func TestPrepareCandidateSessionIsolation(t *testing.T) {
	for _, name := range []string{"随机密钥一", "随机密钥二", "非文本密钥"} {
		t.Run(name, func(t *testing.T) {
			st, cfg, source := newRestoreSource(t, migrations.FS)
			ctx := t.Context()
			key := syntheticKey
			if name != "非文本密钥" {
				key = make([]byte, 32)
				_, err := rand.Read(key)
				must(t, err)
				if name == "随机密钥二" {
					// 已恢复站点再次备份时，下一次恢复同样更换代次。
					must(t, st.TxImmediate(ctx, func(tx *sql.Tx) error {
						return cfg.RenewSessionGenerationTx(ctx, tx)
					}))
				}
			}
			must(t, cfg.Set(ctx, config.KeySigningKey, string(key)))
			must(t, cfg.Set(ctx, "smtp_password", "synthetic-mail-password"))
			ciphertext, err := cfg.GetRaw(ctx, "smtp_password")
			must(t, err)
			logger := slog.New(slog.DiscardHandler)
			sourceAuth := auth.NewService(cfg, nil, logger)
			rawSession, err := jwt.NewWithClaims(jwt.SigningMethodHS256, auth.Claims{
				RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))},
				UserID:           1,
			}).SignedString(key)
			must(t, err)
			if name != "随机密钥二" {
				_, err := sourceAuth.Parse(ctx, rawSession)
				must(t, err)
			}
			sourceSession, _, err := sourceAuth.Issue(ctx, 1, 0, auth.SessionNoRemember)
			must(t, err)
			_, err = sourceAuth.Parse(ctx, sourceSession)
			must(t, err)

			var authenticators []*auth.Service
			var targetSessions []string
			for range 2 {
				archive, _ := extractFixture(t, st, source, backup.PlainGzip)
				candidate, status, err := Prepare(ctx, archive)
				must(t, err)
				if status.State != CandidateReadyToCommit || status.AuthRevision == "" {
					t.Fatalf("候选状态错误: %+v", status)
				}
				target := openPreparedTestStore(t, candidate)
				targetCfg := config.NewService(target, logger)
				original, err := targetCfg.GetSigningKey(ctx)
				must(t, err)
				password, err := targetCfg.Get(ctx, "smtp_password")
				must(t, err)
				targetCiphertext, err := targetCfg.GetRaw(ctx, "smtp_password")
				must(t, err)
				users := user.NewService(target, targetCfg, logger)
				u, err := users.Login(ctx, "admin@example.org", "synthetic-password")
				must(t, err)
				if !bytes.Equal(original, key) || password != "synthetic-mail-password" || targetCiphertext != ciphertext || u.ID != 1 || u.Role != "admin" {
					t.Fatal("候选的业务密钥、业务密文或原账号发生变化")
				}
				login := auth.NewService(targetCfg, users, logger)
				assertRejectSessions(t, login, sourceSession, rawSession)
				token, _, err := login.Issue(ctx, u.ID, u.CredentialVersion, auth.SessionNoRemember)
				must(t, err)
				claims, err := login.Parse(ctx, token)
				must(t, err)
				if claims.UserID != u.ID {
					t.Fatal("候选会话的用户归属错误")
				}
				assertRejectSessions(t, sourceAuth, token)
				authenticators = append(authenticators, login)
				targetSessions = append(targetSessions, token)
			}
			assertRejectSessions(t, authenticators[0], targetSessions[1])
			assertRejectSessions(t, authenticators[1], targetSessions[0])
		})
	}
}

func TestPrepareCandidateShortLivedStateAndDownloads(t *testing.T) {
	st, _, source := newRestoreSource(t, migrations.FS)
	ctx := t.Context()
	execFixture(t, st, `
		INSERT INTO password_reset_tokens(token,user_id,expires_at) VALUES ('old-reset',1,'2099-12-31');
		INSERT INTO oidc_states(state,code_verifier,intent) VALUES ('old-state','synthetic-verifier','login');
		INSERT INTO oidc_login_tickets(ticket,session_token,expires_at) VALUES ('old-ticket','synthetic-session','2099-12-31');
		INSERT INTO rule_pools(id,name,last_synced_at,sync_status) VALUES (1,'synthetic-pool','2026-01-01','running'),(2,'finished-pool','2026-01-01','succeeded');
		INSERT INTO pool_sync_tasks(id,pool_id,status,finished_at) VALUES (1,1,'succeeded','2026-01-01'),(2,1,'running',NULL);
		INSERT INTO rule_pool_sources(id,pool_id,kind,sort_order) VALUES (1,1,'manual',0);
		INSERT INTO pool_source_snapshots(id,source_id,status) VALUES (1,1,'active'),(2,1,'pending');
		UPDATE rule_pool_sources SET active_snapshot_id=1,pending_snapshot_id=2 WHERE id=1;
		INSERT INTO mail_result_logs(kind,source,user_id,recipient_masked,result,recorded_at)
			VALUES ('password_reset','public_forgot',1,'a***@example.org','accepted','2026-01-01');
		INSERT INTO custom_subscriptions(id,slug,user_id,platform_id) VALUES (1,'synthetic-custom',1,1);
		INSERT INTO share_subscriptions(id,slug,name) VALUES (1,'synthetic-share','synthetic-share');
		INSERT INTO rules(id,slug,name) VALUES (1,'synthetic-rule','synthetic-rule');
		INSERT INTO download_tokens(token,user_id,platform_id,custom_sub_id) VALUES ('keep-download',1,1,1);
		INSERT INTO share_tokens(token,share_id) VALUES ('keep-share',1);
		INSERT INTO rule_tokens(token,rule_id) VALUES ('keep-rule',1);`)
	logger := slog.New(slog.DiscardHandler)
	srcVersions := version.NewService(st, source, logger)
	for _, kind := range []version.OwnerType{version.OwnerCustom, version.OwnerShare, version.OwnerRule} {
		for _, body := range []string{"historical content", "current content"} {
			_, _, err := srcVersions.CreateVersion(ctx, kind, 1, version.TextContent{Text: []byte(body), Name: "synthetic.txt"}, version.CreateOptions{Activate: true})
			must(t, err)
		}
	}
	archive, _ := extractFixture(t, st, source, backup.PlainGzip)
	candidate, status, err := Prepare(ctx, archive)
	must(t, err)
	for _, kind := range []string{"custom", "share", "rule"} {
		pointer, err := candidate.Root().Readlink("contents/" + kind + "/1/current")
		must(t, err)
		if pointer != "v2" {
			t.Fatalf("当前指针错误: %q", pointer)
		}
	}
	target := openPreparedTestStore(t, candidate)
	cfg := config.NewService(target, logger)
	for _, check := range []struct {
		query string
		want  int
	}{
		{`SELECT count(*) FROM password_reset_tokens`, 0},
		{`SELECT count(*) FROM oidc_states`, 0},
		{`SELECT count(*) FROM oidc_login_tickets`, 0},
		{`SELECT count(*) FROM mail_result_logs WHERE user_id=1 AND result='accepted'`, 1},
		{`SELECT count(*) FROM pool_sync_tasks WHERE id=1 AND status='succeeded' AND finished_at='2026-01-01'`, 1},
		{`SELECT count(*) FROM pool_sync_tasks WHERE id=2 AND status='failed' AND finished_at IS NOT NULL AND error LIKE '%中断%'`, 1},
		{`SELECT count(*) FROM rule_pools WHERE id=1 AND sync_status='failed' AND last_synced_at='2026-01-01' AND sync_error LIKE '%中断%'`, 1},
		{`SELECT count(*) FROM rule_pools WHERE id=2 AND sync_status='succeeded'`, 1},
		{`SELECT count(*) FROM rule_pool_sources WHERE active_snapshot_id=1 AND pending_snapshot_id=2`, 1},
		{`SELECT count(*) FROM pool_source_snapshots WHERE status IN ('active','pending')`, 2},
	} {
		var count int
		must(t, target.DB().QueryRowContext(ctx, check.query).Scan(&count))
		if count != check.want {
			t.Fatalf("结果不符合预期 %d != %d（%s）", count, check.want, check.query)
		}
	}
	for key, want := range map[string]string{config.KeyRecoveryTakeover: config.RecoveryPendingTakeover, config.KeyRestoreAuthRevision: status.AuthRevision} {
		got, err := cfg.Get(ctx, key)
		must(t, err)
		if got != want {
			t.Fatalf("候选标记 %s 不符: %q", key, got)
		}
	}
	var slug string
	must(t, target.DB().QueryRowContext(ctx, `SELECT slug FROM platforms WHERE id=1`).Scan(&slug))
	versions := version.NewService(target, candidate.Root().Name(), logger)
	history, err := versions.PreviewVersion(ctx, version.OwnerCustom, 1, 1)
	must(t, err)
	downloads := download.NewService(target, versions, cfg, logger)
	d, da, err := downloads.ResolveUserDownload(ctx, "keep-download", slug)
	must(t, err)
	s, sa, err := downloads.ResolveShare(ctx, "keep-share", "synthetic-share")
	must(t, err)
	r, ra, err := downloads.ResolveRule(ctx, "keep-rule", "synthetic-rule")
	must(t, err)
	if string(history) != "historical content" || da.UserID != 1 || da.ResourceID != 1 || sa.ResourceID != 1 || ra.ResourceID != 1 ||
		string(d.Content) != "current content" || string(s.Content) != "current content" || string(r.Content) != "current content" {
		t.Fatal("历史内容、当前内容或长期 Token 归属发生变化")
	}
	if _, _, err := downloads.ResolveUserDownload(ctx, "keep-download", "wrong-platform"); !errors.Is(err, download.ErrTokenInvalid) {
		t.Fatalf("跨平台 Token 应拒绝: %v", err)
	}
}

func TestPrepareCandidateAddressesAndOIDCTicket(t *testing.T) {
	st, cfg, source := newRestoreSource(t, migrations.FS)
	ctx := t.Context()
	const previousCallback = "https://old.example.org:8443" + config.OidcCallbackPath
	setOIDCOnlyFixture(t, st, cfg, previousCallback)
	archive, _ := extractFixture(t, st, source, backup.PlainGzip)
	candidate, status, err := Prepare(ctx, archive)
	must(t, err)
	assertOIDCAddresses(t, status, "https://site.example.org", "https://old.example.org:8443")
	repair, err := candidate.AdjustAddresses(ctx, config.RestoreAddressChange{FrontendURL: "https://new.example.org/proxy///"})
	must(t, err)
	assertOIDCAddresses(t, repair, "https://new.example.org/proxy", "https://old.example.org:8443")
	if repair.AuthRevision == status.AuthRevision {
		t.Fatal("修正地址后未更换认证修订")
	}
	_, err = candidate.AdjustAddresses(ctx, config.RestoreAddressChange{
		FrontendURL: "https://uncommitted.example.org", CallbackMode: config.RestoreCallbackExplicit,
		CallbackURL: "https://example.org/wrong?token=synthetic-private",
	})
	if !errors.Is(err, config.ErrRestoreAddresses) || strings.Contains(err.Error(), "synthetic-private") {
		t.Fatalf("无效独立回调未安全拒绝: %v", err)
	}
	readDB, err := store.OpenReadOnly(filepath.Join(candidate.Root().Name(), "app.db"))
	must(t, err)
	var savedRevision, frontend string
	must(t, readDB.QueryRowContext(ctx, `SELECT
		(SELECT value FROM system_config WHERE key=?), (SELECT value FROM system_config WHERE key=?)`,
		config.KeyRestoreAuthRevision, config.KeyFrontendURL).Scan(&savedRevision, &frontend))
	must(t, readDB.Close())
	if savedRevision != repair.AuthRevision || frontend != "https://new.example.org/proxy" {
		t.Fatal("失败的地址提交改变了持久状态")
	}
	derived, err := candidate.AdjustAddresses(ctx, config.RestoreAddressChange{CallbackMode: config.RestoreCallbackDerive})
	must(t, err)
	assertOIDCAddresses(t, derived, "https://new.example.org/proxy", "https://new.example.org/proxy")
	readDB, err = store.OpenReadOnly(filepath.Join(candidate.Root().Name(), "app.db"))
	must(t, err)
	var callbackKeyCount int
	must(t, readDB.QueryRowContext(ctx, `SELECT count(*) FROM system_config WHERE key=?`, config.KeyCallbackURL).Scan(&callbackKeyCount))
	must(t, readDB.Close())
	if callbackKeyCount != 0 {
		t.Fatal("重新推导后仍存有独立回调")
	}
	explicit, err := candidate.AdjustAddresses(ctx, config.RestoreAddressChange{
		CallbackMode: config.RestoreCallbackExplicit, CallbackURL: "https://callback.example.org" + config.OidcCallbackPath,
	})
	must(t, err)
	assertOIDCAddresses(t, explicit, "https://new.example.org/proxy", "https://callback.example.org")
	keep, err := candidate.AdjustAddresses(ctx, config.RestoreAddressChange{})
	must(t, err)
	assertOIDCAddresses(t, keep, "https://new.example.org/proxy", "https://old.example.org:8443")

	target := openPreparedTestStore(t, candidate)
	logger := slog.New(slog.DiscardHandler)
	targetCfg := config.NewService(target, logger)
	users := user.NewService(target, targetCfg, logger)
	authSvc := auth.NewService(targetCfg, users, logger)
	login := oidc.NewService(target, targetCfg, authSvc, users, "prod", logger)
	res, err := login.ResolveLogin(ctx, &oidc.Identity{Subject: "synthetic-bound-admin", Username: "synthetic-admin"})
	must(t, err)
	ticket, _, err := login.IssueLoginSessionForFlow(ctx, res.User.ID, res.User.CredentialVersion, res.FlowHash)
	must(t, err)
	session, err := login.ConsumeLoginTicket(ctx, ticket)
	must(t, err)
	_, err = authSvc.Parse(ctx, session)
	must(t, err)
	direct, _, err := login.IssueDirectSessionForFlow(ctx, res.User.ID, res.User.CredentialVersion, res.FlowHash)
	must(t, err)
	_, err = authSvc.Parse(ctx, direct)
	must(t, err)
	sourceAuth := auth.NewService(cfg, nil, logger)
	assertRejectSessions(t, sourceAuth, session, direct)
	if _, err := login.ConsumeLoginTicket(ctx, ticket); !errors.Is(err, oidc.ErrLoginTicketInvalid) {
		t.Fatalf("换票应仅成功一次: %v", err)
	}
}

func TestPrepareCandidateRepairAndSafeRetry(t *testing.T) {
	st, cfg, source := newRestoreSource(t, migrations.FS)
	ctx := t.Context()
	setOIDCOnlyFixture(t, st, cfg, "https://wrong.example.org/path?token=synthetic-private")
	archive, _ := extractFixture(t, st, source, backup.PlainGzip)
	candidate, status, err := Prepare(ctx, archive)
	must(t, err)
	if status.State != CandidateNeedsAddress || status.Addresses.CallbackURL != "" {
		t.Fatalf("旧回调应进入可修正状态: %+v", status)
	}
	repaired, err := candidate.AdjustAddresses(ctx, config.RestoreAddressChange{CallbackMode: config.RestoreCallbackDerive})
	must(t, err)
	assertOIDCAddresses(t, repaired, "https://site.example.org", "https://site.example.org")

	for _, state := range []string{"pending", "disabled"} {
		execFixture(t, st, `UPDATE users SET status=? WHERE id=1`, state)
		failed, target := extractFixture(t, st, source, backup.PlainGzip)
		workspace := failed.Root().Name()
		marker := filepath.Join(target, "app-prod.db")
		must(t, os.WriteFile(marker, []byte("setup-target"), 0o600))
		_, _, err := Prepare(ctx, failed)
		if !errors.Is(err, ErrNoAdmin) {
			t.Fatalf("非活跃管理员未被拒绝: %v", err)
		}
		if _, err := os.Stat(workspace); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("失败工作区未清理: %v", err)
		}
		body, err := os.ReadFile(marker)
		must(t, err)
		if string(body) != "setup-target" {
			t.Fatal("失败修改了目标数据")
		}
	}
}

func TestPrepareCandidateReadOnlyWriteFailureAndRetry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("仅用于无权写入只读文件的普通应用身份")
	}
	st, _, source := newRestoreSource(t, migrations.FS)
	ctx := t.Context()
	archive, target := extractFixture(t, st, source, backup.PlainGzip)
	workspace := archive.Root().Name()
	marker := filepath.Join(target, "app-prod.db")
	must(t, os.WriteFile(marker, []byte("setup-target"), 0o600))
	must(t, os.Chmod(filepath.Join(workspace, "app.db"), 0o400))
	if _, _, err := Prepare(ctx, archive); !errors.Is(err, backup.ErrCandidateStorage) {
		t.Fatalf("只读候选写入应失败: %v", err)
	}
	if _, err := os.Stat(workspace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("写入失败未撤销候选: %v", err)
	}
	archive, err := backup.NewService(nil, target, "prod", slog.New(slog.DiscardHandler)).ExtractArchive(
		ctx, bytes.NewReader(prepareRetryArchiveBytes(t, st, source)), "")
	must(t, err)
	t.Cleanup(func() { must(t, archive.Close()) })
	_, status, err := Prepare(ctx, archive)
	must(t, err)
	body, err := os.ReadFile(marker)
	must(t, err)
	if status.State != CandidateReadyToCommit || string(body) != "setup-target" {
		t.Fatal("重试应准备好候选并保留原目标")
	}
}

func prepareRetryArchiveBytes(t *testing.T, st *store.Store, source string) []byte {
	t.Helper()
	var archive []byte
	must(t, backup.NewService(st, source, "prod", slog.New(slog.DiscardHandler)).WithArchive(
		t.Context(), backup.Online, "", "synthetic", backup.PlainGzip, "",
		func(_ context.Context, _ backup.Manifest, path string) error {
			var err error
			archive, err = os.ReadFile(path)
			return err
		}))
	return archive
}

func setOIDCOnlyFixture(t *testing.T, st *store.Store, cfg *config.Service, callback string) {
	t.Helper()
	secret, err := config.Encrypt([]byte("synthetic-oidc"), syntheticKey)
	must(t, err)
	for key, value := range map[string]string{
		config.KeyAllowLocalLogin: "false", config.KeyCallbackURL: callback,
		"oidc_configured": "true", "oidc_provider_type": "generic",
		"oidc_params_generic": `{"base_url":"https://id.example.org","client_id":"synthetic","client_secret":"` + secret + `"}`,
	} {
		must(t, cfg.Set(t.Context(), key, value))
	}
	execFixture(t, st, `UPDATE users SET oidc_subject='synthetic-bound-admin' WHERE id=1`)
}

func assertOIDCAddresses(t *testing.T, status CandidateStatus, frontend, loginBase string) {
	t.Helper()
	want := config.RestoreAddresses{FrontendURL: frontend, LoginBaseURL: loginBase, CallbackURL: loginBase + config.OidcCallbackPath}
	if status.State != CandidateNeedsOIDC || status.AuthRevision == "" || status.Addresses != want {
		t.Fatalf("OIDC 候选的地址或状态错误: %+v", status)
	}
}

func assertRejectSessions(t *testing.T, svc *auth.Service, tokens ...string) {
	t.Helper()
	for _, token := range tokens {
		if _, err := svc.Parse(t.Context(), token); err == nil {
			t.Fatal("接受了其他数据代次的会话")
		}
	}
}

func openPreparedTestStore(t *testing.T, candidate *PreparedCandidate) *store.Store {
	t.Helper()
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		if _, err := candidate.Root().Lstat("app.db" + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("候选残留 SQLite 附属文件 %q: %v", suffix, err)
		}
	}
	st, err := store.Open(candidate.Root().Name(), "app.db", store.WithLogger(slog.New(slog.DiscardHandler)))
	must(t, err)
	t.Cleanup(func() { must(t, st.Close()) })
	return st
}
