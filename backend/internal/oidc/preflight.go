package oidc

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"vpn-sub/internal/config"
)

// CheckBackupConfiguration 复用参数读取及解密规则，静态核验所有持久化提供方。
// 返回当前提供方是否可用于候选登录；本站回调地址由恢复流程单独检查。
func CheckBackupConfiguration(ctx context.Context, db *sql.DB, cfg *config.Service, key []byte) (bool, error) {
	provider, err := cfg.Get(ctx, KeyProviderType)
	if err != nil {
		return false, err
	}
	enabled, err := cfg.GetBoolStrict(ctx, KeyConfigured, false)
	if err != nil {
		return false, err
	}
	if provider != "" && !config.IsKnownOIDCProvider(provider) {
		return false, errors.New("OIDC 提供方不受支持")
	}
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM system_config WHERE key GLOB 'oidc_params_*'`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	ready := false
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			return false, err
		}
		kind := strings.TrimPrefix(name, "oidc_params_")
		if kind == "mock" || !config.IsKnownOIDCProvider(kind) {
			return false, errors.New("OIDC 提供方不受支持")
		}
		params, err := inspectParamsRaw(kind, raw, key, nil)
		if err != nil {
			return false, err
		}
		if err := validateOIDCBaseURL(kind, params.State.BaseURL); err != nil {
			return false, err
		}
		switch config.EffectiveOidcParamsState(params.State) {
		case config.OidcParamsNotConfigured, config.OidcParamsMissingSecret:
		case config.OidcParamsUsable:
			if kind == provider {
				ready = params.State.ClientID != "" && params.State.BaseURL != ""
			}
		default:
			return false, errors.New("OIDC 参数或凭据无法读取")
		}
	}
	return enabled && ready, rows.Err()
}
