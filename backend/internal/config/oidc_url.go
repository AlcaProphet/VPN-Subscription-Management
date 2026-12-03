// config/oidc_url.go：OIDC 站点地址的校验、规范化与回调地址解析（R31-05）。
package config

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"vpn-sub/internal/urlguard"
)

// OidcCallbackPath 本站真实注册的 OIDC 回调路径；路由注册与地址校验必须复用同一常量。
const OidcCallbackPath = "/api/auth/oidc/callback"

// RestoreCallbackMode 指定候选的独立回调地址如何处理，零值沿用备份。
type RestoreCallbackMode string

const (
	RestoreCallbackKeep     RestoreCallbackMode = "keep"
	RestoreCallbackDerive   RestoreCallbackMode = "derive"
	RestoreCallbackExplicit RestoreCallbackMode = "explicit"
)

var ErrRestoreAddresses = errors.New("请检查恢复的站点地址和 OIDC 回调地址")

type RestoreAddressChange struct {
	FrontendURL  string
	CallbackMode RestoreCallbackMode
	CallbackURL  string
}

// RestoreAddresses 只包含已通过校验的地址。LoginBaseURL 给出浏览器发起候选登录的站点入口。
type RestoreAddresses struct {
	FrontendURL  string `json:"frontend_url"`
	LoginBaseURL string `json:"login_base_url"`
	CallbackURL  string `json:"callback_url"`
}

// CheckRestoreAddresses 只校验已有站点地址。需要 OIDC 时须能解析最终回调。
func CheckRestoreAddresses(frontend, callback string, oidcEnabled bool) error {
	_, err := resolveRestoreAddresses(frontend, callback, oidcEnabled)
	return err
}

func resolveRestoreAddresses(frontend, callback string, oidcEnabled bool) (RestoreAddresses, error) {
	var addresses RestoreAddresses
	if frontend != "" {
		normalized, err := normalizeAndValidateFrontendURL(frontend)
		if err != nil {
			return addresses, ErrRestoreAddresses
		}
		addresses.FrontendURL = normalized
	}
	if callback != "" || oidcEnabled {
		resolved, err := ResolveOidcCallbackURL(callback, frontend)
		if err != nil {
			return addresses, ErrRestoreAddresses
		}
		addresses.CallbackURL = resolved
		addresses.LoginBaseURL = strings.TrimSuffix(resolved, OidcCallbackPath)
	}
	return addresses, nil
}

// GetRestoreAddressesTx 读取候选当前配置，为需要修正的旧地址返回安全提示。
func (s *Service) GetRestoreAddressesTx(ctx context.Context, tx *sql.Tx, oidcEnabled bool) (RestoreAddresses, error) {
	frontend, err := s.GetTx(ctx, tx, KeyFrontendURL)
	if err != nil {
		return RestoreAddresses{}, err
	}
	callback, err := s.GetTx(ctx, tx, KeyCallbackURL)
	if err != nil {
		return RestoreAddresses{}, err
	}
	return resolveRestoreAddresses(frontend, callback, oidcEnabled)
}

// UpdateRestoreAddressesTx 在同一事务校验完整的新地址组合，仅写入明确要求变更的字段。
func (s *Service) UpdateRestoreAddressesTx(ctx context.Context, tx *sql.Tx, change RestoreAddressChange,
	archiveCallback string, oidcEnabled bool) (RestoreAddresses, error) {
	frontend, err := s.GetTx(ctx, tx, KeyFrontendURL)
	if err != nil {
		return RestoreAddresses{}, err
	}
	currentCallback, err := s.GetTx(ctx, tx, KeyCallbackURL)
	if err != nil {
		return RestoreAddresses{}, err
	}
	if change.FrontendURL != "" {
		frontend, err = normalizeAndValidateFrontendURL(change.FrontendURL)
		if err != nil {
			return RestoreAddresses{}, ErrRestoreAddresses
		}
	}
	var callback string
	switch change.CallbackMode {
	case "", RestoreCallbackKeep:
		if change.CallbackURL != "" {
			return RestoreAddresses{}, ErrRestoreAddresses
		}
		callback = archiveCallback
	case RestoreCallbackDerive:
		if change.CallbackURL != "" {
			return RestoreAddresses{}, ErrRestoreAddresses
		}
	case RestoreCallbackExplicit:
		callback, err = normalizeAndValidateCallbackURL(change.CallbackURL)
		if err != nil {
			return RestoreAddresses{}, ErrRestoreAddresses
		}
	default:
		return RestoreAddresses{}, ErrRestoreAddresses
	}
	addresses, err := resolveRestoreAddresses(frontend, callback, oidcEnabled)
	if err != nil {
		return RestoreAddresses{}, err
	}
	if change.FrontendURL != "" {
		if err := s.SetTx(ctx, tx, KeyFrontendURL, frontend); err != nil {
			return RestoreAddresses{}, err
		}
	}
	if callback == "" && (change.CallbackMode == RestoreCallbackDerive || currentCallback != "") {
		if _, err := tx.ExecContext(ctx, `DELETE FROM system_config WHERE key = ?`, KeyCallbackURL); err != nil {
			return RestoreAddresses{}, err
		}
	} else if currentCallback != callback {
		if err := s.SetTx(ctx, tx, KeyCallbackURL, callback); err != nil {
			return RestoreAddresses{}, err
		}
	}
	return addresses, nil
}

// normalizeAndValidateFrontendURL 校验并规范化前端地址：绝对 http/https、host 非空，
// 禁止 userinfo/query/fragment；路径允许（兼容反代前缀），末尾连续斜杠会被移除。
func normalizeAndValidateFrontendURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: 前端地址不能为空", ErrBadRequest)
	}
	u, err := urlguard.ParseAbsoluteHTTPURL(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: 前端地址无效: %v", ErrBadRequest, err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	return strings.TrimRight(u.String(), "/"), nil
}

// normalizeAndValidateCallbackURL 校验并规范化独立回调地址：绝对 http/https、
// 路径精确为 OidcCallbackPath；host 允许任意值，跨 host Cookie 约束由界面提示。
func normalizeAndValidateCallbackURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: 回调地址不能为空", ErrBadRequest)
	}
	u, err := urlguard.ValidateOIDCCallbackURL(trimmed, OidcCallbackPath)
	if err != nil {
		return "", fmt.Errorf("%w: 回调地址无效: %v", ErrBadRequest, err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	return u.String(), nil
}

// ResolveOidcCallbackURL 解析真实 OIDC 最终使用的 redirect_uri：优先独立回调地址，
// 未设置时由 frontend_url 拼接 OidcCallbackPath。独立地址只做路径与 URL 安全校验，
// 允许任意 host；frontend_url 推导值允许带反代前缀，但本身必须是有效绝对地址。
func ResolveOidcCallbackURL(callbackURL, frontendURL string) (string, error) {
	if cb := strings.TrimSpace(callbackURL); cb != "" {
		return normalizeAndValidateCallbackURL(cb)
	}
	frontend := strings.TrimSpace(frontendURL)
	if frontend == "" {
		return "", fmt.Errorf("%w: 未配置前端地址，无法推导 OIDC 回调地址", ErrBadRequest)
	}
	normalized, err := normalizeAndValidateFrontendURL(frontend)
	if err != nil {
		return "", err
	}
	derived := normalized + OidcCallbackPath
	if _, err := urlguard.ParseAbsoluteHTTPURL(derived); err != nil {
		return "", fmt.Errorf("%w: 推导的 OIDC 回调地址无效: %v", ErrBadRequest, err)
	}
	return derived, nil
}
