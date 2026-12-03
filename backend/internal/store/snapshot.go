package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// OpenReadOnly 使用独立连接读取 WAL 或已经固定的副本。
func OpenReadOnly(name string) (*sql.DB, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// VacuumSnapshot 在独立只读连接上核对页数并生成一致性副本。
// 调用方提供私有工作区；失败时移除本调用创建的输出。
func (s *Store) VacuumSnapshot(ctx context.Context, dest string, reserve func(uint64) error) (at time.Time, retErr error) {
	dest, err := filepath.Abs(dest)
	if err != nil {
		return time.Time{}, err
	}
	db, err := OpenReadOnly(s.dbPath)
	if err != nil {
		return time.Time{}, err
	}
	created := false
	defer func() {
		retErr = errors.Join(retErr, db.Close())
		if retErr != nil && created {
			retErr = errors.Join(retErr, os.Remove(dest))
		}
	}()
	var size uint64
	if err := db.QueryRowContext(ctx, `SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()`).Scan(&size); err != nil {
		return time.Time{}, fmt.Errorf("读取 SQLite 页数失败: %w", err)
	}
	if err := reserve(size); err != nil {
		return time.Time{}, err
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return time.Time{}, err
	}
	created = true
	if err := f.Close(); err != nil {
		return time.Time{}, err
	}
	// SQLite 在 VACUUM 内部固定读事务。时间取语句启动时，避开排空、容量检查及复制耗时。
	at = time.Now().UTC()
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dest); err != nil {
		return time.Time{}, fmt.Errorf("创建 SQLite 快照失败: %w", err)
	}
	return at, nil
}
