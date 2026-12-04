package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const (
	KeyRecoveryTakeover     = "restore_takeover"
	RecoveryPendingTakeover = "pending_takeover"
	RecoveryActive          = "active"
)

var ErrTakeoverPending = errors.New("站点等待后台任务接管，请由管理员确认接管后重试")

// TakeoverPending 从当前数据库代次读取接管标记，旧站和普通 Setup 没有该标记。
func TakeoverPending(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var state string
	err := q.QueryRowContext(ctx, `SELECT value FROM system_config WHERE key = ?`, KeyRecoveryTakeover).Scan(&state)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("读取接管状态失败: %w", err)
	case state == RecoveryPendingTakeover:
		return true, nil
	case state == RecoveryActive:
		return false, nil
	default:
		return false, errors.New("接管状态无效")
	}
}

// CheckTakeover 同时支持任务准入和调用方事务内的写入准入。
func CheckTakeover(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	pending, err := TakeoverPending(ctx, q)
	if pending {
		return ErrTakeoverPending
	}
	return err
}

// TakeoverDone 仅用于唤醒调度，是否允许执行始终以数据库为准。
func (s *Store) TakeoverDone() <-chan struct{} { return s.takeoverDone }

// NotifyTakeover 在持久提交后唤醒本代次的调度，重复通知安全。
func (s *Store) NotifyTakeover() { s.takeoverOnce.Do(func() { close(s.takeoverDone) }) }
