package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestVacuumSnapshotWhileSharedConnectionIsBusy(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, "active.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := st.DB().ExecContext(ctx, `
		PRAGMA wal_autocheckpoint = 0;
		CREATE TABLE sample (id INTEGER PRIMARY KEY, value BLOB);
		INSERT INTO sample VALUES (1, x'4100ff');
	`); err != nil {
		t.Fatal(err)
	}
	conn, err := st.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO sample VALUES (2, x'11')`); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "副本 #?.db")
	before := time.Now()
	at, err := st.VacuumSnapshot(ctx, dest, func(size uint64) error {
		if size == 0 {
			t.Error("容量预算缺少源 SQLite 页数")
		}
		return nil
	})
	if err != nil || at.Before(before) || at.After(time.Now()) {
		t.Fatalf("快照时间或结果错误: %v %v", at, err)
	}
	db, err := OpenReadOnly(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	var blob string
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), hex(MAX(value)) FROM sample`).Scan(&count, &blob); err != nil || count != 1 || blob != "4100FF" {
		t.Fatalf("SQLite 副本未保持 WAL 已提交数据和隔离: %d %s %v", count, blob, err)
	}
}

func TestVacuumSnapshotCancelCleansOwnedOutput(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, "active.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dest := filepath.Join(dir, "app.db")
	_, err = st.VacuumSnapshot(ctx, dest, func(uint64) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("预期 VACUUM 取消，实际 %v", err)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("部分 SQLite 副本未清理: %v", err)
	}
	if err := os.WriteFile(dest, []byte("保留既有文件"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.VacuumSnapshot(t.Context(), dest, func(uint64) error { return nil }); !errors.Is(err, os.ErrExist) {
		t.Fatalf("已有文件应拒绝覆盖: %v", err)
	}
	if body, err := os.ReadFile(dest); err != nil || string(body) != "保留既有文件" {
		t.Fatalf("既有文件变化: %q %v", body, err)
	}
}
