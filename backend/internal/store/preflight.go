package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	preflightTimeout = 60 * time.Second
	maxCandidateDB   = 1 << 30
)

var (
	ErrCandidateSQLite    = errors.New("候选 SQLite 完整性检查失败")
	ErrCandidateSchema    = errors.New("候选 SQLite 结构与受支持的迁移定义不一致")
	ErrCandidateVersion   = errors.New("候选 SQLite 的迁移记录不是清单声明的完整前缀")
	ErrCandidateLegacy    = errors.New("候选使用已归档的开发期迁移链，请用对应旧环境恢复并升级后重新导出")
	ErrCandidateNewer     = errors.New("目标不支持候选的迁移版本，请核对备份来源并在需要时升级目标镜像")
	ErrCandidateReference = errors.New("候选 SQLite 的外键引用无效")
	ErrCandidateMigration = errors.New("候选 SQLite 前向迁移失败")
)

// PreflightSQLite 校验私有工作区内的单一 SQLite 文件。只在源库完整通过后
// 执行程序内嵌的新迁移，并用独立只读连接重新验库。调用方须独占候选，
// 并在报错时撤销整个工作区（可能已有部分前向迁移）。
func PreflightSQLite(ctx context.Context, name string, version int, migrations fs.FS,
	reserve func() error, verify func(context.Context, *Store, int) error) (retErr error) {
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	defer func() {
		if retErr != nil && ctx.Err() != nil {
			retErr = ctx.Err()
		}
	}()
	names, err := sortedEntries(migrations)
	if err != nil {
		return ErrCandidateMigration
	}
	sequence := make([]int, len(names))
	for i, name := range names {
		v, err := parseVersion(name)
		if err != nil || (i > 0 && v <= sequence[i-1]) {
			return ErrCandidateMigration
		}
		sequence[i] = v
	}
	source := slices.Index(sequence, version)
	if source < 0 {
		if version == 1022 {
			return ErrCandidateLegacy
		}
		if len(sequence) > 0 && version > sequence[len(sequence)-1] {
			return ErrCandidateNewer
		}
		return ErrCandidateVersion
	}
	logger := slog.New(slog.DiscardHandler)
	refDB, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(ON)")
	if err != nil {
		return ErrCandidateMigration
	}
	refDB.SetMaxOpenConns(1)
	defer func() {
		if err := refDB.Close(); err != nil {
			retErr = errors.Join(retErr, ErrCandidateMigration)
		}
	}()
	ref := &Store{db: refDB, logger: logger}
	if err := ref.migrate(ctx, migrations, names[:source+1]); err != nil {
		return ErrCandidateMigration
	}
	if err := inspectCandidate(ctx, name, ref, sequence[:source+1], logger, verify); err != nil {
		return err
	}
	if source+1 == len(names) {
		return nil
	}
	if err := reserve(); err != nil {
		return err
	}
	if err := ref.migrate(ctx, migrations, names); err != nil {
		return ErrCandidateMigration
	}
	if err := upgradeCandidate(ctx, name, migrations, names, logger); err != nil {
		return err
	}
	return inspectCandidate(ctx, name, ref, sequence, logger, verify)
}

func openCandidate(ctx context.Context, name string, writable bool, logger *slog.Logger) (_ *Store, retErr error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	query := url.Values{"mode": {"ro"}, "immutable": {"1"}, "_pragma": {
		"trusted_schema(OFF)", "busy_timeout(5000)", "cell_size_check(ON)", "mmap_size(0)",
	}}
	if writable {
		query.Set("mode", "rw")
		query.Del("immutable")
		query.Set("_txlock", "immediate")
		query.Add("_pragma", "foreign_keys(ON)")
		query.Add("_pragma", "journal_mode(DELETE)")
	} else {
		query.Add("_pragma", "query_only(ON)")
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: query.Encode()}
	// 使用 SQLite 默认关闭扩展加载的连接，且不注册任何候选专用扩展。
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, db.Close())
		}
	}()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	// 查询只执行程序内的 SQL，数据库总文件上限独立于业务字段长度。
	_, sqlErr := sqlite.Limit(conn, sqlite3.SQLITE_LIMIT_SQL_LENGTH, 1<<20)
	_, attachErr := sqlite.Limit(conn, sqlite3.SQLITE_LIMIT_ATTACHED, 0)
	if err := errors.Join(sqlErr, attachErr, conn.Close()); err != nil {
		return nil, err
	}
	return &Store{db: db, dbPath: abs, logger: logger}, nil
}

func inspectCandidate(ctx context.Context, name string, ref *Store, expected []int, logger *slog.Logger,
	verify func(context.Context, *Store, int) error) (retErr error) {
	st, err := openCandidate(ctx, name, false, logger)
	if err != nil {
		return ErrCandidateSQLite
	}
	defer func() {
		if err := st.Close(); err != nil {
			retErr = errors.Join(retErr, ErrCandidateSQLite)
		}
	}()
	var result string
	if err := st.db.QueryRowContext(ctx, `PRAGMA integrity_check(1)`).Scan(&result); err != nil || result != "ok" {
		return ErrCandidateSQLite
	}
	if err := verifyMigrationPrefix(ctx, st.db, ref.db, expected); err != nil {
		return err
	}
	if err := compareSchema(ctx, st.db, ref.db); err != nil {
		return err
	}
	rows, err := st.db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return ErrCandidateReference
	}
	found := rows.Next()
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || found {
		return ErrCandidateReference
	}
	return verify(ctx, st, expected[len(expected)-1])
}

