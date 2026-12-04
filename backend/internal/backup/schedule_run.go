package backup

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

// Run 只为从当前时刻计算出的下一个时点设置计时器。恢复接管或计划变更时重新计算。
func (s *ScheduleService) Run(ctx context.Context) {
	if s.jobs.backup.mode != "prod" {
		return
	}
	takeover := s.store.TakeoverDone()
	for ctx.Err() == nil {
		plan, due, err := s.nextRun(ctx)
		var wakeAt time.Time
		switch {
		case err != nil:
			if ctx.Err() == nil {
				s.jobs.backup.log.Warn("读取定时备份计划失败", "err", err)
			}
			wakeAt = s.now().Add(time.Minute)
		case !due.IsZero():
			wakeAt = s.now().Add(time.Minute)
			if due.Before(wakeAt) || due.Equal(wakeAt) {
				wakeAt = due
			}
		case plan.Enabled:
			// 稀有日历组合可能暂时落在五年窗口以外。
			wakeAt = s.now().Add(24 * time.Hour)
		}
		var tick <-chan time.Time
		var timer *time.Timer
		if !wakeAt.IsZero() {
			timer = time.NewTimer(wakeAt.Sub(s.now()))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-takeover:
			takeover = nil
		case <-tick:
			if !due.IsZero() && wakeAt.Equal(due) {
				s.fire(ctx, plan.Generation, due)
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (s *ScheduleService) nextRun(ctx context.Context) (savedSchedule, time.Time, error) {
	plan, err := s.load(ctx)
	if err != nil || !plan.Enabled {
		return plan, time.Time{}, err
	}
	configured, err := s.cfg.GetBoolStrict(ctx, config.KeyConfigured, false)
	if err != nil || !configured {
		return savedSchedule{}, time.Time{}, err
	}
	pending, err := store.TakeoverPending(ctx, s.store.DB())
	if err != nil || pending {
		return savedSchedule{}, time.Time{}, err
	}
	calendar, err := parseScheduleCalendar(plan.Cron, plan.Timezone)
	if err != nil {
		return savedSchedule{}, time.Time{}, err
	}
	now := s.now().UTC()
	if plan.EffectiveAt.After(now) {
		now = plan.EffectiveAt
	}
	return plan, calendar.next(now, now.AddDate(5, 0, 0)), nil
}

func (s *ScheduleService) fire(ctx context.Context, generation string, due time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now := s.now(); now.Before(due) || !now.Before(due.Add(time.Minute)) {
		return
	}
	var slot scheduleSlot
	var plan savedSchedule
	var password string
	var passwordErr error
	err := s.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		configured, err := s.cfg.GetTx(ctx, tx, config.KeyConfigured)
		if err != nil || configured != "true" {
			return err
		}
		pending, err := store.TakeoverPending(ctx, tx)
		if err != nil || pending {
			return err
		}
		raw, err := s.cfg.GetTx(ctx, tx, config.KeyBackupSchedule)
		if err != nil {
			return err
		}
		plan, err = decodeSchedule(raw)
		if err != nil || !plan.Enabled || plan.Generation != generation || !due.After(plan.EffectiveAt) {
			return err
		}
		calendar, err := parseScheduleCalendar(plan.Cron, plan.Timezone)
		if err != nil || !calendar.next(due.Add(-time.Nanosecond), due).Equal(due) {
			return err
		}
		slot = scheduleSlot{Generation: generation, Timezone: plan.Timezone,
			LocalMinute: due.In(calendar.zone).Format(localMinuteFormat), RetentionDays: plan.RetentionDays}
		if plan.Envelope == AgeV1 {
			key, err := s.cfg.GetSigningKeyTx(ctx, tx)
			if err != nil {
				passwordErr = errors.Join(errScheduleKey, err)
			} else {
				password, passwordErr = plan.password(key)
			}
		}
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			s.jobs.backup.log.Warn("核对定时备份准入失败", "err", err)
		}
		return
	}
	if slot.Generation == "" || ctx.Err() != nil || !s.now().Before(due.Add(time.Minute)) {
		return
	}
	err = s.jobs.submitScheduled(ctx, slot, due, JobRequest{Mode: Online, Envelope: plan.Envelope, Password: password}, plan.checkSnapshot, passwordErr)
	if err != nil {
		s.jobs.backup.log.Warn("登记定时备份未完成", "scheduled_for", due.UTC(), "err", err)
		s.last = &Job{ID: slot.id(), State: JobFailed, Mode: Online, Envelope: plan.Envelope,
			CreatedAt: s.now().UTC(), ScheduledFor: due.UTC(), Error: ErrArtifactStorage.Error()}
	}
}
