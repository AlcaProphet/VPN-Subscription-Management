package providertraffic

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const legacyVPSAccountID = "vps-legacy"

// VPSAccount 是管理端可读取的账号元数据，不包含凭据。
type VPSAccount struct {
	ID                   string
	Name                 string
	EditRevision         string
	CredentialConfigured bool
}

// VPSAccounts 按创建顺序读取已保存的 V.PS 账号。
func (s *Service) VPSAccounts(ctx context.Context) ([]VPSAccount, error) {
	rows, err := s.store.DB().QueryContext(ctx, `SELECT id, name, edit_revision, credential_revision IS NOT NULL
		FROM provider_traffic_accounts WHERE provider = ? ORDER BY rowid`, ProviderVPS)
	if err != nil {
		return nil, fmt.Errorf("查询 V.PS 账号失败: %w", err)
	}
	defer rows.Close()
	accounts := []VPSAccount{}
	for rows.Next() {
		var account VPSAccount
		if err := rows.Scan(&account.ID, &account.Name, &account.EditRevision, &account.CredentialConfigured); err != nil {
			return nil, fmt.Errorf("读取 V.PS 账号失败: %w", err)
		}
		accounts = append(accounts, account)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取 V.PS 账号列表失败: %w", err)
	}
	return accounts, nil
}

// CreateVPSAccountWithHost 在一次写事务中保存账号和首台停用主机。
func (s *Service) CreateVPSAccountWithHost(ctx context.Context, name, credential string, in SaveHostInput) (Settings, error) {
	name = strings.TrimSpace(name)
	if !validDisplayName(name) {
		return Settings{}, ErrInvalidAccountName
	}
	if strings.TrimSpace(credential) == "" {
		return Settings{}, ErrInvalidCredential
	}
	if in.ID != "" || in.Revision != nil || in.AccountID != "" {
		return Settings{}, ErrRevisionConflict
	}
	in.Provider = ProviderVPS
	in.Enabled = false
	in.Credential = CredentialInput{Omitted: true}
	definition, err := s.validateHostInput(&in, false)
	if err != nil {
		return Settings{}, err
	}
	change, err := s.changeSettings(ctx, func(tx *sql.Tx) error {
		if err := ensureSettingsRow(ctx, tx); err != nil {
			return err
		}
		accountID, err := generateRevision()
		if err != nil {
			return fmt.Errorf("生成 V.PS 账号标识失败: %w", err)
		}
		revision, err := s.newRevision()
		if err != nil {
			return fmt.Errorf("生成 V.PS 账号修订失败: %w", err)
		}
		ciphertext, err := s.cfg.EncryptWithTx(ctx, tx, credential)
		if err != nil {
			return fmt.Errorf("加密 V.PS 账号凭据失败: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO provider_traffic_accounts
			(id, provider, name, credential_ciphertext, credential_revision, edit_revision)
			VALUES (?, ?, ?, ?, ?, ?)`, accountID, ProviderVPS, name, ciphertext, revision, revision); err != nil {
			return fmt.Errorf("创建 V.PS 账号失败: %w", err)
		}
		in.AccountID = accountID
		return s.writeHost(ctx, tx, in, definition, false)
	})
	return change.after, err
}

// DeleteVPSAccount 按编辑修订删除未被主机引用的账号。
func (s *Service) DeleteVPSAccount(ctx context.Context, id, editRevision string) error {
	_, err := s.changeSettings(ctx, func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT edit_revision FROM provider_traffic_accounts
			WHERE id = ? AND provider = ?`, id, ProviderVPS).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRevisionConflict
		}
		if err != nil {
			return fmt.Errorf("读取 V.PS 账号编辑修订失败: %w", err)
		}
		if current != editRevision {
			return ErrRevisionConflict
		}
		return deleteVPSAccount(ctx, tx, id)
	})
	return err
}

func checkHostAccount(ctx context.Context, tx *sql.Tx, key hostKey, accountID string, replaceLegacyCredential bool) error {
	if replaceLegacyCredential {
		if accountID != legacyVPSAccountID {
			return ErrVPSSharedCredential
		}
		var otherHosts bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM provider_traffic_hosts
			WHERE account_id = ? AND id <> ?)`, accountID, key.id).Scan(&otherHosts); err != nil {
			return fmt.Errorf("检查 V.PS 账号的其他主机失败: %w", err)
		}
		if otherHosts {
			return ErrVPSSharedCredential
		}
		return nil
	}
	var configured bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM provider_traffic_accounts
		WHERE id = ? AND provider = ? AND credential_revision IS NOT NULL)`,
		accountID, key.provider).Scan(&configured); err != nil {
		return fmt.Errorf("检查主机关联的账号失败: %w", err)
	}
	if !configured {
		return ErrVPSAccountRequired
	}
	return nil
}

func writeLegacyVPSAccount(ctx context.Context, tx *sql.Tx, ciphertext, revision string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO provider_traffic_accounts
		(id, provider, name, legacy, credential_ciphertext, credential_revision, edit_revision)
		VALUES (?, ?, 'V.PS', 1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET credential_ciphertext = excluded.credential_ciphertext,
			credential_revision = excluded.credential_revision, edit_revision = excluded.edit_revision`,
		legacyVPSAccountID, ProviderVPS, ciphertext, revision, revision); err != nil {
		return fmt.Errorf("保存 V.PS 兼容账号失败: %w", err)
	}
	return nil
}

func deleteVPSAccount(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM provider_traffic_accounts WHERE id = ?`, id)
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
		return ErrVPSHostsExist
	}
	if err != nil {
		return fmt.Errorf("删除 V.PS 账号失败: %w", err)
	}
	return nil
}
