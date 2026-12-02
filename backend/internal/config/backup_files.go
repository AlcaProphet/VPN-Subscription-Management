package config

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// ErrSiteIconTypeMismatch 表示图标内容类型与规范路径的扩展名不符。
var ErrSiteIconTypeMismatch = errors.New("站点图标内容类型与扩展名不符")

func siteIconPath(ext string) string {
	return siteIconDir + "/icon." + ext
}

// BackupSiteIcon 从数据库副本读取受管图标路径。
func BackupSiteIcon(ctx context.Context, db *sql.DB) (string, error) {
	var url string
	err := db.QueryRowContext(ctx, `SELECT value FROM system_config WHERE key = 'site_icon_url'`).Scan(&url)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil || url == "" {
		return "", err
	}
	location, query, hasQuery := strings.Cut(url, "?")
	ext := strings.TrimPrefix(path.Ext(location), ".")
	file := siteIconPath(ext)
	if !allowedIconExts[ext] || location != "/"+file {
		return "", errors.New("站点图标引用不属于受管路径")
	}
	if hasQuery {
		value, ok := strings.CutPrefix(query, "v=")
		number, err := strconv.ParseUint(value, 10, 64)
		if !ok || err != nil || number == 0 {
			return "", errors.New("站点图标版本参数无效")
		}
	}
	return file, nil
}

// ValidateSiteIconType 核对图标扩展名与内容类型，只检测文件开头最多 512 字节。
func ValidateSiteIconType(file string, prefix []byte) error {
	ext := strings.TrimPrefix(path.Ext(file), ".")
	contentType := http.DetectContentType(prefix)
	switch ext {
	case "jpg", "jpeg":
		if contentType == "image/jpeg" {
			return nil
		}
	case "png", "webp":
		if contentType == "image/"+ext {
			return nil
		}
	case "ico":
		if contentType == "image/x-icon" {
			return nil
		}
	}
	return ErrSiteIconTypeMismatch
}
