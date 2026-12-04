package restore

import (
	"context"
	"database/sql"

	"vpn-sub/internal/config"
	"vpn-sub/internal/providertraffic"
	"vpn-sub/internal/store"
)

type Takeover struct {
	store   *store.Store
	cfg     *config.Service
	traffic *providertraffic.Service
}

func NewTakeover(st *store.Store, cfg *config.Service, traffic *providertraffic.Service) *Takeover {
	return &Takeover{store: st, cfg: cfg, traffic: traffic}
}

type PoolTakeoverPlan struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	SyncTimeUTC string `json:"sync_time_utc"`
}

type CollectionTakeoverPlan struct {
	Enabled         bool `json:"enabled"`
	IntervalMinutes int  `json:"interval_minutes"`
}

type TakeoverStatus struct {
	State           string                 `json:"state"`
	Pools           []PoolTakeoverPlan     `json:"pool_auto_sync"`
	ProviderTraffic CollectionTakeoverPlan `json:"provider_traffic"`
	Xray            CollectionTakeoverPlan `json:"xray"`
}

func (s *Takeover) State(ctx context.Context) (string, error) {
	pending, err := store.TakeoverPending(ctx, s.store.DB())
	if err != nil {
		return "", err
	}
	if pending {
		return store.RecoveryPendingTakeover, nil
	}
	return store.RecoveryActive, nil
}

func (s *Takeover) Status(ctx context.Context) (TakeoverStatus, error) {
	state, err := s.State(ctx)
	if err != nil {
		return TakeoverStatus{}, err
	}
	status := TakeoverStatus{State: state, Pools: []PoolTakeoverPlan{}}
	traffic, err := s.traffic.GetSettings(ctx)
	if err != nil {
		return TakeoverStatus{}, err
	}
	status.ProviderTraffic = CollectionTakeoverPlan{Enabled: traffic.Enabled, IntervalMinutes: traffic.IntervalMinutes}
	status.Xray = CollectionTakeoverPlan{
		Enabled:         s.cfg.GetBool(ctx, config.KeyAdvancedMode, false),
		IntervalMinutes: max(1, s.cfg.GetInt(ctx, "xray_collect_interval_minutes", 10)),
	}
	rows, err := s.store.DB().QueryContext(ctx, `SELECT id, name, sync_time FROM rule_pools WHERE auto_sync = 1 ORDER BY id`)
	if err != nil {
		return TakeoverStatus{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var plan PoolTakeoverPlan
		if err := rows.Scan(&plan.ID, &plan.Name, &plan.SyncTimeUTC); err != nil {
			return TakeoverStatus{}, err
		}
		status.Pools = append(status.Pools, plan)
	}
	return status, rows.Err()
}

// Activate 先提交 SQLite，再唤醒本代次调度。重复提交复用已持久化的状态。
func (s *Takeover) Activate(ctx context.Context) error {
	var changed bool
	err := s.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		pending, err := store.TakeoverPending(ctx, tx)
		if err != nil || !pending {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE system_config SET value = ?, updated_at = CURRENT_TIMESTAMP WHERE key = ?`,
			store.RecoveryActive, store.KeyRecoveryTakeover)
		changed = err == nil
		return err
	})
	if err == nil && changed {
		s.store.NotifyTakeover()
	}
	return err
}
