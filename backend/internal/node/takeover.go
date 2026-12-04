package node

import (
	"context"
	"database/sql"

	"vpn-sub/internal/store"
)

// guardNodeTakeover 按节点当前和更新后的可用性检查受影响用户及现有推送。
func guardNodeTakeover(ctx context.Context, tx *sql.Tx, id int64, enabled, public bool) error {
	pending, err := store.TakeoverPending(ctx, tx)
	if err != nil || !pending {
		return err
	}
	var linked bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM xray_users WHERE node_id = ?)
		OR EXISTS (
			SELECT 1 FROM nodes n JOIN xray_instances i ON i.id = n.instance_id
			WHERE n.id = ? AND n.allocatable = 1 AND n.missing = 0 AND i.enabled = 1
			AND (n.enabled = 1 OR ?)
			AND EXISTS (
				SELECT 1 FROM users u WHERE u.status = 'active'
				AND (n.is_public = 1 OR ? OR EXISTS (
					SELECT 1 FROM group_nodes gn WHERE gn.node_id = n.id AND gn.group_id = u.group_id
				))
			)
			AND EXISTS (
				SELECT 1 FROM subscriptions s
				JOIN versions v ON v.owner_type = 'subscription' AND v.owner_id = s.id AND v.version_no = s.current_version
				JOIN assembly_blueprints b ON b.version_id = v.id
				JOIN json_each(b.selection_json, '$.xray_candidates') candidate ON candidate.value = n.name
				WHERE b.target_syntax IN ('clash-yaml', 'sr-subs', 'generic-subs')
			)
		)`, id, id, enabled, public).Scan(&linked)
	if linked {
		return store.ErrTakeoverPending
	}
	return err
}
