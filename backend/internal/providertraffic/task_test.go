package providertraffic

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

func waitForTask(t *testing.T, c *Collector, task CollectionTask, status CollectionTaskStatus) CollectionTask {
	t.Helper()
	var current CollectionTask
	waitForCondition(t, 5*time.Second, func() bool {
		var err error
		current, err = c.HostRefreshTask(task.Provider, task.HostID, task.EditRevision, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Status != status && (current.Status == TaskSucceeded || current.Status == TaskFailed || current.Status == TaskDiscarded) {
			t.Fatalf("任务终态 = %s，期望 %s", current.Status, status)
		}
		return current.Status == status
	}, string(status))
	return current
}

func TestCollectorAsyncRefreshCommitsAfterRequestCancellation(t *testing.T) {
	h := newCollectorHarness(t)
	ctx := context.Background()
	var calls atomic.Int32
	started, release := make(chan struct{}, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	h.c.providers[ProviderKiwiVM].fetcher = &fakeKiwiVM{fetch: func(ctx context.Context, _, _ string) (TrafficSample, error) {
		switch calls.Add(1) {
		case 2:
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return TrafficSample{}, ctx.Err()
			}
			used, total := 2.0, 2.0
			return TrafficSample{Remaining: 0, Unit: UnitGiB, Used: &used, Total: &total}, nil
		case 4:
			return TrafficSample{Remaining: 19, Unit: UnitGiB}, nil
		default:
			return TrafficSample{}, &UpstreamError{Category: UpstreamUnavailable}
		}
	}}
	h.start(t)
	defer unblock()
	h.waitCycle(t)
	if _, err := h.c.SaveSiteSettings(ctx, true, true, 15); err != nil {
		t.Fatal(err)
	}
	in := SaveHostInput{Provider: ProviderKiwiVM, Name: "主机", Enabled: true, InstanceID: "1001",
		Credential: CredentialInput{Value: "synthetic-key"}}
	settings, err := h.c.SaveUsageHost(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	host := settings.Hosts[0]
	_, err = h.c.SubmitHostRefresh(ctx, host.Provider, host.ID, host.EditRevision)
	mustErrIs(t, err, ErrNotReady)
	if host.Enabled || calls.Load() != 0 {
		t.Fatal("新主机保存后应停用且无出站")
	}
	in.ID, in.Revision, in.Credential = host.ID, &host.EditRevision, CredentialInput{Omitted: true}
	settings, err = h.c.SaveUsageHost(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	host = settings.Hosts[0]
	waitForCondition(t, 5*time.Second, func() bool {
		settings, err := h.svc.GetSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		latest := settings.Hosts[0].Latest
		return latest != nil && latest.Sample == nil && latest.ErrorCategory == UpstreamUnavailable
	}, "首次失败快照")
	h.clock.Advance(time.Minute)

	slots := h.c.providers[ProviderKiwiVM].slots
	for range cap(slots) {
		slots <- struct{}{}
	}
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	task, err := h.c.SubmitHostRefresh(requestCtx, host.Provider, host.ID, host.EditRevision)
	if err != nil || task.Status != TaskQueued || task.ID == "" {
		t.Fatalf("受理 = %+v, err = %v", task, err)
	}
	duplicate, err := h.c.SubmitHostRefresh(ctx, host.Provider, host.ID, host.EditRevision)
	if err != nil || duplicate.ID != task.ID {
		t.Fatalf("重复受理 = %+v, err = %v", duplicate, err)
	}
	_, err = h.c.HostRefreshTask(host.Provider, host.ID, "wrong-revision", task.ID)
	mustErrIs(t, err, ErrCollectionTaskNotFound)
	_, err = h.c.HostRefreshTask(host.Provider, "wrong-host", host.EditRevision, task.ID)
	mustErrIs(t, err, ErrCollectionTaskNotFound)
	cancel()
	for range cap(slots) {
		<-slots
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("取消请求后采集任务没有继续执行")
	}
	waitForTask(t, h.c, task, TaskRunning)
	unblock()
	finished := waitForTask(t, h.c, task, TaskSucceeded)
	assertOK(t, finished.Result, 0, UnitGiB)
	snapshot, err := h.svc.LatestSnapshot(ctx, host.ID)
	if err != nil || snapshot == nil || snapshot.Sample == nil || snapshot.Sample.Used == nil ||
		*snapshot.Sample.Used != 2 || snapshot.Sample.Total == nil || *snapshot.Sample.Total != 2 ||
		!snapshot.SampledAt.Equal(h.clock.Now()) {
		t.Fatalf("成功任务应已提交完整样本: %+v, err = %v", snapshot, err)
	}

	h.clock.Advance(time.Minute)
	task, err = h.c.SubmitHostRefresh(ctx, host.Provider, host.ID, host.EditRevision)
	if err != nil {
		t.Fatal(err)
	}
	failed := waitForTask(t, h.c, task, TaskFailed)
	assertErrorResult(t, failed.Result, "无法连接服务商")
	lastAttempt := h.clock.Now()
	if _, err := h.st.DB().ExecContext(ctx, `CREATE TRIGGER synthetic_snapshot_failure
		BEFORE INSERT ON provider_traffic_latest
		BEGIN SELECT RAISE(ABORT, 'synthetic snapshot write failure'); END`); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Minute)
	task, err = h.c.SubmitHostRefresh(ctx, host.Provider, host.ID, host.EditRevision)
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTask(t, h.c, task, TaskFailed); got.Result.Status != "" {
		t.Fatalf("快照写入失败时任务不得发布结果: %+v", got)
	}
	latest, err := h.svc.LatestSnapshot(ctx, host.ID)
	if err != nil || latest == nil || !latest.AttemptedAt.Equal(lastAttempt) || latest.ErrorCategory != UpstreamUnavailable {
		t.Fatalf("快照写入失败应保留最近一次已提交尝试: %+v, err = %v", latest, err)
	}
	h.c.Stop()
	if _, err := h.c.SaveSiteSettings(ctx, false, true, 15); err != nil {
		t.Fatal(err)
	}
	databasePath := h.st.DBPath()
	reopened, err := store.Open(filepath.Dir(databasePath), filepath.Base(databasePath))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	cfg := config.NewService(reopened, h.log)
	restart := NewCollector(NewService(reopened, cfg, h.log), cfg, h.log)
	visible, err := restart.UsageResults(ctx)
	if err != nil || len(visible) != 1 || !visible[0].Paused || visible[0].Status != ResultError ||
		visible[0].Sample == nil || visible[0].Sample.Remaining != 0 || !visible[0].SampledAt.Equal(snapshot.SampledAt) {
		t.Fatalf("重开库应保留暂停状态、最近失败和原零值及采集时间: %+v, err = %v", visible, err)
	}
	if _, err := restart.SaveSiteSettings(ctx, false, false, 15); err != nil {
		t.Fatal(err)
	}
	visible, err = restart.UsageResults(ctx)
	if err != nil || len(visible) != 0 || calls.Load() != 4 {
		t.Fatalf("首页关闭后应为空且无额外出站: %+v, err = %v, calls = %d", visible, err, calls.Load())
	}
}

func TestCollectorAsyncQueuedRevisionAndLifecycle(t *testing.T) {
	for _, scenario := range []string{"edit", "pause-resume", "mode", "stop"} {
		t.Run(scenario, func(t *testing.T) {
			h := newCollectorHarness(t)
			ctx := context.Background()
			host := h.saveBinding(t, ProviderKiwiVM, true, "1001", "synthetic-key").Hosts[0]
			h.setTotal(t, true)
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var calls atomic.Int32
			h.c.providers[ProviderKiwiVM].fetcher = &fakeKiwiVM{fetch: func(ctx context.Context, _, _ string) (TrafficSample, error) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return TrafficSample{Remaining: 1, Unit: UnitGiB}, nil
			}}
			h.start(t)
			defer unblock()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("等待首采超时")
			}
			task, err := h.c.SubmitHostRefresh(ctx, host.Provider, host.ID, host.EditRevision)
			if err != nil || task.Status != TaskQueued {
				t.Fatalf("任务应排在首采后: %+v, err = %v", task, err)
			}

			switch scenario {
			case "edit":
				_, err = h.c.SaveUsageHost(ctx, SaveHostInput{Provider: host.Provider, ID: host.ID,
					Name: "修改名称", InstanceID: host.InstanceID, Revision: &host.EditRevision, Enabled: true,
					Credential: CredentialInput{Omitted: true}})
				if err != nil {
					t.Fatal(err)
				}
			case "pause-resume":
				h.setTotalAndSchedule(t, false)
				h.setTotalAndSchedule(t, true)
			case "mode":
				h.setAdvanced(t, true)
			case "stop":
				h.c.Stop()
			}
			unblock()
			waitForTask(t, h.c, task, TaskDiscarded)
			h.waitIdle(t)
			want := int32(1)
			if scenario == "pause-resume" {
				want = 2
			}
			if calls.Load() != want {
				t.Fatalf("排队任务失去资格后不得出站，调用 = %d，期望 %d", calls.Load(), want)
			}
		})
	}
}
