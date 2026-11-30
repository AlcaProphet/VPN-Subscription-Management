package providertraffic

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCollectorVPSAccountsRotateIndependently(t *testing.T) {
	for _, scenario := range []string{"reuse", "failure", "replace", "remove"} {
		t.Run(scenario, func(t *testing.T) {
			h := newCollectorHarness(t)
			ctx := context.Background()
			a, err := h.c.CreateVPSAccountWithHost(ctx, "账号 A", "synthetic-a",
				SaveHostInput{Name: "A1", InstanceID: "2001"})
			if err != nil {
				t.Fatal(err)
			}
			a1 := a.Hosts[0]
			a, err = h.c.SaveUsageHost(ctx, SaveHostInput{Provider: ProviderVPS, Name: "A2", InstanceID: "2002",
				AccountID: a1.AccountID, Credential: CredentialInput{Omitted: true}})
			if err != nil {
				t.Fatal(err)
			}
			a2 := a.Hosts[1]
			b, err := h.c.CreateVPSAccountWithHost(ctx, "账号 B", "synthetic-b",
				SaveHostInput{Name: "B1", InstanceID: "3001"})
			if err != nil {
				t.Fatal(err)
			}
			b1 := b.Hosts[2]
			for _, host := range []ProviderBinding{a1, a2, b1} {
				settings, err := h.c.SaveUsageHost(ctx, SaveHostInput{Provider: ProviderVPS, ID: host.ID, Name: host.Name,
					InstanceID: host.InstanceID, Revision: &host.EditRevision, Enabled: true,
					Credential: CredentialInput{Omitted: true}})
				if err != nil {
					t.Fatal(err)
				}
				switch host.ID {
				case a1.ID:
					a1, _ = findHost(settings, host.key())
				case a2.ID:
					a2, _ = findHost(settings, host.key())
				case b1.ID:
					b1, _ = findHost(settings, host.key())
				}
			}
			accounts, err := h.svc.VPSAccounts(ctx)
			if err != nil || len(accounts) != 2 {
				t.Fatalf("读取两账号失败: %+v, err = %v", accounts, err)
			}
			accountA, accountB := accounts[0], accounts[1]

			releaseA := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(releaseA) })
			var oldARenewals, newARenewals, bRenewals, bQueries atomic.Int32
			makeAccess := func(account string) string {
				return syntheticJWTValue(t, map[string]any{"exp": h.clock.Now().Add(time.Hour).Unix(), "sub": account})
			}
			accessA, accessNewA, accessB := makeAccess("A"), makeAccess("A-new"), makeAccess("B")
			setTestVPSFetcher(h.c, &fakeVPS{
				refresh: func(ctx context.Context, value string) (TokenPair, error) {
					switch value {
					case "synthetic-a":
						oldARenewals.Add(1)
						select {
						case <-releaseA:
						case <-ctx.Done():
							return TokenPair{}, ctx.Err()
						}
						if scenario == "failure" {
							return TokenPair{}, &UpstreamError{Category: UpstreamCredentialRejected}
						}
						return TokenPair{Token: accessA, Refresh: "synthetic-a-rotated"}, nil
					case "synthetic-a-replacement":
						newARenewals.Add(1)
						return TokenPair{Token: accessNewA, Refresh: "synthetic-a-replacement-rotated"}, nil
					case "synthetic-b":
						bRenewals.Add(1)
						return TokenPair{Token: accessB, Refresh: "synthetic-b-rotated"}, nil
					default:
						t.Error("续期使用了意外的凭据")
						return TokenPair{}, &UpstreamError{Category: UpstreamFailed}
					}
				},
				fetch: func(ctx context.Context, id, access string) (TrafficSample, error) {
					if id == b1.InstanceID {
						if access != accessB {
							t.Error("账号 B 资源请求应使用账号 B 的令牌")
						}
						current, err := h.svc.loadAccountCredential(ctx, b1.AccountID, b1.accountRevision)
						if err != nil || current != "synthetic-b-rotated" {
							t.Errorf("账号 B 查询资源前应先保存轮换结果: %v", err)
						}
						bQueries.Add(1)
					} else {
						expected := accessA
						if scenario == "replace" {
							expected = accessNewA
						}
						if access != expected || scenario == "remove" || scenario == "failure" {
							t.Error("账号 A 在错误的凭据或场景下查询了资源")
						}
					}
					return TrafficSample{Remaining: 9, Unit: UnitGB}, nil
				},
			})
			h.setTotal(t, true)
			for _, host := range []ProviderBinding{a1, a2} {
				sample := &TrafficSample{Remaining: 5, Unit: UnitGB}
				if err := h.svc.SaveLatestSnapshot(ctx, host.ID, host.Revision, h.clock.Now().Add(-time.Minute), sample, ""); err != nil {
					t.Fatal(err)
				}
			}
			h.start(t)
			defer unblock()
			h.waitCycle(t)
			waitForCondition(t, 5*time.Second, func() bool {
				h.c.mu.Lock()
				defer h.c.mu.Unlock()
				session := h.c.accounts[a1.AccountID]
				return session != nil && session.users == 2 && oldARenewals.Load() == 1 && bQueries.Load() == 1
			}, "账号 A 的两台主机等待续期时，账号 B 完成资源请求")

			_, err = h.c.CreateVPSAccountWithHost(ctx, "重复账号", "synthetic-b-rotated",
				SaveHostInput{Name: "重复凭据", InstanceID: "4001"})
			mustErrIs(t, err, ErrDuplicateVPSToken)
			_, err = h.c.UpdateVPSAccount(ctx, accountA.ID, accountA.EditRevision, accountA.Name,
				CredentialInput{Value: "synthetic-b-rotated"})
			mustErrIs(t, err, ErrDuplicateVPSToken)

			switch scenario {
			case "replace":
				settings, err := h.c.UpdateVPSAccount(ctx, accountA.ID, accountA.EditRevision, accountA.Name,
					CredentialInput{Value: "synthetic-a-replacement"})
				if err != nil {
					t.Fatal(err)
				}
				for _, host := range []ProviderBinding{a1, a2} {
					updated, _ := findHost(settings, host.key())
					if updated.Revision == host.Revision || updated.EditRevision == host.EditRevision || updated.Latest != nil {
						t.Fatal("人工换证应推进账号 A 的主机修订并清除旧快照")
					}
				}
			case "remove":
				for _, host := range []ProviderBinding{a1, a2} {
					if _, err := h.c.ClearHost(ctx, host.Provider, host.ID, host.EditRevision); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := h.c.DeleteVPSAccount(ctx, accountA.ID, accountA.EditRevision); err != nil {
					t.Fatal(err)
				}
			}
			unblock()
			waitForCondition(t, 5*time.Second, func() bool {
				h.c.mu.Lock()
				defer h.c.mu.Unlock()
				return len(h.c.state) == 0
			}, "两账号首轮采集结束")
			wantARenewals := int32(1)
			if scenario == "failure" {
				wantARenewals = 2
			}
			if oldARenewals.Load() != wantARenewals || bRenewals.Load() != 1 {
				t.Fatalf("续期次数不符，A = %d，B = %d", oldARenewals.Load(), bRenewals.Load())
			}
			if scenario == "replace" && newARenewals.Load() != 1 {
				t.Fatalf("账号 A 换证后的同账号主机应复用续期，续期次数 = %d", newARenewals.Load())
			}
			settings, err := h.svc.GetSettings(ctx)
			currentB, found := findHost(settings, b1.key())
			if err != nil || !found || currentB.Revision != b1.Revision || currentB.EditRevision != b1.EditRevision ||
				currentB.accountRevision != b1.accountRevision || currentB.Latest == nil || currentB.Latest.Sample == nil {
				t.Fatalf("账号 A 的变化不得改动账号 B 的主机修订或成功样本: %+v, err = %v", currentB, err)
			}
			_, err = h.c.UpdateVPSAccount(ctx, accountB.ID, accountB.EditRevision, "B 新名称", CredentialInput{Omitted: true})
			if err != nil {
				t.Fatal(err)
			}
			task, err := h.c.SubmitHostRefresh(ctx, b1.Provider, b1.ID, b1.EditRevision)
			if err != nil {
				t.Fatal(err)
			}
			waitForTask(t, h.c, task, TaskSucceeded)
			if bRenewals.Load() != 1 || bQueries.Load() != 2 {
				t.Fatal("账号 B 更名或账号 A 变化后应继续使用 B 的现有 Access Token")
			}
		})
	}
}

