package xray

import (
	"context"
	"database/sql"
	"errors"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

// GuardUserTakeover 检查现有账号的期望目标、已有推送以及换组后的目标。
// 调用方在同一写事务中继续本地变更，避免先做出会触发远端同步的修改。
func GuardUserTakeover(ctx context.Context, tx *sql.Tx, userID int64, newGroupID *int64) error {
	pending, err := store.TakeoverPending(ctx, tx)
	if err != nil || !pending {
		return err
	}
	advanced, err := advancedTakeoverEnabled(ctx, tx)
	if err != nil || !advanced {
		return err
	}
	checkDesired := true
	if newGroupID != nil {
		var groupID sql.NullInt64
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT group_id, status FROM users WHERE id = ?`, userID).Scan(&groupID, &status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if groupID.Valid && groupID.Int64 == *newGroupID {
			return nil
		}
		if status != "active" {
			// 非活跃用户不会推送新目标。已有绑定仍可能在换组后被移除。
			checkDesired = false
		}
	}
	var linked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM xray_users WHERE user_id = ?)`, userID).Scan(&linked); err != nil {
		return err
	}
	if linked {
		return store.ErrTakeoverPending
	}
	if !checkDesired {
		return nil
	}
	targets, err := targetsDB(ctx, tx, userID, nil)
	if err != nil {
		return err
	}
	if len(targets) > 0 {
		return store.ErrTakeoverPending
	}
	if newGroupID != nil {
		return guardDesiredTargets(ctx, tx, *newGroupID)
	}
	return nil
}

// GuardNewActiveUserTakeover 检查直接激活时会继承的组及公共目标。
func GuardNewActiveUserTakeover(ctx context.Context, tx *sql.Tx, groupID any) error {
	pending, err := store.TakeoverPending(ctx, tx)
	if err != nil || !pending {
		return err
	}
	advanced, err := advancedTakeoverEnabled(ctx, tx)
	if err != nil || !advanced {
		return err
	}
	return guardDesiredTargets(ctx, tx, groupID)
}

func advancedTakeoverEnabled(ctx context.Context, tx *sql.Tx) (bool, error) {
	var advanced bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM system_config WHERE key = ? AND LOWER(value) IN ('true','t','1'))`,
		config.KeyAdvancedMode).Scan(&advanced)
	return advanced, err
}

func guardDesiredTargets(ctx context.Context, tx *sql.Tx, groupID any) error {
	targets, err := targetsDB(ctx, tx, 0, groupID)
	if err != nil {
		return err
	}
	if len(targets) != 0 {
		return store.ErrTakeoverPending
	}
	return nil
}
