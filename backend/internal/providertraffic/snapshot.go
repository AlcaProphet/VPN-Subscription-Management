package providertraffic

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// LatestSnapshot 保留最近尝试和同一绑定的最近成功样本。
type LatestSnapshot struct {
	AttemptedAt   time.Time
	ErrorCategory UpstreamErrorCategory
	SampledAt     time.Time
	Sample        *TrafficSample
}

// SaveLatestSnapshot 为仍可采集的当前绑定记录一次尝试。sample 为空时保留上次成功值。
func (s *Service) SaveLatestSnapshot(ctx context.Context, hostID, revision string, attemptedAt time.Time, sample *TrafficSample, category UpstreamErrorCategory) error {
	return s.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		available, err := s.basicModeAvailableTx(ctx, tx)
		if err != nil {
			return err
		}
		if !available {
			return ErrDiscarded
		}
		return writeLatestSnapshot(ctx, tx, hostID, revision, attemptedAt.UTC(), sample, category)
	})
}

func writeLatestSnapshot(ctx context.Context, tx *sql.Tx, hostID, revision string, attemptedAt time.Time, sample *TrafficSample, category UpstreamErrorCategory) error {
	var sampledAt, remaining, used, total, unit any
	if sample != nil {
		sampledAt, remaining, used, total, unit = attemptedAt, sample.Remaining, sample.Used, sample.Total, sample.Unit
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO provider_traffic_latest
		(host_id, binding_revision, attempted_at, error_category, sampled_at, remaining, used, total, unit)
		SELECT h.id, h.revision, ?, NULLIF(?, ''), ?, ?, ?, ?, ?
		FROM provider_traffic_hosts h JOIN provider_traffic_settings s ON s.id = h.settings_id
		LEFT JOIN provider_traffic_accounts a ON a.id = h.account_id
		WHERE h.id = ? AND h.revision = ? AND h.enabled = 1 AND s.enabled = 1
			AND (h.account_id IS NULL OR a.credential_revision IS NOT NULL)
		ON CONFLICT(host_id) DO UPDATE SET binding_revision = excluded.binding_revision,
			attempted_at = excluded.attempted_at, error_category = excluded.error_category,
			sampled_at = CASE WHEN excluded.sampled_at IS NOT NULL THEN excluded.sampled_at
				WHEN binding_revision = excluded.binding_revision THEN sampled_at END,
			remaining = CASE WHEN excluded.sampled_at IS NOT NULL THEN excluded.remaining
				WHEN binding_revision = excluded.binding_revision THEN remaining END,
			used = CASE WHEN excluded.sampled_at IS NOT NULL THEN excluded.used
				WHEN binding_revision = excluded.binding_revision THEN used END,
			total = CASE WHEN excluded.sampled_at IS NOT NULL THEN excluded.total
				WHEN binding_revision = excluded.binding_revision THEN total END,
			unit = CASE WHEN excluded.sampled_at IS NOT NULL THEN excluded.unit
				WHEN binding_revision = excluded.binding_revision THEN unit END`,
		attemptedAt, category, sampledAt, remaining, used, total, unit, hostID, revision)
	if err != nil {
		return fmt.Errorf("保存云服务商流量快照失败: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取快照更新行数失败: %w", err)
	}
	if affected == 0 {
		return ErrDiscarded
	}
	return nil
}

// LatestSnapshot 只读取与主机当前绑定修订匹配的站内快照。
func (s *Service) LatestSnapshot(ctx context.Context, hostID string) (*LatestSnapshot, error) {
	var snapshot LatestSnapshot
	var category sql.NullString
	var sampledAt sql.NullTime
	var remaining sql.NullFloat64
	var used, total *float64
	var unit sql.NullString
	err := s.store.DB().QueryRowContext(ctx, `SELECT l.attempted_at, l.error_category,
		l.sampled_at, l.remaining, l.used, l.total, l.unit
		FROM provider_traffic_latest l JOIN provider_traffic_hosts h
		ON h.id = l.host_id AND h.revision = l.binding_revision WHERE h.id = ?`, hostID).Scan(
		&snapshot.AttemptedAt, &category, &sampledAt, &remaining, &used, &total, &unit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取云服务商流量快照失败: %w", err)
	}
	snapshot.ErrorCategory = UpstreamErrorCategory(category.String)
	if sampledAt.Valid {
		snapshot.SampledAt = sampledAt.Time
		snapshot.Sample = &TrafficSample{Remaining: remaining.Float64, Used: used, Total: total, Unit: unit.String}
	}
	return &snapshot, nil
}
