package providertraffic

import (
	"context"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestProviderCatalogMetadata(t *testing.T) {
	h := newCollectorHarness(t)
	want := []ProviderMetadata{
		{
			ID: ProviderKiwiVM, Label: "搬瓦工", InstanceLabel: "VEID",
			CredentialLabel: "API Key", CredentialScope: CredentialHost,
			Metrics: TrafficMetrics{Remaining: true, Used: true, Total: true},
		},
		{
			ID: ProviderVPS, Label: "V.PS", InstanceLabel: "Service ID",
			CredentialLabel: "Refresh Token", CredentialScope: CredentialAccount,
			Metrics: TrafficMetrics{Remaining: true},
		},
	}
	got := h.svc.ProviderCatalog()
	if !slices.Equal(got, want) {
		t.Fatalf("平台目录 = %+v，期望 %+v", got, want)
	}
	got[0].Label = "修改副本"
	got[0].Metrics.Total = false
	if !slices.Equal(h.svc.ProviderCatalog(), want) {
		t.Fatal("修改元数据副本不应影响目录")
	}
}

func TestProviderCatalogAdditionalHostAdapter(t *testing.T) {
	h := newCollectorHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const provider Provider = "demo"
	const instance = "demo-101"
	const credential = "synthetic-demo-key"
	var calls atomic.Int32
	adapter := &fakeKiwiVM{fetch: func(_ context.Context, id, key string) (TrafficSample, error) {
		calls.Add(1)
		if id != instance || key != credential {
			t.Error("适配器未收到对应的实例和主机凭据")
		}
		return TrafficSample{Remaining: 24, Unit: UnitGiB}, nil
	}}
	h.svc.catalog = append(h.svc.catalog, providerDefinition{
		ProviderMetadata: ProviderMetadata{
			ID: provider, Label: "测试平台", InstanceLabel: "实例编号",
			CredentialLabel: "API Key", CredentialScope: CredentialHost,
			Metrics: TrafficMetrics{Remaining: true},
		},
		validateInstance: func(value string) bool { return value == instance },
		parallelism:      1,
		newAdapter:       func(*slog.Logger) upstreamAdapter { return upstreamAdapter{fetcher: adapter} },
	})
	c := NewCollector(h.svc, h.cfg, h.log)
	in := SaveBindingInput{
		Provider: provider, InstanceID: instance, Enabled: true,
		Credential: CredentialInput{Value: credential},
	}
	invalid := in
	invalid.Provider = "unknown"
	_, err := c.SaveBinding(ctx, invalid)
	mustErrIs(t, err, ErrUnknownProvider)
	_, err = c.ManualRefresh(ctx, invalid.Provider, "unknown")
	mustErrIs(t, err, ErrUnknownProvider)
	mustErrIs(t, c.startHostChain(ctx, legacyKey(invalid.Provider), triggerManual, nil), ErrUnknownProvider)
	invalid = in
	invalid.InstanceID = "101"
	_, err = c.SaveBinding(ctx, invalid)
	mustErrIs(t, err, ErrInvalidInstanceID)
	invalid = in
	invalid.Credential = CredentialInput{Omitted: true}
	_, err = c.SaveBinding(ctx, invalid)
	mustErrIs(t, err, ErrCredentialRequired)

	// 仅在临时测试库写入模拟平台时绕过 0003 的历史平台枚举约束。
	if _, err := h.st.DB().ExecContext(ctx, "PRAGMA ignore_check_constraints = ON"); err != nil {
		t.Fatal(err)
	}
	_, saveErr := c.SaveBinding(ctx, in)
	// 即使保存失败也恢复约束。
	_, resetErr := h.st.DB().ExecContext(context.Background(), "PRAGMA ignore_check_constraints = OFF")
	if saveErr != nil || resetErr != nil {
		t.Fatalf("写入测试主机或恢复约束失败: 保存 %v，恢复 %v", saveErr, resetErr)
	}
	h.saveBinding(t, ProviderVPS, false, "2001", "synthetic-refresh-token")
	h.saveBinding(t, ProviderKiwiVM, false, "1001", "synthetic-kiwivm-key")
	settings, err := h.svc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []Provider{ProviderKiwiVM, ProviderVPS, provider}
	for _, bindings := range [][]ProviderBinding{settings.Providers, settings.Hosts} {
		var order []Provider
		for _, binding := range bindings {
			order = append(order, binding.Provider)
		}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("平台顺序 = %v，期望 %v", order, wantOrder)
		}
	}
	binding := settings.Hosts[2]
	if binding.Name != "测试平台" || !binding.CredentialConfigured {
		t.Fatalf("测试平台主机投影异常: %+v", binding)
	}
	if slots := c.providers[provider].slots; cap(slots) != 1 {
		t.Fatalf("测试平台并发上限 = %d，期望 1", cap(slots))
	}
	// 等待关闭状态下的首轮结束，再验证开启总开关触发的自动分流。
	startupDone := make(chan struct{}, 1)
	c.testOnCycle = func() { startupDone <- struct{}{} }
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	select {
	case <-startupDone:
	case <-ctx.Done():
		t.Fatal("等待启动首轮超时")
	}
	if _, err := c.SetEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		return c.ResultForBinding(binding) != nil
	}, "采集测试平台主机")
	result := c.ResultForBinding(binding)
	assertOK(t, *result, 24, UnitGiB)
	if result.Provider != provider || calls.Load() != 1 {
		t.Fatalf("测试平台应仅采集一次，实际 %s / %d", result.Provider, calls.Load())
	}
}
