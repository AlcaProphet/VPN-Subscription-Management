package download

import (
	"context"
	"database/sql"
	"errors"
)

// CheckBackupTokens 检查下载解析器依赖、但单列外键无法表达的归属。
// 无显式资源的用户 Token 可以处于未分配状态，撤销的分享仍保留自身状态。
func CheckBackupTokens(ctx context.Context, db *sql.DB) (int64, error) {
	var id sql.NullInt64
	err := db.QueryRowContext(ctx, `
		SELECT (
			SELECT t.id FROM download_tokens t
			LEFT JOIN custom_subscriptions c ON c.id = t.custom_sub_id
			LEFT JOIN subscriptions s ON s.id = t.subscription_id
			LEFT JOIN users u ON u.id = t.user_id
			WHERE t.token = '' OR (t.custom_sub_id IS NOT NULL AND t.subscription_id IS NOT NULL)
				OR (t.custom_sub_id IS NOT NULL AND (c.user_id <> t.user_id OR c.platform_id <> t.platform_id))
				OR (t.subscription_id IS NOT NULL AND (s.platform_id <> t.platform_id OR u.role <> 'admin'))
			UNION ALL SELECT id FROM share_tokens WHERE token = ''
			UNION ALL SELECT id FROM rule_tokens WHERE token = ''
			LIMIT 1)`).Scan(&id)
	if err != nil {
		return 0, err
	}
	if id.Valid {
		return id.Int64, errors.New("下载 Token 归属无效")
	}
	return 0, nil
}
