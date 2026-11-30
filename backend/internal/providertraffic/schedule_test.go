package providertraffic

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestCollectorScheduleResetsFromCommittedChange(t *testing.T) {
	h := newCollectorHarness(t)
	h.c.testCycle = nil
	h.saveBinding(t, ProviderKiwiVM, true, "1001", "synthetic-key")
	h.setTotal(t, true)
	ctx := context.Background()
	var calls atomic.Int32
	h.c.providers[ProviderKiwiVM].fetcher = &fakeKiwiVM{fetch: func(context.Context, string, string) (TrafficSample, error) {
		calls.Add(1)
		return TrafficSample{Remaining: 1, Unit: UnitGiB}, nil
	}}
	type timer struct {
		delay   time.Duration
		tick    chan time.Time
		stopped chan struct{}
	}
	timers := make(chan timer, 16)
	h.c.newTimer = func(delay time.Duration) (<-chan time.Time, func()) {
		clockTimer := timer{delay: delay, tick: make(chan time.Time, 1), stopped: make(chan struct{})}
		timers <- clockTimer
		return clockTimer.tick, func() { close(clockTimer.stopped) }
	}
	nextTimer := func(delay time.Duration) timer {
		t.Helper()
		select {
		case got := <-timers:
			if got.delay != delay {
				t.Fatalf("计时长度 = %v，期望 %v", got.delay, delay)
			}
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("未建立采集计时")
			return timer{}
		}
	}
	save := func(enabled, visible bool, minutes int) {
		t.Helper()
		if _, err := h.c.SaveSiteSettings(ctx, enabled, visible, minutes); err != nil {
			t.Fatal(err)
		}
	}
	assertDeadline := func(expected time.Time) {
		t.Helper()
		h.c.settingsMu.Lock()
		defer h.c.settingsMu.Unlock()
		if !h.c.deadline.Equal(expected) {
			t.Fatalf("计划采集时间 = %v，期望 %v", h.c.deadline, expected)
		}
	}
	assertCalls := func(expected int32) {
		t.Helper()
		h.waitIdle(t)
		if got := calls.Load(); got != expected {
			t.Fatalf("出站调用 = %d，期望 %d", got, expected)
		}
	}

	h.start(t)
	initialDeadline := h.clock.Now().Add(15 * time.Minute)
	assertDeadline(initialDeadline)
	h.waitCycle(t)
	initial := nextTimer(15 * time.Minute)
	assertCalls(1)
	h.clock.Advance(7 * time.Minute)
	save(true, true, 15)
	save(true, true, 15)
	for _, invalid := range []int{4, 1441} {
		_, err := h.c.SaveSiteSettings(ctx, true, true, invalid)
		mustErrIs(t, err, ErrInvalidInterval)
	}
	assertDeadline(initialDeadline)
	assertCalls(1)

	save(true, true, 5)
	short := nextTimer(5 * time.Minute)
	select {
	case <-initial.stopped:
	default:
		t.Fatal("改周期后应停止原计时器")
	}
	h.clock.Advance(5 * time.Minute)
	short.tick <- h.clock.Now()
	h.waitCycle(t)
	previous := nextTimer(5 * time.Minute)
	assertCalls(2)

	save(true, true, 1440)
	long := nextTimer(24 * time.Hour)
	longDeadline := h.clock.Now().Add(24 * time.Hour)
	h.clock.Advance(5 * time.Minute)
	previous.tick <- h.clock.Now()
	// 模拟旧计时事件已经被循环取出、但在周期更新后才获得设置锁。
	h.c.runCycle(ctx)
	assertDeadline(longDeadline)
	assertCalls(2)

	save(false, true, 1440)
	select {
	case <-long.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("暂停后应停止计时")
	}
	assertDeadline(time.Time{})
	h.clock.Advance(24 * time.Hour)
	h.c.runCycle(ctx)
	assertCalls(2)

	save(true, true, 5)
	nextTimer(5 * time.Minute)
	assertDeadline(h.clock.Now().Add(5 * time.Minute))
	assertCalls(3)
}
