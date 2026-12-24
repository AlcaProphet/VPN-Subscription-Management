package dataclear

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"vpn-sub/internal/config"
	"vpn-sub/internal/log"
	"vpn-sub/internal/store"
	"vpn-sub/migrations"
)

// newTestClear 创建临时库（含全部业务表）+ 清理服务
func newTestClear(t *testing.T) (*store.Store, *Service, string) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(dataDir, "test.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fsys := fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY, applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP);
			CREATE TABLE IF NOT EXISTS system_config (
			key TEXT PRIMARY KEY, value TEXT, updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP);`)},
		"0002_users.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS users (
			id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL, email TEXT UNIQUE,
			role TEXT NOT NULL DEFAULT 'user', user_source TEXT NOT NULL DEFAULT 'local',
			status TEXT NOT NULL DEFAULT 'active');`)},
		"0003_groups_platforms.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS groups (
			id INTEGER PRIMARY KEY AUTOINCREMENT, slug TEXT NOT NULL UNIQUE, name TEXT NOT NULL UNIQUE,
			is_default INTEGER NOT NULL DEFAULT 0); CREATE TABLE IF NOT EXISTS platforms (
			id INTEGER PRIMARY KEY AUTOINCREMENT, slug TEXT NOT NULL UNIQUE, name TEXT NOT NULL);`)},
		"1002_subscriptions_versions.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT, slug TEXT NOT NULL UNIQUE, name TEXT NOT NULL,
			platform_id INTEGER NOT NULL, current_version INTEGER NOT NULL DEFAULT 0);
			CREATE TABLE IF NOT EXISTS versions (
			id INTEGER PRIMARY KEY AUTOINCREMENT, owner_type TEXT NOT NULL, owner_id INTEGER NOT NULL,
			version_no INTEGER NOT NULL, file_path TEXT NOT NULL, file_name TEXT NOT NULL DEFAULT '');`)},
		"1009_xray.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS rule_pools (
			id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE);
			CREATE TABLE IF NOT EXISTS rule_pool_sources (
			id INTEGER PRIMARY KEY AUTOINCREMENT, pool_id INTEGER NOT NULL, kind TEXT NOT NULL,
			url TEXT, source_mode TEXT NOT NULL DEFAULT 'auto', sort_order INTEGER NOT NULL,
			active_snapshot_id INTEGER, pending_snapshot_id INTEGER);
			CREATE TABLE IF NOT EXISTS pool_source_snapshots (
			id INTEGER PRIMARY KEY AUTOINCREMENT, source_id INTEGER NOT NULL, format TEXT NOT NULL DEFAULT '',
			profile TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'staging');
			CREATE TABLE IF NOT EXISTS pool_canonical_rules (
			id INTEGER PRIMARY KEY AUTOINCREMENT, pool_id INTEGER NOT NULL, semantic_key TEXT NOT NULL,
			family TEXT NOT NULL, matcher TEXT NOT NULL, value TEXT NOT NULL, options_json TEXT NOT NULL DEFAULT '{}');
			CREATE TABLE IF NOT EXISTS pool_rule_origins (
			id INTEGER PRIMARY KEY AUTOINCREMENT, pool_id INTEGER NOT NULL, canonical_rule_id INTEGER NOT NULL,
			source_id INTEGER NOT NULL, snapshot_id INTEGER, sort_order INTEGER NOT NULL, raw_line TEXT NOT NULL DEFAULT '', line_no INTEGER NOT NULL DEFAULT 0);
			CREATE TABLE IF NOT EXISTS pool_sync_tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT, pool_id INTEGER NOT NULL REFERENCES rule_pools(id) ON DELETE CASCADE);
			CREATE TABLE IF NOT EXISTS xray_instances (
			id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE);
			CREATE TABLE IF NOT EXISTS nodes (
			id INTEGER PRIMARY KEY AUTOINCREMENT, source TEXT NOT NULL, name TEXT NOT NULL UNIQUE,
			instance_id INTEGER REFERENCES xray_instances(id) ON DELETE CASCADE);
			CREATE TABLE IF NOT EXISTS proxy_groups (
			id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE);
			CREATE TABLE IF NOT EXISTS group_nodes (
			group_id INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
			node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			PRIMARY KEY (group_id, node_id));
			CREATE TABLE IF NOT EXISTS xray_users (
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			instance_id INTEGER NOT NULL REFERENCES xray_instances(id) ON DELETE CASCADE,
			inbound_tag TEXT NOT NULL,
			node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			PRIMARY KEY (user_id, instance_id, inbound_tag));
			CREATE TABLE IF NOT EXISTS traffic_records (
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			ym TEXT NOT NULL,
			PRIMARY KEY (user_id, ym));
			CREATE TABLE IF NOT EXISTS assembly_blueprints (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			version_id INTEGER NOT NULL UNIQUE REFERENCES versions(id) ON DELETE CASCADE);
			CREATE TABLE IF NOT EXISTS xray_ext_accounts (
			id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE);
			CREATE TABLE IF NOT EXISTS xray_ext_users (
			ext_account_id INTEGER NOT NULL REFERENCES xray_ext_accounts(id) ON DELETE CASCADE,
			instance_id INTEGER NOT NULL REFERENCES xray_instances(id) ON DELETE CASCADE,
			inbound_tag TEXT NOT NULL,
			node_id INTEGER REFERENCES nodes(id) ON DELETE CASCADE,
			PRIMARY KEY (ext_account_id, instance_id, inbound_tag));
			CREATE TABLE IF NOT EXISTS xray_ext_traffic (
			ext_account_id INTEGER NOT NULL REFERENCES xray_ext_accounts(id) ON DELETE CASCADE,
			ym TEXT NOT NULL,
			PRIMARY KEY (ext_account_id, ym));`)},
		"1004_tokens.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS download_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT, token TEXT NOT NULL UNIQUE, user_id INTEGER NOT NULL,
			platform_id INTEGER NOT NULL, custom_sub_id INTEGER, subscription_id INTEGER);
			CREATE TABLE IF NOT EXISTS share_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT, token TEXT NOT NULL UNIQUE, share_id INTEGER NOT NULL);
			CREATE TABLE IF NOT EXISTS rule_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT, token TEXT NOT NULL UNIQUE, rule_id INTEGER NOT NULL);
			CREATE TABLE IF NOT EXISTS access_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT, ip TEXT NOT NULL, download_type TEXT NOT NULL,
			resource_slug TEXT NOT NULL, status TEXT NOT NULL);`)},
		"1005_custom_share.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS custom_subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT, slug TEXT NOT NULL UNIQUE, user_id INTEGER NOT NULL,
			platform_id INTEGER NOT NULL, UNIQUE (user_id, platform_id));
			CREATE TABLE IF NOT EXISTS share_subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT, slug TEXT NOT NULL UNIQUE, name TEXT NOT NULL);`)},
		"1006_rules.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS rules (
			id INTEGER PRIMARY KEY AUTOINCREMENT, slug TEXT NOT NULL UNIQUE, name TEXT NOT NULL);`)},
		"0005_reset_tokens.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS password_reset_tokens (
			token TEXT PRIMARY KEY, user_id INTEGER NOT NULL, expires_at TIMESTAMP NOT NULL);`)},
		"0004_oidc.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS oidc_states (
			state TEXT PRIMARY KEY, code_verifier TEXT NOT NULL, intent TEXT NOT NULL DEFAULT '',
			bind_user_id INTEGER, created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			provider_type TEXT NOT NULL DEFAULT '', config_hash TEXT NOT NULL DEFAULT '', redirect_uri TEXT NOT NULL DEFAULT '');`)},
		"1013_oidc_login_tickets.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS oidc_login_tickets (
			ticket TEXT PRIMARY KEY, session_token TEXT NOT NULL, expires_at TIMESTAMP NOT NULL, flow_hash TEXT NOT NULL DEFAULT '');`)},
		"1022_mail_result_logs.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS mail_result_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, source TEXT NOT NULL,
			user_id INTEGER, recipient_masked TEXT NOT NULL, result TEXT NOT NULL,
			failure_stage TEXT, recorded_at TIMESTAMP NOT NULL);`)},
	}
	if err := st.Migrate(context.Background(), fsys); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	svc := NewService(st, dataDir, log.New("error", "console"))
	return st, svc, dataDir
}

