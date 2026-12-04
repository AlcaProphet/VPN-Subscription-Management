package version

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
)

// BackupFile 是数据库声明的版本文件及其当前指针状态。
type BackupFile struct {
	path    string
	current bool
}

// Path 返回相对于 contents 的规范路径。
func (f BackupFile) Path() string { return f.path }

// BackupFiles 从已固定的数据库副本读取全部版本，并检查多态归属和当前指针。
func BackupFiles(ctx context.Context, db *sql.DB, limit int) ([]BackupFile, error) {
	rows, err := db.QueryContext(ctx, `
		WITH owners AS (
			SELECT 'subscription' AS kind, id, current_version FROM subscriptions
			UNION ALL SELECT 'rule', id, current_version FROM rules
			UNION ALL SELECT 'share', id, current_version FROM share_subscriptions
			UNION ALL SELECT 'custom', id, current_version FROM custom_subscriptions
		)
		SELECT v.owner_type, v.owner_id, v.version_no, v.file_path, o.current_version
		FROM versions v LEFT JOIN owners o ON o.kind = v.owner_type AND o.id = v.owner_id
		UNION ALL
		SELECT o.kind, o.id, o.current_version, '', o.current_version FROM owners o
		WHERE o.current_version <> 0 AND NOT EXISTS (
			SELECT 1 FROM versions v WHERE v.owner_type = o.kind AND v.owner_id = o.id
				AND v.version_no = o.current_version
		)
		LIMIT ?`, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []BackupFile
	for rows.Next() {
		var kind OwnerType
		var owner, number int64
		var stored string
		var current sql.NullInt64
		if err := rows.Scan(&kind, &owner, &number, &stored, &current); err != nil {
			return nil, err
		}
		canonical := versionRelPath(kind, owner, number)
		if ownerTable(kind) == "" || !current.Valid || owner <= 0 || number <= 0 ||
			current.Int64 < 0 || stored != canonical {
			return nil, fmt.Errorf("版本归属、存储路径或当前指针无效（资源 %d，版本 %d）", owner, number)
		}
		if len(files) == limit {
			return nil, fmt.Errorf("备份版本文件数量超过 %d", limit)
		}
		files = append(files, BackupFile{path: filepath.ToSlash(canonical), current: number == current.Int64})
	}
	return files, rows.Err()
}

// RestoreCurrentLink 按已核验的版本引用重建候选数据指针。
func (f BackupFile) RestoreCurrentLink(root *os.Root) error {
	if !f.current {
		return nil
	}
	return replaceCurrentLink(root, filepath.Join("contents", filepath.FromSlash(f.path)))
}

// VerifyCurrentLink 核对准备阶段生成的当前版本指针。
func (f BackupFile) VerifyCurrentLink(root *os.Root) error {
	if !f.current {
		return nil
	}
	target := filepath.Join("contents", filepath.FromSlash(f.path))
	link, err := root.Readlink(filepath.Join(filepath.Dir(target), currentLink))
	if err != nil {
		return err
	}
	if link != filepath.Base(target) {
		return fmt.Errorf("当前版本指针与数据库声明不一致: %s", f.path)
	}
	return nil
}
