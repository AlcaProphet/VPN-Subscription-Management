package providertraffic

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"vpn-sub/internal/config"
)

// CheckBackupTraffic 只读取主机、账号和采集状态。旧前缀的数据先按其当时的
// 凭据布局检查，迁移后再核对账号作用域与读数的绑定修订。
func CheckBackupTraffic(ctx context.Context, db *sql.DB, key []byte, version int) error {
	switch version {
	case 1: // 0002 首次引入流量设置。
		return nil
	case 2:
		return checkTrafficCredentials(ctx, db, key, `
			SELECT kiwivm_credential_ciphertext FROM provider_traffic_settings WHERE kiwivm_credential_ciphertext IS NOT NULL
			UNION ALL SELECT vps_credential_ciphertext FROM provider_traffic_settings WHERE vps_credential_ciphertext IS NOT NULL`)
	case 3:
		return checkTrafficCredentials(ctx, db, key, `
			SELECT credential_ciphertext FROM provider_traffic_hosts WHERE credential_ciphertext IS NOT NULL
			UNION ALL SELECT vps_credential_ciphertext FROM provider_traffic_settings WHERE vps_credential_ciphertext IS NOT NULL`)
	}
	if err := checkTrafficCredentials(ctx, db, key, `
		SELECT credential_ciphertext FROM provider_traffic_hosts WHERE credential_ciphertext IS NOT NULL
		UNION ALL SELECT credential_ciphertext FROM provider_traffic_accounts WHERE credential_ciphertext IS NOT NULL`); err != nil {
		return err
	}
	var invalid bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM provider_traffic_accounts
		WHERE provider <> ? OR (legacy = 1 AND id <> ?)) OR EXISTS(
		SELECT 1 FROM provider_traffic_settings WHERE interval_minutes NOT BETWEEN ? AND ?)`,
		ProviderVPS, legacyVPSAccountID, MinIntervalMinutes, MaxIntervalMinutes).Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return errors.New("云流量账号归属或采集间隔无效")
	}
	return checkTrafficBindings(ctx, db)
}

func checkTrafficCredentials(ctx context.Context, db *sql.DB, key []byte, query string) error {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ciphertext string
		if err := rows.Scan(&ciphertext); err != nil {
			return err
		}
		if plain, err := config.Decrypt(ciphertext, key); err != nil || len(plain) == 0 {
			return errors.New("云流量凭据无法读取")
		}
	}
	return rows.Err()
}

func checkTrafficBindings(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT h.provider, h.instance_id, h.account_id, h.revision, l.binding_revision,
		l.attempted_at, l.error_category, l.sampled_at, l.remaining, l.used, l.total, l.unit
		FROM provider_traffic_hosts h LEFT JOIN provider_traffic_latest l ON h.id = l.host_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	catalog := builtinProviderCatalog()
	for rows.Next() {
		var provider Provider
		var instance, revision string
		var account, sampledRevision sql.NullString
		var latest snapshotRow
		if err := rows.Scan(&provider, &instance, &account, &revision, &sampledRevision,
			&latest.attemptedAt, &latest.category, &latest.sampledAt, &latest.remaining, &latest.used, &latest.total, &latest.unit); err != nil {
			return err
		}
		definition, ok := catalog.lookup(provider)
		if !ok || !definition.validateInstance(instance) || account.Valid != (definition.CredentialScope == CredentialAccount) {
			return errors.New("云流量主机与账号归属无效")
		}
		if sampledRevision.Valid && (sampledRevision.String != revision ||
			!validBackupSample(provider, latest.snapshot())) {
			return errors.New("云流量读数或绑定修订无效")
		}
	}
	return rows.Err()
}

func validBackupSample(provider Provider, latest *LatestSnapshot) bool {
	if latest == nil || latest.AttemptedAt.IsZero() {
		return false
	}
	switch latest.ErrorCategory {
	case "", UpstreamUnavailable, UpstreamRateLimited, UpstreamMultiplierCheck, UpstreamInvalidData,
		UpstreamCredentialRejected, UpstreamAccessTokenRejected, UpstreamFailed, collectionRotationUnsaved:
	default:
		return false
	}
	if latest.Sample == nil {
		return latest.ErrorCategory != ""
	}
	sample := latest.Sample
	if latest.SampledAt.IsZero() || math.IsInf(sample.Remaining, 0) || math.IsNaN(sample.Remaining) {
		return false
	}
	for _, n := range []*float64{sample.Used, sample.Total} {
		if n != nil && (math.IsInf(*n, 0) || math.IsNaN(*n)) {
			return false
		}
	}
	if provider == ProviderVPS {
		return sample.Unit == UnitGB && sample.Used == nil && sample.Total == nil
	}
	return sample.Unit == UnitGiB
}