func verifyMigrationPrefix(ctx context.Context, db, reference *sql.DB, expected []int) error {
	const definition = `SELECT sql FROM main.sqlite_schema WHERE type = 'table' AND name = 'schema_migrations'`
	var want, actual string
	if err := reference.QueryRowContext(ctx, definition).Scan(&want); err != nil {
		return ErrCandidateMigration
	}
	if err := db.QueryRowContext(ctx, definition).Scan(&actual); err != nil || actual != want {
		return ErrCandidateVersion
	}
	// 限定整型登记并禁止 SQL 驱动把文本版本隐式转换成整数。
	rows, err := db.QueryContext(ctx, `SELECT version FROM main.schema_migrations ORDER BY version LIMIT ?`, len(expected)+1)
	if err != nil {
		return ErrCandidateVersion
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var value any
		if err := rows.Scan(&value); err != nil {
			return ErrCandidateVersion
		}
		version, ok := value.(int64)
		if !ok {
			return ErrCandidateVersion
		}
		if i == len(expected) || version != int64(expected[i]) {
			return ErrCandidateVersion
		}
		i++
	}
	if rows.Err() != nil || i != len(expected) {
		return ErrCandidateVersion
	}
	return nil
}

type schemaObject struct {
	kind, name, table string
	definition        sql.NullString
}

func compareSchema(ctx context.Context, candidate, reference *sql.DB) error {
	return compareSchemaDDL(ctx, candidate, reference, `SELECT type, name, tbl_name, sql FROM main.sqlite_schema`)
}

func compareSchemaDDL(ctx context.Context, candidate, reference queryer, schema string) error {
	rows, err := reference.QueryContext(ctx, schema)
	if err != nil {
		return ErrCandidateMigration
	}
	defer rows.Close()
	expected := make(map[schemaObject]bool)
	for rows.Next() {
		var obj schemaObject
		if err := rows.Scan(&obj.kind, &obj.name, &obj.table, &obj.definition); err != nil {
			return ErrCandidateMigration
		}
		expected[obj] = true
	}
	if err := rows.Err(); err != nil {
		return ErrCandidateMigration
	}
	// SQLite 持久化的 DDL 是参考合同。逐字节比较保留引号、标识、字面值及
	// 约束表达式，隐式索引的 NULL SQL 也须相同。根页和物理布局不参与比较。
	actual, err := candidate.QueryContext(ctx, schema+` LIMIT ?`, len(expected)+1)
	if err != nil {
		return ErrCandidateSchema
	}
	defer actual.Close()
	for actual.Next() {
		var obj schemaObject
		if err := actual.Scan(&obj.kind, &obj.name, &obj.table, &obj.definition); err != nil ||
			!expected[obj] {
			return ErrCandidateSchema
		}
		delete(expected, obj)
	}
	if actual.Err() != nil || len(expected) != 0 {
		return ErrCandidateSchema
	}
	return nil
}

func upgradeCandidate(ctx context.Context, name string, migrations fs.FS, names []string, logger *slog.Logger) error {
	return withWritableCandidate(ctx, name, logger, ErrCandidateMigration, func(ctx context.Context, st *Store) error {
		if err := st.migrate(ctx, migrations, names); err != nil {
			return ErrCandidateMigration
		}
		return nil
	})
}

// UpdateCandidateSQLite 仅供独占、已通过预检的工作区使用。回调结束后关闭连接。
func UpdateCandidateSQLite(ctx context.Context, name string, update func(context.Context, *Store) error) error {
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	return withWritableCandidate(ctx, name, slog.New(slog.DiscardHandler), ErrCandidateSQLite, update)
}

// ReadCandidateSQLite 只读已经校验且仍由恢复操作独占的候选。
func ReadCandidateSQLite(ctx context.Context, name string, read func(context.Context, *Store) error) (retErr error) {
	st, err := openCandidate(ctx, name, false, slog.New(slog.DiscardHandler))
	if err != nil {
		return ErrCandidateSQLite
	}
	defer func() { retErr = errors.Join(retErr, st.Close()) }()
	return read(ctx, st)
}

func withWritableCandidate(ctx context.Context, name string, logger *slog.Logger, storageErr error,
	update func(context.Context, *Store) error) (retErr error) {
	st, err := openCandidate(ctx, name, true, logger)
	if err != nil {
		return storageErr
	}
	defer func() {
		if err := st.Close(); err != nil {
			retErr = errors.Join(retErr, storageErr)
		}
	}()
	var pages int64
	if err := st.db.QueryRowContext(ctx, `SELECT page_size FROM pragma_page_size()`).Scan(&pages); err != nil || pages <= 0 {
		return storageErr
	}
	// 这里的值完全由 SQLite 页尺寸和固定文件上限计算。
	var limit int64
	if err := st.db.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count = %d", maxCandidateDB/pages)).Scan(&limit); err != nil || limit > maxCandidateDB/pages {
		return storageErr
	}
	return update(ctx, st)
}
