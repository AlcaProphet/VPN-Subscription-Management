package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"vpn-sub/migrations"
)

func TestProviderTrafficUsageMigrationFromV3(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name                        string
		settings, enabled, key, vps bool
	}{
		{name: "无设置"},
		{name: "仅站点设置", settings: true},
		{name: "两家绑定", settings: true, enabled: true, key: true, vps: true},
		{name: "仅共享凭据", settings: true, key: true},
		{name: "已有主机但缺凭据", settings: true, enabled: true, vps: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openMigratedStore(t, "traffic-v3.db", providerTrafficV3FS(t))
			db := st.DB()
			if tc.settings {
				var credential, revision any
				if tc.key {
					credential, revision = "vps-cipher", "account-revision"
				}
				execUsageTestSQL(t, db, `INSERT INTO provider_traffic_settings
					(id, enabled, vps_credential_ciphertext, vps_revision) VALUES (1, ?, ?, ?)`,
					tc.enabled, credential, revision)
			}
			if tc.vps {
				execUsageTestSQL(t, db, `INSERT INTO provider_traffic_hosts
					(id, provider, instance_id, name, enabled, half_remaining, revision, edit_revision)
					VALUES ('custom-vps', 'vps', '2001', 'VPS JP', 1, 1, 'vps-binding', 'vps-edit')`)
			}
			hasKiwi := tc.vps && tc.key
			if hasKiwi {
				execUsageTestSQL(t, db, `INSERT INTO provider_traffic_hosts
					(id, provider, instance_id, name, half_remaining, credential_ciphertext, revision, edit_revision)
					VALUES ('kiwivm', 'kiwivm', '1001', '搬瓦工', 1, 'kiwi-cipher', 'kiwi-binding', 'kiwi-edit')`)
			}
			if err := st.Migrate(ctx, migrations.FS); err != nil {
				t.Fatal(err)
			}
			var settingsExist, enabled, home, hasInterval bool
			if err := db.QueryRow(`SELECT COUNT(*) <> 0, COALESCE(MAX(enabled), 0),
				COALESCE(MAX(home_enabled), 0), COUNT(interval_minutes) <> 0 FROM provider_traffic_settings`).
				Scan(&settingsExist, &enabled, &home, &hasInterval); err != nil {
				t.Fatal(err)
			}
			if settingsExist != tc.settings || enabled != tc.enabled || home != tc.enabled || hasInterval {
				t.Fatal("站点设置、首页继承值或默认周期迁移异常")
			}
			var accounts int
			if err := db.QueryRow(`SELECT COUNT(*) FROM provider_traffic_accounts`).Scan(&accounts); err != nil {
				t.Fatal(err)
			}
			if (accounts == 1) != (tc.key || tc.vps) || accounts > 1 {
				t.Fatalf("迁移账号数量错误: %d", accounts)
			}
			if accounts == 1 {
				var id, edit string
				var legacy bool
				var credential, revision sql.NullString
				if err := db.QueryRow(`SELECT id, legacy, credential_ciphertext, credential_revision, edit_revision
					FROM provider_traffic_accounts WHERE provider = 'vps'`).
					Scan(&id, &legacy, &credential, &revision, &edit); err != nil {
					t.Fatal(err)
				}
				if id != "vps-legacy" || !legacy || edit == "" || credential.Valid != tc.key || revision.Valid != tc.key ||
					(tc.key && (credential.String != "vps-cipher" || revision.String != "account-revision" || edit != revision.String)) {
					t.Fatal("迁移账号的凭据状态或修订有误")
				}
			}
			if tc.vps {
				assertUsageHost(t, db, "custom-vps", "2001", "VPS JP", "vps-legacy", "", "vps-binding", "vps-edit", true)
			}
			if hasKiwi {
				assertUsageHost(t, db, "kiwivm", "1001", "搬瓦工", "", "kiwi-cipher", "kiwi-binding", "kiwi-edit", false)
			}
			var foreignKeys int
			if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil || foreignKeys != 1 {
				t.Fatalf("迁移应开启外键检查: %d, %v", foreignKeys, err)
			}
			assertDatabaseIntegrity(t, db)
		})
	}
}

