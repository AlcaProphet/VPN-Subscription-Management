package config

import (
	"context"
	"errors"
	"testing"
)

// TestR3106ProductionAdminRejectsMock SaveOidc/GetOidc 在 Production 下拒绝 mock 且保留只读历史配置。
func TestR3106ProductionAdminRejectsMock(t *testing.T) {
	ctx := context.Background()
	st, svc := newTestAdminWithMode(t, &mockOidcOps{configured: true}, "prod")
	before := readSystemConfigSnapshot(t, st)

	if err := svc.SaveOidc(ctx, OidcSettings{ProviderType: "mock", FrontendURL: "https://app.example.com"}); !errors.Is(err, ErrMockModeRestricted) {
		t.Fatalf("Production SaveOidc(mock) 应返回 ErrMockModeRestricted，实际: %v", err)
	}
	after := readSystemConfigSnapshot(t, st)
	if !equalStringMap(before, after) {
		t.Fatalf("Production 拒绝 mock 后不得写配置:\nbefore=%v\nafter=%v", before, after)
	}

	// 直接造历史 mock 配置：管理端只读回显应保留，并给出 Production 警示。
	if err := svc.cfg.Set(ctx, oidcKeyProviderType, "mock"); err != nil {
		t.Fatalf("写入历史 mock provider 失败: %v", err)
	}
	if err := svc.cfg.Set(ctx, oidcKeyConfigured, "true"); err != nil {
		t.Fatalf("写入 oidc_configured 失败: %v", err)
	}
	got, err := svc.GetOidc(ctx)
	if err != nil {
		t.Fatalf("GetOidc 应只读返回历史 mock 配置: %v", err)
	}
	if got.ProviderType != "mock" || got.ParamsWarning != OidcWarningMockProduction {
		t.Fatalf("Production mock GET 应只读保留并提示切换，实际: %+v", got)
	}
	if stored, _ := svc.cfg.Get(ctx, oidcKeyProviderType); stored != "mock" {
		t.Fatalf("只读查看不得自动删除历史 mock 参数，provider=%q", stored)
	}
}

// TestR3106DevMockSaveStillWorks Dev 下 SaveOidc 原有 mock 路径保持可用。
func TestR3106DevMockSaveStillWorks(t *testing.T) {
	ctx := context.Background()
	ops := &mockOidcOps{configured: true}
	_, svc := newTestAdminWithMode(t, ops, "dev")
	if err := svc.SaveOidc(ctx, OidcSettings{ProviderType: "mock", FrontendURL: "https://app.example.com"}); err != nil {
		t.Fatalf("Dev SaveOidc(mock) 应成功: %v", err)
	}
	if len(ops.saveCalls) != 1 {
		t.Fatalf("Dev mock 保存应调用一次 SaveParams，实际 %d", len(ops.saveCalls))
	}
	if stored, _ := svc.cfg.Get(ctx, oidcKeyProviderType); stored != "mock" {
		t.Fatalf("Dev mock provider 应写入，实际 %q", stored)
	}
}

// TestR3106CheckProductionOIDC 导入校验独立于本地登录与 oidc_configured，按 key 存在性整体拒绝。
func TestR3106CheckProductionOIDC(t *testing.T) {
	cases := []struct {
		name string
		cfg  map[string]string
	}{
		{
			name: "生效类型 mock",
			cfg: map[string]string{
				KeyConfigured:        "true",
				KeyAllowLocalLogin:   "true",
				"oidc_configured":    "false",
				"oidc_provider_type": "mock",
			},
		},
		{
			name: "仅空 oidc_params_mock",
			cfg: map[string]string{
				KeyConfigured:      "true",
				KeyAllowLocalLogin: "true",
				"oidc_params_mock": "",
			},
		},
		{
			name: "非空 oidc_params_mock 且本地登录关闭",
			cfg: map[string]string{
				KeyConfigured:      "true",
				KeyAllowLocalLogin: "false",
				"oidc_configured":  "true",
				"oidc_params_mock": `{"base_url":"","client_id":""}`,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, cfg := newTestStore(t)
			for key, value := range tc.cfg {
				if err := cfg.Set(t.Context(), key, value); err != nil {
					t.Fatal(err)
				}
			}
			if err := cfg.CheckProductionOIDC(t.Context()); !errors.Is(err, ErrMockModeRestricted) {
				t.Fatalf("含 mock 配置应返回 ErrMockModeRestricted，实际: %v", err)
			}
		})
	}
}
