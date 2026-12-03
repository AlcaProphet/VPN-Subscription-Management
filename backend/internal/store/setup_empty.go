package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
)

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ErrSetupData 表示目标已存在数据或结构超出可识别的初始化基线。
var ErrSetupData = errors.New("目标含既有数据，请核对")

// CheckSetupEmpty 从当前迁移构造参考，不把新表或新增数据默认为可覆盖。
// 调用方须持有初始化锁，确保检查从数据库延伸到业务文件。
func (s *Store) CheckSetupEmpty(ctx context.Context, migrations fs.FS, modeKey string) (retErr error) {
	names, err := sortedEntries(migrations)
	if err != nil {
		return err
	}
	seq := make([]int, 0, len(names))
	for _, name := range names {
		version, err := parseVersion(name)
		if err != nil {
			return err
		}
		seq = append(seq, version)
	}
	db, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(ON)")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer func() { retErr = errors.Join(retErr, db.Close()) }()
	ref := &Store{db: db, logger: slog.New(slog.DiscardHandler)}
	if err := ref.migrate(ctx, migrations, names); err != nil {
		return err
	}
	return s.TxImmediate(ctx, func(tx *sql.Tx) error {
		const schema = `SELECT type, name, tbl_name, sql FROM main.sqlite_schema
			WHERE name NOT IN ('sqlite_stat1','sqlite_stat2','sqlite_stat3','sqlite_stat4')`
		if err := compareSchemaDDL(ctx, tx, db, schema); err != nil {
			return fmt.Errorf("%w SQLite 结构", ErrSetupData)
		}
		versions, err := setupRows(ctx, tx, `SELECT version FROM schema_migrations ORDER BY version`, len(seq)+1)
		if err != nil || len(versions) != len(seq) {
			return fmt.Errorf("%w 迁移登记", ErrSetupData)
		}
		for i, row := range versions {
			if row[0] != int64(seq[i]) {
				return fmt.Errorf("%w 迁移登记", ErrSetupData)
			}
		}
		return compareSetupTables(ctx, tx, db, modeKey)
	})
}

func compareSetupTables(ctx context.Context, tx *sql.Tx, ref *sql.DB, modeKey string) error {
	rows, err := setupRows(ctx, ref, `SELECT name FROM main.sqlite_schema
		WHERE type='table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
		AND name <> 'schema_migrations' ORDER BY name <> 'system_config', name`, 0)
	if err != nil {
		return err
	}
	for _, row := range rows {
		table := row[0].(string)
		query := `SELECT * FROM "` + strings.ReplaceAll(table, `"`, `""`) + `"`
		var args []any
		switch table {
		case "system_config":
			query += ` WHERE NOT (key IS ? AND value IS 'prod')`
			args = []any{modeKey}
		case "proxy_groups":
			// 安装时间来自该迁移的单条 INSERT。比较同批时间和未编辑状态，
			// 忽略每次安装时刻的绝对差异。
			query = `SELECT id,name,type,preset_key,enabled,definition_json,
				created_at IS NOT NULL AND created_at=updated_at
				AND created_at=(SELECT min(created_at) FROM proxy_groups)
				FROM proxy_groups ORDER BY id`
		}
		want, err := setupRows(ctx, ref, query, 0, args...)
		if err != nil {
			return err
		}
		got, err := setupRows(ctx, tx, query, len(want)+1, args...)
		if err != nil {
			return err
		}
		if len(got) != 0 && !reflect.DeepEqual(got, want) {
			return fmt.Errorf("%w %s", ErrSetupData, table)
		}
	}
	return nil
}

func setupRows(ctx context.Context, db queryer, query string, limit int, args ...any) (_ [][]any, retErr error) {
	if limit > 0 {
		query += " LIMIT " + strconv.Itoa(limit)
	}
	cursor, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, cursor.Close()) }()
	cols, err := cursor.Columns()
	if err != nil {
		return nil, err
	}
	var rows [][]any
	for cursor.Next() {
		row := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range row {
			dest[i] = &row[i]
		}
		if err := cursor.Scan(dest...); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, cursor.Err()
}
