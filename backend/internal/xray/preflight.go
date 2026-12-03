package xray

import (
	"context"
	"database/sql"
	"errors"
)

// CheckBackupXray 仅验证本站保存的凭据、实例地址及节点归属，不发起远端连接。
func CheckBackupXray(ctx context.Context, db *sql.DB, key []byte) (int64, error) {
	var id sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT (
		SELECT u.user_id FROM xray_users u JOIN nodes n ON n.id = u.node_id
		WHERE n.source <> 'xray' OR n.instance_id IS NOT u.instance_id OR n.tag IS NOT u.inbound_tag
		UNION ALL
		SELECT u.ext_account_id FROM xray_ext_users u JOIN nodes n ON n.id = u.node_id
		WHERE n.source <> 'xray' OR n.instance_id IS NOT u.instance_id OR n.tag IS NOT u.inbound_tag
		LIMIT 1)`).Scan(&id)
	if err != nil {
		return 0, err
	}
	if id.Valid {
		return id.Int64, errors.New("Xray 用户或独立账号的节点归属无效")
	}
	if id, err := checkBackupInstances(ctx, db); err != nil {
		return id, err
	}
	return checkBackupCredentials(ctx, db, key)
}

func checkBackupInstances(ctx context.Context, db *sql.DB) (int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, api_addr FROM xray_instances`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var addr string
		if err := rows.Scan(&id, &addr); err != nil {
			return id, err
		}
		if err := ValidateAddr(addr); err != nil {
			return id, err
		}
	}
	return 0, rows.Err()
}

func checkBackupCredentials(ctx context.Context, db *sql.DB, key []byte) (int64, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, uuid_encrypted, proxy_secret_encrypted FROM users
		WHERE COALESCE(uuid_encrypted,'') <> '' OR COALESCE(proxy_secret_encrypted,'') <> ''
		UNION ALL SELECT id, uuid_encrypted, proxy_secret_encrypted FROM xray_ext_accounts`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var uuid, secret sql.NullString
		if err := rows.Scan(&id, &uuid, &secret); err != nil {
			return id, err
		}
		if _, _, err := decryptCredentials(uuid.String, secret.String, key); err != nil {
			return id, err
		}
	}
	return 0, rows.Err()
}
