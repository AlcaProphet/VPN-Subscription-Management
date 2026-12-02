package platform

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

// BackupInstaller 记录已声明的安装包路径及所属平台。文件在公开服务中按附件提供。
type BackupInstaller struct {
	Path       string
	PlatformID int64
}

// BackupInstallers 从数据库副本枚举本地安装包，排除平台外部下载链接。
func BackupInstallers(ctx context.Context, db *sql.DB, limit int) ([]BackupInstaller, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, installer_files FROM platforms`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []BackupInstaller
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var items []InstallerFileItem
		if err := json.Unmarshal([]byte(raw), &items); err != nil || items == nil {
			return nil, fmt.Errorf("平台 %d 的本地安装包列表无效", id)
		}
		for _, item := range items {
			ext := filepath.Ext(item.File)
			if !installerBaseName(item.File) || strings.ContainsAny(item.File, "\\:") ||
				ext != sanitizeExt(ext) || dangerousInstallerExts[ext] {
				return nil, fmt.Errorf("平台 %d 的本地安装包文件名或类型无效", id)
			}
			if len(files) == limit {
				return nil, fmt.Errorf("备份安装包数量超过 %d", limit)
			}
			files = append(files, BackupInstaller{Path: installerDir + "/" + item.File, PlatformID: id})
		}
	}
	return files, rows.Err()
}
