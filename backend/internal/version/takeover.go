package version

import (
	"context"
	"database/sql"

	"vpn-sub/internal/store"
)

// GuardSubscriptionTakeover 检查订阅切换或删除是否会使启用用户的组节点退出候选集。
// 传平台 ID 时一次评估该平台的所有订阅。未指定替代版本表示删除或切到静态版本。
func GuardSubscriptionTakeover(ctx context.Context, tx *sql.Tx, subscriptionID, platformID, replacement int64) error {
	pending, err := store.TakeoverPending(ctx, tx)
	if err != nil || !pending {
		return err
	}
	var linked bool
	err = tx.QueryRowContext(ctx, `WITH candidates AS (
		SELECT s.id, s.platform_id, v.version_no, s.current_version, candidate.value AS name
		FROM subscriptions s
		JOIN versions v ON v.owner_type = 'subscription' AND v.owner_id = s.id
		JOIN assembly_blueprints b ON b.version_id = v.id
		JOIN json_each(b.selection_json, '$.xray_candidates') candidate
		WHERE b.target_syntax IN ('clash-yaml', 'sr-subs', 'generic-subs')
		AND (v.version_no = s.current_version OR (s.id = ? AND v.version_no = ?))
	)
	SELECT EXISTS (
		SELECT 1 FROM candidates removed
		JOIN nodes n ON n.name = removed.name AND n.source = 'xray'
		JOIN group_nodes gn ON gn.node_id = n.id
		JOIN users u ON u.group_id = gn.group_id AND u.status = 'active'
		WHERE removed.version_no = removed.current_version
		AND (removed.id = ? OR removed.platform_id = ?)
		AND NOT EXISTS (
			SELECT 1 FROM candidates kept WHERE kept.name = removed.name AND (
				(kept.id != ? AND kept.platform_id != ? AND kept.version_no = kept.current_version)
				OR (kept.id = ? AND kept.version_no = ?)
			)
		)
	)`, subscriptionID, replacement, subscriptionID, platformID,
		subscriptionID, platformID, subscriptionID, replacement).Scan(&linked)
	if linked {
		return store.ErrTakeoverPending
	}
	return err
}