func TestProviderTrafficUsageMigrationRollsBackAndReopens(t *testing.T) {
	ctx := context.Background()
	st := openMigratedStore(t, "traffic-rollback.db", providerTrafficV3FS(t))
	db := st.DB()
	execUsageTestSQL(t, db, `INSERT INTO provider_traffic_settings
		(id, enabled, vps_credential_ciphertext, vps_revision) VALUES (1, 1, 'vps-cipher', 'vps-r')`)
	execUsageTestSQL(t, db, `INSERT INTO provider_traffic_hosts
		(id, provider, instance_id, name, revision, edit_revision) VALUES ('vps', 'vps', '1', 'V.PS', 'r', 'e')`)
	execUsageTestSQL(t, db, `CREATE TRIGGER reject_version_4 BEFORE INSERT ON schema_migrations
		WHEN NEW.version = 4 BEGIN SELECT RAISE(ABORT, 'injected migration failure'); END`)

	if err := st.Migrate(ctx, migrations.FS); err == nil || !strings.Contains(err.Error(), "injected migration failure") {
		t.Fatalf("应在迁移登记时注入故障: %v", err)
	}
	var version, hosts, newTables int
	var credential string
	if err := db.QueryRow(`SELECT (SELECT MAX(version) FROM schema_migrations),
		s.vps_credential_ciphertext, (SELECT COUNT(*) FROM provider_traffic_hosts WHERE revision = 'r' AND edit_revision = 'e'),
		(SELECT COUNT(*) FROM sqlite_schema WHERE name IN
			('provider_traffic_latest', 'provider_traffic_accounts', 'provider_traffic_settings_v3', 'provider_traffic_hosts_v3'))
		FROM provider_traffic_settings s`).Scan(&version, &credential, &hosts, &newTables); err != nil {
		t.Fatal(err)
	}
	if version != 3 || credential != "vps-cipher" || hosts != 1 || newTables != 0 {
		t.Fatal("登记失败后旧结构、凭据、主机或版本未完整回滚")
	}
	assertDatabaseIntegrity(t, db)
	execUsageTestSQL(t, db, `DROP TRIGGER reject_version_4`)
	if err := st.Migrate(ctx, migrations.FS); err != nil {
		t.Fatal(err)
	}
	dir := st.DBPath()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(filepath.Dir(dir), filepath.Base(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := reopened.Migrate(ctx, migrations.FS); err != nil {
		t.Fatal(err)
	}
	if err := reopened.DB().QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil || version != 4 {
		t.Fatalf("重开库版本错误: %d, %v", version, err)
	}
	assertDatabaseIntegrity(t, reopened.DB())
}

func assertUsageHost(t *testing.T, db *sql.DB, id, instance, name, account, ciphertext, revision, edit string, enabled bool) {
	t.Helper()
	var gotInstance, gotName, gotAccount, gotCiphertext, gotRevision, gotEdit string
	var gotEnabled, half bool
	if err := db.QueryRow(`SELECT instance_id, name, COALESCE(account_id, ''), COALESCE(credential_ciphertext, ''),
		revision, edit_revision, enabled, half_remaining FROM provider_traffic_hosts WHERE id = ?`, id).
		Scan(&gotInstance, &gotName, &gotAccount, &gotCiphertext, &gotRevision, &gotEdit, &gotEnabled, &half); err != nil {
		t.Fatal(err)
	}
	if gotInstance != instance || gotName != name || gotAccount != account || gotCiphertext != ciphertext ||
		gotRevision != revision || gotEdit != edit || gotEnabled != enabled || !half {
		t.Fatalf("主机 %s 的迁移值不同于旧记录", id)
	}
}

func execUsageTestSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}