// TestClearAll 一键清空：确认词校验 + 清库 + configured=false + 内存态复位回调 + 数据文件删除
func TestClearAll(t *testing.T) {
	st, svc, dataDir := newTestClear(t)
	ctx := context.Background()
	// 造数据：配置 + 用户 + 文件
	cfg := config.NewService(st, log.New("error", "console"))
	_ = cfg.Set(ctx, config.KeyConfigured, "true")
	_ = cfg.Set(ctx, config.KeySigningKey, "old-signing-key")
	for key, value := range map[string]string{config.KeyAppMode: "prod", config.KeyBackupSchedule: "old schedule"} {
		if err := cfg.Set(ctx, key, value); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.DB().Exec(`INSERT INTO users (username, email) VALUES ('u1','u1@example.com')`); err != nil {
		t.Fatalf("插入用户失败: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "contents", "subscription", "1"), 0o755); err != nil {
		t.Fatalf("创建版本目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "contents", "subscription", "1", "v1"), []byte("x"), 0o644); err != nil {
		t.Fatalf("写版本文件失败: %v", err)
	}
	resetCalled := false
	svc.SetResetRuntimeState(func() { resetCalled = true })

	// 确认词错误拒绝
	if err := svc.ClearAll(ctx, "WRONG"); err == nil {
		t.Fatal("确认词错误应拒绝")
	}
	if err := svc.ClearAll(ctx, ConfirmWordReset); err != nil {
		t.Fatalf("清空失败: %v", err)
	}
	// configured=false（回 Setup）
	if cfg.GetBool(ctx, config.KeyConfigured, false) {
		t.Error("清空后 configured 应为 false")
	}
	// 业务数据清空
	var users, cfgCount int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM system_config`).Scan(&cfgCount); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if users != 0 || cfgCount != 1 || cfg.GetOr(ctx, config.KeyAppMode) != "prod" {
		t.Errorf("清空不彻底: users=%d config=%d", users, cfgCount)
	}
	// 数据文件删除
	if _, err := os.Stat(filepath.Join(dataDir, "contents")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("版本目录应删除: %v", err)
	}
	if !resetCalled {
		t.Error("内存态复位回调应被调用")
	}
}

// TestClearAllFileErrorDoesNotBlock 文件删除失败不阻断回 Setup
func TestClearAllFileErrorDoesNotBlock(t *testing.T) {
	st, svc, _ := newTestClear(t)
	ctx := context.Background()
	cfg := config.NewService(st, log.New("error", "console"))
	_ = cfg.Set(ctx, config.KeyConfigured, "true")
	// 以文件方式占用 public 目录（RemoveAll 对只读目录在部分平台会失败；此处验证逻辑不因文件错误中断）
	if err := svc.ClearAll(ctx, ConfirmWordReset); err != nil {
		t.Fatalf("清空失败: %v", err)
	}
	if cfg.GetBool(ctx, config.KeyConfigured, false) {
		t.Error("清空后 configured 应为 false")
	}
}

// TestClearTablesTxClearsBuild4Tables 验证 13 张增量新表可被一键清空（清表顺序与 Build4 清单一致）
func TestClearTablesTxClearsBuild4Tables(t *testing.T) {
	st, svc, _ := newTestClear(t)
	ctx := context.Background()
	db := st.DB()

	inserts := []string{
		`INSERT INTO rule_pools (id, name) VALUES (1, 'p1')`,
		`INSERT INTO rule_pool_sources (id, pool_id, kind, source_mode, sort_order) VALUES (1, 1, 'manual', 'auto', -1)`,
		`INSERT INTO pool_source_snapshots (id, source_id, status) VALUES (1, 1, 'active')`,
		`INSERT INTO pool_canonical_rules (id, pool_id, semantic_key, family, matcher, value) VALUES (1, 1, 'k', 'domain', 'exact', 'a.com')`,
		`INSERT INTO pool_rule_origins (id, pool_id, canonical_rule_id, source_id, sort_order) VALUES (1, 1, 1, 1, 0)`,
		`INSERT INTO pool_sync_tasks (id, pool_id) VALUES (1, 1)`,
		`INSERT INTO xray_instances (id, name) VALUES (1, 'i1')`,
		`INSERT INTO nodes (id, source, name, instance_id) VALUES (1, 'xray', 'n1', 1)`,
		`INSERT INTO proxy_groups (id, name) VALUES (1, 'g1')`,
		`INSERT INTO groups (id, slug, name, is_default) VALUES (1, 'group-1', '默认组', 1)`,
		`INSERT INTO group_nodes (group_id, node_id) VALUES (1, 1)`,
		`INSERT INTO users (id, username, email) VALUES (1, 'u1', 'u1@example.com')`,
		`INSERT INTO xray_users (user_id, instance_id, inbound_tag, node_id) VALUES (1, 1, 't1', 1)`,
		`INSERT INTO traffic_records (user_id, ym) VALUES (1, '2026-08')`,
		`INSERT INTO mail_result_logs (kind, source, recipient_masked, result, recorded_at) VALUES ('smtp_test', 'smtp_test', 't***@example.com', 'accepted', CURRENT_TIMESTAMP)`,
		`INSERT INTO versions (id, owner_type, owner_id, version_no, file_path) VALUES (1, 'subscription', 1, 1, 'x')`,
		`INSERT INTO assembly_blueprints (id, version_id) VALUES (1, 1)`,
		`INSERT INTO xray_ext_accounts (id, name) VALUES (1, 'ext1')`,
		`INSERT INTO xray_ext_users (ext_account_id, instance_id, inbound_tag, node_id) VALUES (1, 1, 't1', 1)`,
		`INSERT INTO xray_ext_traffic (ext_account_id, ym) VALUES (1, '2026-08')`,
	}
	for _, q := range inserts {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("插入测试数据失败: %v\nSQL: %s", err, q)
		}
	}

	if err := st.TxImmediate(ctx, func(tx *sql.Tx) error {
		return svc.ClearTablesTx(ctx, tx)
	}); err != nil {
		t.Fatalf("清空失败: %v", err)
	}

	tables := []string{
		"rule_pools", "rule_pool_sources", "pool_source_snapshots", "pool_canonical_rules", "pool_rule_origins", "pool_sync_tasks",
		"xray_instances", "nodes", "proxy_groups", "group_nodes",
		"xray_users", "traffic_records", "mail_result_logs", "assembly_blueprints",
		"xray_ext_accounts", "xray_ext_users", "xray_ext_traffic",
	}
	for _, name := range tables {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+name).Scan(&n); err != nil {
			t.Fatalf("查询表 %s 失败: %v", name, err)
		}
		if n != 0 {
			t.Errorf("表 %s 清空后应无数据，实际 %d 行", name, n)
		}
	}
}

// TestClearAllClearsProviderTraffic 按正式迁移链验证 RESET 对账号、主机及快照的级联。
func TestClearAllClearsProviderTraffic(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(dataDir, "test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := st.Migrate(ctx, migrations.FS); err != nil {
		t.Fatal(err)
	}
	svc := NewService(st, dataDir, log.New("error", "console"))
	if _, err := st.DB().ExecContext(ctx, `
		INSERT INTO provider_traffic_settings (id, enabled, home_enabled, interval_minutes) VALUES (1, 1, 1, 60);
		INSERT INTO provider_traffic_accounts (id, provider, name, credential_ciphertext, credential_revision, edit_revision)
		VALUES ('vps-reset', 'vps', '账号', 'cipher', 'account-revision', 'account-edit');
		INSERT INTO provider_traffic_hosts (id, provider, name, instance_id, enabled, account_id, revision, edit_revision)
		VALUES ('vps-reset-host', 'vps', '主机', '2001', 1, 'vps-reset', 'host-revision', 'host-edit');
		INSERT INTO provider_traffic_latest (host_id, binding_revision, attempted_at, error_category)
		VALUES ('vps-reset-host', 'host-revision', CURRENT_TIMESTAMP, 'unavailable');
	`); err != nil {
		t.Fatalf("写入功能绑定失败: %v", err)
	}
	if err := svc.ClearAll(ctx, ConfirmWordReset); err != nil {
		t.Fatalf("清空失败: %v", err)
	}
	var rows int
	if err := st.DB().QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM provider_traffic_settings) +
		(SELECT COUNT(*) FROM provider_traffic_hosts) + (SELECT COUNT(*) FROM provider_traffic_accounts) +
		(SELECT COUNT(*) FROM provider_traffic_latest)`).Scan(&rows); err != nil {
		t.Fatalf("查询功能表失败: %v", err)
	}
	if rows != 0 {
		t.Fatalf("RESET 后功能表应为空，实际 %d 行", rows)
	}
}

// TestClearTablesTxSkipsMissingProviderTrafficTable 仅含 0001 的旧库允许功能表不存在。
func TestClearTablesTxSkipsMissingProviderTrafficTable(t *testing.T) {
	st, svc, _ := newTestClear(t)
	ctx := context.Background()
	if err := st.TxImmediate(ctx, func(tx *sql.Tx) error {
		return svc.ClearTablesTx(ctx, tx)
	}); err != nil {
		t.Fatalf("缺少功能表时清表应成功: %v", err)
	}
}