func TestCollectorVPSReattachingLastHostKeepsValidAccessToken(t *testing.T) {
	h := newCollectorHarness(t)
	ctx := context.Background()
	settings, err := h.c.CreateVPSAccountWithHost(ctx, "账号", "synthetic-refresh",
		SaveHostInput{Name: "首台主机", InstanceID: "2001"})
	if err != nil {
		t.Fatal(err)
	}
	host := settings.Hosts[0]
	access := syntheticJWTValue(t, map[string]any{"exp": h.clock.Now().Add(time.Hour).Unix()})
	var renewals, queries atomic.Int32
	setTestVPSFetcher(h.c, &fakeVPS{
		refresh: func(context.Context, string) (TokenPair, error) {
			renewals.Add(1)
			return TokenPair{Token: access, Refresh: "synthetic-rotated"}, nil
		},
		fetch: func(_ context.Context, _, token string) (TrafficSample, error) {
			if token != access {
				t.Error("资源请求应使用该账号的 Access Token")
			}
			queries.Add(1)
			return TrafficSample{Remaining: 1, Unit: UnitGB}, nil
		},
	})
	waitIdle := func() {
		t.Helper()
		waitForCondition(t, 5*time.Second, func() bool {
			h.c.mu.Lock()
			defer h.c.mu.Unlock()
			return len(h.c.state) == 0
		}, "该账号主机采集完成")
	}
	settings, err = h.c.SaveUsageHost(ctx, SaveHostInput{Provider: host.Provider, ID: host.ID,
		Name: host.Name, InstanceID: host.InstanceID, Revision: &host.EditRevision, Enabled: true,
		Credential: CredentialInput{Omitted: true}})
	if err != nil {
		t.Fatal(err)
	}
	host = settings.Hosts[0]
	h.setTotal(t, true)
	h.start(t)
	h.waitCycle(t)
	waitIdle()
	if renewals.Load() != 1 || queries.Load() != 1 {
		t.Fatalf("首采续期 = %d，资源查询 = %d", renewals.Load(), queries.Load())
	}
	if _, err := h.c.ClearHost(ctx, host.Provider, host.ID, host.EditRevision); err != nil {
		t.Fatal(err)
	}
	h.tick(t)
	in := SaveHostInput{Provider: host.Provider, AccountID: host.AccountID, Name: "替换主机",
		InstanceID: "2002", Credential: CredentialInput{Omitted: true}}
	settings, err = h.c.SaveUsageHost(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	replacement := settings.Hosts[0]
	in.ID, in.Revision, in.Enabled = replacement.ID, &replacement.EditRevision, true
	if _, err := h.c.SaveUsageHost(ctx, in); err != nil {
		t.Fatal(err)
	}
	waitIdle()
	if renewals.Load() != 1 || queries.Load() != 2 {
		t.Fatalf("保留账号后应复用有效令牌，续期 = %d，资源查询 = %d", renewals.Load(), queries.Load())
	}
}
