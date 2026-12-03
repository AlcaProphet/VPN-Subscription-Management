//go:build linux || darwin

package providertraffic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"vpn-sub/internal/backup"
)

func TestSnapshotRotationOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name                string
		status              int
		body                string
		commitFails, rebind bool
		block               bool
	}{
		{name: "上游明确拒绝", status: http.StatusUnauthorized},
		{name: "轮换结果不明", status: http.StatusOK, body: `{"token":"synthetic-access"}`, block: true},
		{name: "新凭据无法提交", status: http.StatusOK, body: `{"token":"synthetic-access","refresh":"synthetic-next"}`, commitFails: true, block: true},
		{name: "换证后旧结果丢弃", status: http.StatusOK, body: `{"token":"synthetic-access","refresh":"synthetic-next"}`, rebind: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCollectorHarness(t)
			h.setConfigured(t, true)
			settings := h.saveBinding(t, ProviderVPS, true, "2002", "synthetic-original")
			h.setTotal(t, true)
			binding := settings.Providers[1]
			sampledAt := h.clock.Now()
			save := func(remaining float64) {
				t.Helper()
				if err := h.svc.SaveLatestSnapshot(t.Context(), binding.ID, binding.Revision, sampledAt,
					&TrafficSample{Remaining: remaining, Unit: UnitGB}, ""); err != nil {
					t.Fatal(err)
				}
			}
			save(32)
			h.clock.Advance(time.Minute)
			if tc.commitFails {
				if _, err := h.st.DB().Exec(`CREATE TRIGGER synthetic_fail_rotation BEFORE UPDATE OF credential_ciphertext
					ON provider_traffic_accounts BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			started, unblocked := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(unblocked) })
			defer release()
			remote, _ := newVPSClientForTest(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				close(started)
				select {
				case <-unblocked:
					return testResponse(tc.status, tc.body), nil
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}))
			setTestVPSFetcher(h.c, &fakeVPS{
				refresh: remote.RefreshToken,
				fetch: func(context.Context, string, string) (TrafficSample, error) {
					return TrafficSample{}, errors.New("故障或过期修订不得查询资源")
				},
			})
			h.start(t)
			h.waitCycle(t)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("未发出续期请求")
			}
			svc := backup.NewService(h.st, filepath.Dir(h.st.DBPath()), "prod", h.log)
			svc.SetCredentialCheck(h.c.CaptureSnapshotCredentialCheck)
			consume := func(context.Context, backup.FixedSnapshot) error { return nil }
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
			err := svc.WithSnapshot(ctx, backup.Online, func(context.Context, backup.FixedSnapshot) error {
				return errors.New("续期尚未结束")
			})
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("快照应等待在途续期: %v", err)
			}
			if tc.rebind {
				settings = h.saveBinding(t, ProviderVPS, true, "2002", "synthetic-rebound")
				binding = settings.Providers[1]
				save(64)
			}
			release()
			h.waitIdle(t)
			err = svc.WithSnapshot(t.Context(), backup.Online, consume)
			if (tc.block && !errors.Is(err, backup.ErrRotation)) || (!tc.block && err != nil) {
				t.Fatalf("快照对续期结果的判定错误: %v", err)
			}
			latest, err := h.svc.LatestSnapshot(t.Context(), binding.ID)
			want := 32.0
			if tc.rebind {
				want = 64
			}
			if err != nil || latest == nil || latest.Sample == nil || latest.Sample.Remaining != want || !latest.SampledAt.Equal(sampledAt) {
				t.Fatalf("最近成功读数丢失或被旧结果覆盖: %+v %v", latest, err)
			}
			if tc.rebind {
				_, _, cred, err := h.svc.LoadCredential(t.Context(), ProviderVPS)
				if err != nil || cred != "synthetic-rebound" {
					t.Fatal("旧轮换结果覆盖了新凭据")
				}
			}
			if tc.block {
				if tc.commitFails {
					if _, err := h.st.DB().Exec(`DROP TRIGGER synthetic_fail_rotation`); err != nil {
						t.Fatal(err)
					}
				}
				h.saveBinding(t, ProviderVPS, true, "2002", "synthetic-rebound")
				if err := svc.WithSnapshot(t.Context(), backup.Online, consume); err != nil {
					t.Fatal(fmt.Errorf("重绑后未能重新备份: %w", err))
				}
			}
		})
	}
}
