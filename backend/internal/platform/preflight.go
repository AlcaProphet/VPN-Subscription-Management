package platform

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// CheckBackupPlatforms 验证平台及其唯一订阅条目所使用的持久化读模型。
func CheckBackupPlatforms(ctx context.Context, db *sql.DB) (int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT p.id, p.product_type, p.schemes, p.extra_headers, p.installer_urls,
		COALESCE(s.product_type, p.product_type) FROM platforms p LEFT JOIN subscriptions s ON s.platform_id = p.id`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var product, schemes, headers, urls, subscription string
		if err := rows.Scan(&id, &product, &schemes, &headers, &urls, &subscription); err != nil {
			return id, err
		}
		var schemeList []string
		var installerURLs []InstallerURLItem
		var extraHeaders map[string]string
		if !validProductType(product) || product != subscription ||
			json.Unmarshal([]byte(schemes), &schemeList) != nil ||
			json.Unmarshal([]byte(headers), &extraHeaders) != nil ||
			json.Unmarshal([]byte(urls), &installerURLs) != nil {
			return id, errors.New("平台产物类型或配置无效")
		}
		if _, err := ValidateInstallerURLs(installerURLs); err != nil {
			return id, err
		}
	}
	return 0, rows.Err()
}
