package store

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"vpn-sub/migrations"
)

func TestPreflightSQLiteMigrationPrefixes(t *testing.T) {
	names, err := sortedEntries(migrations.FS)
	preflightMust(t, err)
	for i, name := range names {
		t.Run(name, func(t *testing.T) {
			current := len(names)
			source := i + 1
			prefix := fstest.MapFS{}
			for _, n := range names[:source] {
				data, err := fs.ReadFile(migrations.FS, n)
				preflightMust(t, err)
				prefix[n] = &fstest.MapFile{Data: data}
			}
			candidate := preflightFixture(t, prefix, "")
			before, err := os.ReadFile(candidate)
			preflightMust(t, err)
			var seen []int
			err = PreflightSQLite(t.Context(), candidate, source, migrations.FS, func() error {
				if !reflect.DeepEqual(seen, []int{source}) {
					t.Fatalf("迁移前未完成源库预检: %v", seen)
				}
				return nil
			}, func(ctx context.Context, st *Store, v int) error {
				seen = append(seen, v)
				var trusted, cache, timeout int
				preflightMust(t, st.DB().QueryRowContext(ctx, "PRAGMA trusted_schema").Scan(&trusted))
				preflightMust(t, st.DB().QueryRowContext(ctx, "PRAGMA mmap_size").Scan(&cache))
				preflightMust(t, st.DB().QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout))
				if trusted != 0 || cache != 0 || timeout != 5000 {
					t.Fatalf("预检连接设置错误: %d %d %d", trusted, cache, timeout)
				}
				if _, err := st.DB().ExecContext(ctx, "CREATE TABLE denied (id INTEGER)"); err == nil {
					t.Fatal("预检连接允许写入候选")
				}
				var unused any
				if err := st.DB().QueryRowContext(ctx, "SELECT load_extension('')").Scan(&unused); err == nil ||
					(!strings.Contains(err.Error(), "not authorized") && !strings.Contains(err.Error(), "no such function")) {
					t.Fatalf("扩展加载未禁用: %v", err)
				}
				return nil
			})
			preflightMust(t, err)
			want := []int{source}
			if source < current {
				want = append(want, current)
			}
			if !reflect.DeepEqual(seen, want) {
				t.Fatalf("预检迁移顺序错误: %v", seen)
			}
			after, err := os.ReadFile(candidate)
			preflightMust(t, err)
			if bytes.Equal(before, after) != (source == current) {
				t.Fatal("无需迁移时须保留字节，有迁移时须更新候选")
			}
			for _, name := range []string{candidate + "-wal", candidate + "-shm", candidate + "-journal"} {
				if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("残留 SQLite 辅助文件: %v", err)
				}
			}
		})
	}
}

