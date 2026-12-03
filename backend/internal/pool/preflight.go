package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"vpn-sub/internal/rulespec"
)

// FinishInterruptedRestoreTasksTx 收尾候选中的源进程任务，保留快照和任务历史。
func FinishInterruptedRestoreTasksTx(ctx context.Context, tx *sql.Tx) error {
	const message = "同步任务因整站恢复中断"
	if _, err := tx.ExecContext(ctx, `UPDATE pool_sync_tasks SET status='failed', error=?, finished_at=CURRENT_TIMESTAMP
		WHERE status='running'`, message); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE rule_pools SET sync_status='failed', sync_error=?, updated_at=CURRENT_TIMESTAMP
		WHERE sync_status='running'`, message)
	return err
}

// CheckBackupSnapshots 按现行读模型检查快照、Canonical Rule 和跨表归属。
func CheckBackupSnapshots(ctx context.Context, db *sql.DB) (int64, error) {
	var id sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT (
		SELECT s.id FROM rule_pool_sources s
		LEFT JOIN pool_source_snapshots a ON a.id = s.active_snapshot_id
		LEFT JOIN pool_source_snapshots p ON p.id = s.pending_snapshot_id
		WHERE (s.active_snapshot_id IS NOT NULL AND (a.id IS NULL OR a.source_id <> s.id OR a.status <> 'active'))
		   OR (s.pending_snapshot_id IS NOT NULL AND (p.id IS NULL OR p.source_id <> s.id OR p.status <> 'pending'))
		UNION ALL
		SELECT o.id FROM pool_rule_origins o
		JOIN rule_pool_sources s ON s.id = o.source_id
		JOIN pool_canonical_rules r ON r.id = o.canonical_rule_id
		LEFT JOIN pool_source_snapshots p ON p.id = o.snapshot_id
		WHERE s.pool_id <> o.pool_id OR r.pool_id <> o.pool_id
		   OR (o.snapshot_id IS NOT NULL AND p.source_id <> s.id)
		LIMIT 1)`).Scan(&id)
	if err != nil {
		return 0, err
	}
	if id.Valid {
		return id.Int64, errors.New("素材快照或规则来源归属无效")
	}
	if id, err := checkSnapshotRows(ctx, db); err != nil {
		return id, err
	}
	return checkCanonicalRows(ctx, db)
}

func checkSnapshotRows(ctx context.Context, db *sql.DB) (int64, error) {
	rows, err := db.QueryContext(ctx, snapshotSelect)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		snap, err := scanSnapshotStats(rows, true)
		if err != nil {
			if snap == nil {
				return 0, err
			}
			return snap.ID, err
		}
		switch DetectedFormat(snap.Format) {
		case "", FormatLegacyDomainText, FormatPlainDomainText, FormatMihomoDomainYAML,
			FormatMihomoIPCIDRYAML, FormatMihomoClassicalYAML, FormatTypedRuleText,
			FormatPlainIPCIDRText, FormatSingBoxSourceJSON:
		default:
			return snap.ID, errors.New("不支持的素材快照格式")
		}
	}
	return 0, rows.Err()
}

func checkCanonicalRows(ctx context.Context, db *sql.DB) (int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, semantic_key, family, matcher, value, options_json FROM pool_canonical_rules`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	capabilities := rulespec.Capabilities()
	for rows.Next() {
		var id int64
		var semantic, options string
		var rule rulespec.CanonicalRule
		if err := rows.Scan(&id, &semantic, &rule.Family, &rule.Matcher, &rule.Value, &options); err != nil {
			return id, err
		}
		if json.Unmarshal([]byte(options), &rule.Options) != nil || rule.SemanticKey() != semantic {
			return id, errors.New("Canonical Rule 选项或语义键无效")
		}
		supported := false
		for _, capability := range capabilities {
			if capability.MaterialPool && capability.Family == rule.Family && capability.Matcher == rule.Matcher {
				supported = true
				break
			}
		}
		if !supported {
			return id, errors.New("不支持的 Canonical Rule 能力")
		}
	}
	return 0, rows.Err()
}
