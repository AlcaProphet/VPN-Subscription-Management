package providertraffic

import (
	"context"
	"log/slog"
)

// Provider 是内置服务商的稳定标识。
type Provider string

const (
	ProviderKiwiVM Provider = "kiwivm"
	ProviderVPS    Provider = "vps"
)

// CredentialScope 表示凭据保存在主机还是账号上。
type CredentialScope string

const (
	CredentialHost    CredentialScope = "host"
	CredentialAccount CredentialScope = "account"
)

// TrafficMetrics 描述平台支持的流量指标。
type TrafficMetrics struct {
	Remaining bool `json:"remaining"`
	Used      bool `json:"used"`
	Total     bool `json:"total"`
}

// ProviderMetadata 只包含表单和展示所需的静态信息。
type ProviderMetadata struct {
	ID              Provider        `json:"id"`
	Label           string          `json:"label"`
	InstanceLabel   string          `json:"instance_label"`
	CredentialLabel string          `json:"credential_label"`
	CredentialScope CredentialScope `json:"credential_scope"`
	Metrics         TrafficMetrics  `json:"metrics"`
}

type remainingFetcher interface {
	FetchRemaining(ctx context.Context, instanceID, credential string) (TrafficSample, error)
}

type refreshTokenFunc func(context.Context, string) (TokenPair, error)

type upstreamAdapter struct {
	fetcher remainingFetcher
	refresh refreshTokenFunc
}

type providerDefinition struct {
	ProviderMetadata
	validateInstance func(string) bool
	parallelism      int
	newAdapter       func(*slog.Logger) upstreamAdapter
}

type providerCatalog []providerDefinition

// builtinProviderCatalog 按展示顺序定义平台。服务构造后只读取该目录。
func builtinProviderCatalog() providerCatalog {
	return providerCatalog{
		{
			ProviderMetadata: ProviderMetadata{
				ID: ProviderKiwiVM, Label: "Bandwagon", InstanceLabel: "VEID",
				CredentialLabel: "API Key", CredentialScope: CredentialHost,
				Metrics: TrafficMetrics{Remaining: true, Used: true, Total: true},
			},
			validateInstance: validInstanceID,
			parallelism:      2,
			newAdapter: func(log *slog.Logger) upstreamAdapter {
				return upstreamAdapter{fetcher: NewKiwiVMClient(log)}
			},
		},
		{
			ProviderMetadata: ProviderMetadata{
				ID: ProviderVPS, Label: "V.PS", InstanceLabel: "Service ID",
				CredentialLabel: "Refresh Token", CredentialScope: CredentialAccount,
				Metrics: TrafficMetrics{Remaining: true},
			},
			validateInstance: validInstanceID,
			parallelism:      2,
			newAdapter: func(log *slog.Logger) upstreamAdapter {
				client := NewVPSClient(log)
				return upstreamAdapter{fetcher: client, refresh: client.RefreshToken}
			},
		},
	}
}

func (c providerCatalog) lookup(provider Provider) (providerDefinition, bool) {
	for _, definition := range c {
		if definition.ID == provider {
			return definition, true
		}
	}
	return providerDefinition{}, false
}

func validInstanceID(value string) bool {
	if value == "" || value[0] < '1' || value[0] > '9' {
		return false
	}
	for i := 1; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}