func TestPreflightSQLiteRejectsSchemaAndMigrationMismatches(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mutation string
		version  int
		want     error
	}{
		{"清单落后", "", 4, ErrCandidateVersion},
		{"登记缺口", "DELETE FROM schema_migrations WHERE version = 3", 5, ErrCandidateVersion},
		{"多余登记", "INSERT INTO schema_migrations(version) VALUES (6)", 5, ErrCandidateVersion},
		{"开发期迁移链", "INSERT INTO schema_migrations(version) VALUES (1022)", 1022, ErrCandidateLegacy},
		{"未来版本", "", 9000, ErrCandidateNewer},
		{"缺少表", "DROP TABLE mail_result_logs", 5, ErrCandidateSchema},
		{"修改表", "ALTER TABLE users ADD COLUMN other TEXT DEFAULT 'A B'", 5, ErrCandidateSchema},
		{"多余视图", "CREATE VIEW extra AS SELECT id FROM users", 5, ErrCandidateSchema},
		{"替换部分索引", "DROP INDEX idx_rules_home_default; CREATE UNIQUE INDEX idx_rules_home_default ON rules(is_home_default) WHERE is_home_default = 0", 5, ErrCandidateSchema},
		{"替换表达式索引", "DROP INDEX idx_nodes_render_name; CREATE UNIQUE INDEX idx_nodes_render_name ON nodes(COALESCE(NULLIF(display_name,' '), name))", 5, ErrCandidateSchema},
		{"替换触发器", "DROP TRIGGER provider_traffic_clear_latest_on_rebind; CREATE TRIGGER provider_traffic_clear_latest_on_rebind AFTER UPDATE OF revision ON provider_traffic_hosts BEGIN SELECT 1; END", 5, ErrCandidateSchema},
		{"外键悬空", "PRAGMA foreign_keys=OFF; INSERT INTO subscriptions (slug,name,platform_id) VALUES ('sub-x','synthetic',9999)", 5, ErrCandidateReference},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := preflightFixture(t, migrations.FS, tc.mutation)
			before, err := os.ReadFile(candidate)
			preflightMust(t, err)
			err = PreflightSQLite(t.Context(), candidate, tc.version, migrations.FS, func() error {
				t.Fatal("不合法的候选进入迁移阶段")
				return nil
			}, func(context.Context, *Store, int) error {
				t.Fatal("SQLite 初检失败的候选进入领域校验")
				return nil
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("期望 %v，实际 %v", tc.want, err)
			}
			after, err := os.ReadFile(candidate)
			preflightMust(t, err)
			if !bytes.Equal(before, after) {
				t.Fatal("失败预检修改了源 SQLite")
			}
		})
	}
}

func TestPreflightSQLiteRejectsCorruptionAndCancellation(t *testing.T) {
	candidate := preflightFixture(t, migrations.FS, "")
	preflightMust(t, os.Truncate(candidate, 4096))
	verify := func(context.Context, *Store, int) error {
		t.Fatal("损坏或取消的库不能进入领域校验")
		return nil
	}
	reserve := func() error { return nil }
	if err := PreflightSQLite(t.Context(), candidate, 5, migrations.FS, reserve, verify); !errors.Is(err, ErrCandidateSQLite) {
		t.Fatalf("损坏文件未通过完整性检查拒绝: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := PreflightSQLite(ctx, candidate, 5, migrations.FS, reserve, verify); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消未传递: %v", err)
	}
}

func TestPreflightSQLiteStopsWhenMigrationReserveFails(t *testing.T) {
	names, err := sortedEntries(migrations.FS)
	preflightMust(t, err)
	data, err := fs.ReadFile(migrations.FS, names[0])
	preflightMust(t, err)
	candidate := preflightFixture(t, fstest.MapFS{names[0]: &fstest.MapFile{Data: data}}, "")
	before, err := os.ReadFile(candidate)
	preflightMust(t, err)
	noSpace := errors.New("合成容量不足")
	verified := 0
	err = PreflightSQLite(t.Context(), candidate, 1, migrations.FS, func() error { return noSpace },
		func(context.Context, *Store, int) error {
			verified++
			return nil
		})
	after, readErr := os.ReadFile(candidate)
	preflightMust(t, readErr)
	if !errors.Is(err, noSpace) || verified != 1 || !bytes.Equal(before, after) {
		t.Fatalf("容量不足时应在源验证后停止并保留字节: %v", err)
	}
}

func preflightFixture(t *testing.T, migrations fs.FS, mutation string) string {
	t.Helper()
	dir := t.TempDir()
	st, err := Open(dir, "source.db", WithLogger(slog.New(slog.DiscardHandler)))
	preflightMust(t, err)
	t.Cleanup(func() { preflightMust(t, st.Close()) })
	preflightMust(t, st.Migrate(t.Context(), migrations))
	if mutation != "" {
		_, err := st.DB().ExecContext(t.Context(), mutation)
		preflightMust(t, err)
	}
	name := filepath.Join(dir, "candidate.db")
	_, err = st.VacuumSnapshot(t.Context(), name, func(uint64) error { return nil })
	preflightMust(t, err)
	return name
}

func preflightMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
