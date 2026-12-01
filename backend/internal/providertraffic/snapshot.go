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

// UsageResult 是可向成员展示的本地流量状态。
type UsageResult struct {
	Provider      Provider
	ProviderLabel string
	HostID        string
	Name          string
	Paused        bool
	HalfRemaining bool
	Status        ResultStatus
	Message       string
	SampledAt     time.Time
	Sample        *TrafficSample
}

// UsageResults 按独立首页开关读取已启用主机及快照。折半仅改变展示的余量。
func (c *Collector) UsageResults(ctx context.Context) ([]UsageResult, error) {
	settings, err := c.svc.homeSettings(ctx)
	if err != nil {
		return nil, err
	}
	results := make([]UsageResult, 0, len(settings.Hosts))
	if !settings.HomeEnabled {
		return results, nil
	}
	for _, binding := range settings.Hosts {
		if !binding.Enabled {
			continue
		}
		definition, _ := c.svc.catalog.lookup(binding.Provider)
		result := UsageResult{
			Provider: binding.Provider, ProviderLabel: definition.Label, HostID: binding.ID, Name: binding.Name, Paused: !settings.Enabled,
			HalfRemaining: binding.HalfRemaining, Status: ResultWaiting,
		}
		if latest := binding.Latest; latest != nil {
			result.Status = ResultOK
			if latest.ErrorCategory != "" {
				result.Status = ResultError
				result.Message = latest.ErrorCategory.Message()
			}
			result.SampledAt, result.Sample = latest.SampledAt, latest.Sample
			if binding.HalfRemaining && result.Sample != nil {
				result.Sample.Remaining /= 2
			}
		}
		results = append(results, result)
	}
	return results, nil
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
	return s.latestSnapshot(ctx, hostID, "")
}

type snapshotRow struct {
	attemptedAt, sampledAt sql.NullTime
	category, unit         sql.NullString
	remaining              sql.NullFloat64
	used, total            *float64
}

func (row snapshotRow) snapshot() *LatestSnapshot {
	if !row.attemptedAt.Valid {
		return nil
	}
	snapshot := &LatestSnapshot{
		AttemptedAt:   row.attemptedAt.Time,
		ErrorCategory: UpstreamErrorCategory(row.category.String),
	}
	if row.sampledAt.Valid {
		snapshot.SampledAt = row.sampledAt.Time
		snapshot.Sample = &TrafficSample{Remaining: row.remaining.Float64, Used: row.used, Total: row.total, Unit: row.unit.String}
	}
	return snapshot
}

func (s *Service) latestSnapshot(ctx context.Context, hostID, revision string) (*LatestSnapshot, error) {
	var row snapshotRow
	err := s.store.DB().QueryRowContext(ctx, `SELECT l.attempted_at, l.error_category,
		l.sampled_at, l.remaining, l.used, l.total, l.unit
		FROM provider_traffic_latest l JOIN provider_traffic_hosts h
		ON h.id = l.host_id AND h.revision = l.binding_revision
		WHERE h.id = ? AND (? = '' OR h.revision = ?)`, hostID, revision, revision).Scan(
		&row.attemptedAt, &row.category, &row.sampledAt, &row.remaining, &row.used, &row.total, &row.unit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取云服务商流量快照失败: %w", err)
	}
	return row.snapshot(), nil
}

// commitCollection 在同一个短写事务中复核采集资格、修订和生命周期，再更新快照。
func (s *Service) commitCollection(ctx context.Context, key hostKey, revision collectionRevision,
	attemptedAt time.Time, sample *TrafficSample, category UpstreamErrorCategory, check func() error) (ProviderBinding, error) {
	var binding ProviderBinding
	err := s.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		available, err := s.basicModeAvailableTx(ctx, tx)
		if err != nil {
			return err
		}
		if !available {
			return ErrDiscarded
		}
		binding, err = readCollectionBinding(ctx, tx, key)
		if err != nil {
			return discardOnIneligible(err)
		}
		if !revision.matches(binding) {
			return ErrDiscarded
		}
		if err := check(); err != nil {
			return err
		}
		return writeLatestSnapshot(ctx, tx, key.id, binding.Revision, attemptedAt, sample, category)
	})
	// database/sql 可能在取消后先回滚，使提交返回 ErrTxDone。
	if ctx.Err() != nil && errors.Is(err, sql.ErrTxDone) {
		return ProviderBinding{}, ctx.Err()
	}
	return binding, err
}
