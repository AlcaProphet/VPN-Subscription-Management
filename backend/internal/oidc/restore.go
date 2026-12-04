package oidc

import (
	"context"
	"database/sql"
	"encoding/hex"
	"strings"

	"vpn-sub/internal/config"
	"vpn-sub/internal/urlguard"
)

// RestoreFlow 是候选当前提供方的只读配置快照。明文凭据只用于进程内协议请求。
type RestoreFlow struct {
	Fingerprint string
	provider    string
	params      *Params
}

func ReadRestoreFlowTx(ctx context.Context, tx *sql.Tx, cfg *config.Service) (RestoreFlow, error) {
	settings := flowSettings{cfg: cfg, mode: "prod"}
	if err := settings.assertOidcEnabledTx(ctx, tx); err != nil {
		return RestoreFlow{}, err
	}
	provider, err := cfg.GetTx(ctx, tx, KeyProviderType)
	if err != nil {
		return RestoreFlow{}, err
	}
	if !config.IsKnownOIDCProvider(provider) {
		return RestoreFlow{}, ErrOidcFlowInvalid
	}
	if err := settings.rejectMockInProduction(provider); err != nil {
		return RestoreFlow{}, err
	}
	raw, err := cfg.GetTx(ctx, tx, "oidc_params_"+provider)
	if err != nil {
		return RestoreFlow{}, err
	}
	params, err := settings.parseParamsWithTx(ctx, tx, provider, raw)
	if err != nil {
		return RestoreFlow{}, err
	}
	if params.ClientID == "" || params.BaseURL == "" {
		return RestoreFlow{}, ErrOidcFlowInvalid
	}
	epoch, err := settings.readFlowEpochTx(ctx, tx)
	if err != nil {
		return RestoreFlow{}, err
	}
	return RestoreFlow{Fingerprint: flowConfigHash(settings.mode, epoch, provider, raw), provider: provider, params: params}, nil
}

func (p *Protocol) StartRestore(ctx context.Context, flow RestoreFlow, rec StateRecord) (authorizeURL, issuerDigest string, err error) {
	disc, err := p.restoreDiscovery(ctx, flow)
	if err != nil {
		return "", "", err
	}
	return authorizationURL(disc, flow.params, rec), restoreIssuerDigest(disc.Issuer), nil
}

// ExchangeRestore 只返回已验签的 subject，候选流程不进入正式用户查建链。
func (p *Protocol) ExchangeRestore(ctx context.Context, flow RestoreFlow, rec StateRecord, issuerDigest, responseIssuer, code string) (string, error) {
	disc, err := p.restoreDiscovery(ctx, flow)
	if err != nil {
		return "", err
	}
	if restoreIssuerDigest(disc.Issuer) != issuerDigest || responseIssuer != "" && disc.Issuer != responseIssuer {
		return "", ErrOidcFlowInvalid
	}
	id, err := p.exchangeReal(ctx, &rec, flow.params, disc, rec.RedirectURI, code)
	if err != nil {
		return "", err
	}
	return id.Subject, nil
}

func (p *Protocol) restoreDiscovery(ctx context.Context, flow RestoreFlow) (*Discovery, error) {
	if flow.params == nil || flow.provider == "mock" {
		return nil, ErrOidcFlowInvalid
	}
	disc, err := p.fetchDiscoveryForProvider(ctx, flow.provider, flow.params)
	if err != nil {
		return nil, err
	}
	// users 只保存 subject。候选沿用归档中的生效提供方作为 issuer 命名空间。
	// 兼容 Base URL 录入时省略末尾斜杠的提供方；签名令牌仍按 discovery 的原始 issuer 精确验证。
	expected := strings.TrimSuffix(flow.params.BaseURL, "/")
	if flow.params.Realm != "" {
		expected += "/realms/" + flow.params.Realm
	}
	issuer, err := urlguard.ParseAbsoluteHTTPURL(disc.Issuer)
	if err != nil || issuer.Scheme != "https" || strings.TrimSuffix(disc.Issuer, "/") != expected {
		return nil, ErrOidcFlowInvalid
	}
	return disc, nil
}

func restoreIssuerDigest(issuer string) string {
	sum := sha256Sum([]byte(issuer))
	return hex.EncodeToString(sum[:])
}
