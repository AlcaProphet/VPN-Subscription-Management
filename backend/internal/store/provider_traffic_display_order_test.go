package store

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"vpn-sub/migrations"
)

func TestProviderTrafficDisplayOrderMigrationPrefixes(t *testing.T) {
	ctx := context.Background()
	for _, prefix := range []struct {
		name  string
		files fs.FS
	}{
		{"空库", nil},
		{"0001", baselineOnlyFS(t)},
		{"0002", providerTrafficV2FS(t)},
		{"0003", providerTrafficV3FS(t)},
	} {
		t.Run(prefix.name, func(t *testing.T) {
			st, err := Open(t.TempDir(), "traffic.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := st.Close(); err != nil {
					t.Error(err)
				}
			})
			if prefix.files != nil {
				if err := st.Migrate(ctx, prefix.files); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.Migrate(ctx, migrations.FS); err != nil {
				t.Fatal(err)
			}
			var versions, maxVersion, hosts, accounts int
			if err := st.DB().QueryRow(`SELECT COUNT(*), MAX(version),
				(SELECT COUNT(display_order) FROM provider_traffic_hosts),
				(SELECT COUNT(display_order) FROM provider_traffic_accounts)
				FROM schema_migrations`).Scan(&versions, &maxVersion, &hosts, &accounts); err != nil {
				t.Fatal(err)
			}
			if versions != 5 || maxVersion != 5 || hosts != 0 || accounts != 0 {
				t.Fatalf("升级后版本数=%d，版本=%d，主机=%d，账号=%d", versions, maxVersion, hosts, accounts)
			}
			assertDatabaseIntegrity(t, st.DB())
		})
	}
}

func TestProviderTrafficDisplayOrderMigrationRollsBackAndRetries(t *testing.T) {
	ctx := context.Background()
	files := providerTrafficV3FS(t)
	const path = "0004_provider_traffic_usage.sql"
	data, err := fs.ReadFile(migrations.FS, path)
	if err != nil {
		t.Fatal(err)
	}
	files[path] = &fstest.MapFile{Data: data}
	st := openMigratedStore(t, "traffic-order-rollback.db", files)
	db := st.DB()
	execUsageTestSQL(t, db, `INSERT INTO provider_traffic_settings (id, enabled) VALUES (1, 1);
		INSERT INTO provider_traffic_accounts (id, provider, name, legacy, edit_revision)
			VALUES ('vps-legacy', 'vps', 'V.PS', 1, 'e');
		INSERT INTO provider_traffic_hosts (id, provider, instance_id, name, account_id, revision, edit_revision)
			VALUES ('z', 'vps', '1', '旧主机一', 'vps-legacy', 'r', 'e'),
				('a', 'vps', '2', '旧主机二', 'vps-legacy', 'r', 'e');
		CREATE TRIGGER reject_version_5 BEFORE INSERT ON schema_migrations
			WHEN NEW.version = 5 BEGIN SELECT RAISE(ABORT, 'injected migration failure'); END;`)
	if err := st.Migrate(ctx, migrations.FS); err == nil || !strings.Contains(err.Error(), "injected migration failure") {
		t.Fatalf("应在 0005 的版本登记处失败: %v", err)
	}
	var version, columns, bound int
	if err := db.QueryRow(`SELECT (SELECT MAX(version) FROM schema_migrations),
		(SELECT COUNT(*) FROM pragma_table_info('provider_traffic_hosts') WHERE name = 'display_order')
			+ (SELECT COUNT(*) FROM pragma_table_info('provider_traffic_accounts') WHERE name = 'display_order'),
		(SELECT COUNT(*) FROM provider_traffic_hosts WHERE account_id = 'vps-legacy' AND revision = 'r')`).
		Scan(&version, &columns, &bound); err != nil {
		t.Fatal(err)
	}
	if version != 4 || columns != 0 || bound != 2 {
		t.Fatalf("迁移的结构、版本或数据未回滚: 版本=%d，列数=%d，绑定=%d", version, columns, bound)
	}
	assertDatabaseIntegrity(t, db)
	execUsageTestSQL(t, db, `DROP TRIGGER reject_version_5`)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(filepath.Dir(st.DBPath()), filepath.Base(st.DBPath()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	for range 2 {
		if err := reopened.Migrate(ctx, migrations.FS); err != nil {
			t.Fatal(err)
		}
	}
	var first, second, accountOrder int
	if err := reopened.DB().QueryRow(`SELECT (SELECT display_order FROM provider_traffic_hosts WHERE id = 'z'),
		(SELECT display_order FROM provider_traffic_hosts WHERE id = 'a'),
		(SELECT display_order FROM provider_traffic_accounts WHERE id = 'vps-legacy'),
		(SELECT MAX(version) FROM schema_migrations)`).Scan(&first, &second, &accountOrder, &version); err != nil {
		t.Fatal(err)
	}
	if first != 1 || second != 2 || accountOrder != 1 || version != 5 {
		t.Fatalf("重试后顺序或版本异常: 主机=%d/%d，账号=%d，版本=%d", first, second, accountOrder, version)
	}
	assertDatabaseIntegrity(t, reopened.DB())
}
