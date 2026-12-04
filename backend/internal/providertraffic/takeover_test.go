package providertraffic

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"vpn-sub/internal/store"
)

func TestProviderTakeoverPausesRotationAndRetainsLastSuccess(t *testing.T) {
	ctx := t.Context()
	h := newCollectorHarness(t)
	h.setConfigured(t, true)
	if _, err := h.svc.SaveSiteSettings(ctx, true, true, defaultIntervalMinutes); err != nil {
		t.Fatal(err)
	}
	settings := h.saveBinding(t, ProviderVPS, true, "2002", "fixture-stale-refresh")
	binding := settings.Providers[1]
	if _, err := h.st.DB().ExecContext(ctx, `UPDATE provider_traffic_hosts SET half_remaining = 1 WHERE id = ?`, binding.ID); err != nil {
		t.Fatal(err)
	}
	oldAt := h.clock.Now().Add(-time.Hour)
	if err := h.svc.SaveLatestSnapshot(ctx, binding.ID, binding.Revision, oldAt,
		&TrafficSample{Remaining: 7, Unit: UnitGB}, ""); err != nil {
		t.Fatal(err)
	}
	if err := h.cfg.Set(ctx, store.KeyRecoveryTakeover, store.RecoveryPendingTakeover); err != nil {
		t.Fatal(err)
	}
	var refreshes, queries, kiwiCalls atomic.Int64
	access := syntheticJWTValue(t, map[string]any{"exp": h.clock.Now().Add(time.Hour).Unix()})
	setTestVPSFetcher(h.c, &fakeVPS{
		refresh: func(_ context.Context, refresh string) (TokenPair, error) {
			refreshes.Add(1)
			if refresh == "fixture-stale-refresh" {
				return TokenPair{}, &UpstreamError{Category: UpstreamCredentialRejected}
			}
			if refresh != "fixture-rebound-refresh" {
				t.Errorf("续期收到意外的测试凭据")
			}
			return TokenPair{Token: access, Refresh: "fixture-rotated-refresh"}, nil
		},
		fetch: func(_ context.Context, _, _ string) (TrafficSample, error) {
			queries.Add(1)
			return TrafficSample{Remaining: 9, Unit: UnitGB}, nil
		},
	})
	h.c.providers[ProviderKiwiVM].fetcher = &fakeKiwiVM{fetch: func(context.Context, string, string) (TrafficSample, error) {
		kiwiCalls.Add(1)
		return TrafficSample{Remaining: 6, Unit: UnitGB}, nil
	}}
	h.start(t)
	h.waitCycle(t)
	h.tick(t)
	h.saveBindingAndSchedule(t, ProviderKiwiVM, true, "1001", "fixture-key")
	if _, err := h.c.ManualRefresh(ctx, ProviderVPS, binding.EditRevision); !errors.Is(err, store.ErrTakeoverPending) {
		t.Fatalf("手动采集未暂停: %v", err)
	}
	task, err := h.c.SubmitHostRefresh(ctx, ProviderVPS, binding.ID, binding.EditRevision)
	if !errors.Is(err, store.ErrTakeoverPending) || task.ID != "" {
		t.Fatalf("手动任务被受理: %+v %v", task, err)
	}
	h.waitIdle(t)
	if refreshes.Load()+queries.Load()+kiwiCalls.Load() != 0 {
		t.Fatal("接管前触发了远端采集或续期")
	}
	wantReading := func(remaining float64, sampledAt time.Time, category UpstreamErrorCategory) {
		t.Helper()
		latest, err := h.svc.LatestSnapshot(ctx, binding.ID)
		if err != nil || latest == nil || latest.Sample == nil || latest.Sample.Remaining != remaining ||
			!latest.SampledAt.Equal(sampledAt) || latest.ErrorCategory != category {
			t.Fatalf("最近成功读数异常: %+v, %v", latest, err)
		}
	}
	wantReading(7, oldAt, "")
	usage, err := h.c.UsageResults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, result := range usage {
		if result.HostID == binding.ID {
			found = result.HalfRemaining && result.Sample != nil && result.Sample.Remaining == 3.5 && result.SampledAt.Equal(oldAt)
		}
	}
	if !found {
		t.Fatal("等待接管时首页未正常展示原读数和折半设置")
	}
	if err := h.cfg.Set(ctx, store.KeyRecoveryTakeover, store.RecoveryActive); err != nil {
		t.Fatal(err)
	}
	h.st.NotifyTakeover()
	h.st.NotifyTakeover()
	h.waitCycle(t)
	h.waitIdle(t)
	if refreshes.Load() != 1 || queries.Load() != 0 || kiwiCalls.Load() != 1 {
		t.Fatal("确认接管未按原设置唤醒一次或错误地继续使用被拒的凭据")
	}
	wantReading(7, oldAt, UpstreamCredentialRejected)
	h.clock.Advance(time.Minute)
	h.saveBindingAndSchedule(t, ProviderVPS, true, "2002", "fixture-rebound-refresh")
	h.waitIdle(t)
	wantReading(9, h.clock.Now(), "")
	if refreshes.Load() != 2 || queries.Load() != 1 {
		t.Fatal("重新绑定后未完成续期和采集")
	}
}
