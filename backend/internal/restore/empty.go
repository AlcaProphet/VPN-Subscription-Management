package restore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
	"vpn-sub/migrations"
)

func (s *Window) checkEmpty(ctx context.Context) (retErr error) {
	if s.mode != "prod" || s.store == nil {
		return ErrWindowUnavailable
	}
	if err := s.store.CheckSetupEmpty(ctx, migrations.FS, config.KeyAppMode); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.dataDir)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	dbName := filepath.Base(s.store.DBPath())
	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("%w 业务数据目录", store.ErrSetupData)
		}
		switch {
		case name == ".backups" || name == ".restore" || name == ".restore/"+controlDirectory:
			private, err := backup.OpenPrivateDirectory(filepath.Join(root.Name(), filepath.FromSlash(name)))
			if err != nil {
				return fmt.Errorf("%w %s", store.ErrSetupData, name)
			}
			if err := private.Close(); err != nil {
				return err
			}
			if name != ".restore" {
				return fs.SkipDir
			}
		case entry.IsDir():
			// 固定状态目录由控制记录管理，其余目录只允许空目录。
		case name == dbName || name == dbName+"-wal" || name == dbName+"-shm":
			if !entry.Type().IsRegular() {
				return fmt.Errorf("%w SQLite 文件", store.ErrSetupData)
			}
		default:
			area := "业务数据目录"
			for _, dir := range []string{"contents", "public", ".restore"} {
				if inside, err := filepath.Rel(dir, name); err == nil && filepath.IsLocal(inside) {
					area = dir
					break
				}
			}
			return fmt.Errorf("%w %s", store.ErrSetupData, area)
		}
		return ctx.Err()
	})
}
