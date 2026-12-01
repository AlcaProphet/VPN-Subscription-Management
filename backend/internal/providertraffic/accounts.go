package providertraffic

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"vpn-sub/internal/config"
)

const legacyVPSAccountID = "vps-legacy"

// VPSAccount 是管理端可读取的账号元数据，不包含凭据。
type VPSAccount struct {
	ID                   string
	Name                 string
	EditRevision         string
	CredentialConfigured bool
}

// VPSAccounts 按管理端显示顺序读取已保存的 V.PS 账号。
func (s *Service) VPSAccounts(ctx context.Context) ([]VPSAccount, error) {
	rows, err := s.store.DB().QueryContext(ctx, `SELECT id, name, edit_revision, credential_revision IS NOT NULL
		FROM provider_traffic_accounts WHERE settings_id = 1 AND provider = ? ORDER BY display_order, id`, ProviderVPS)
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
	change, err := s.createVPSAccountWithHost(ctx, name, credential, in)
	return change.after, err
}

func (s *Service) createVPSAccountWithHost(ctx context.Context, name, credential string, in SaveHostInput) (settingsChange, error) {
	name = strings.TrimSpace(name)
	if !validDisplayName(name) {
		return settingsChange{}, ErrInvalidAccountName
	}
	if strings.TrimSpace(credential) == "" {
		return settingsChange{}, ErrInvalidCredential
	}
	if in.ID != "" || in.Revision != nil || in.AccountID != "" {
		return settingsChange{}, ErrRevisionConflict
	}
	in.Provider = ProviderVPS
	in.Enabled = false
	in.Credential = CredentialInput{Omitted: true}
	definition, err := s.validateHostInput(&in, false)
	if err != nil {
		return settingsChange{}, err
	}
	return s.changeSettings(ctx, func(tx *sql.Tx) error {
		if err := ensureSettingsRow(ctx, tx); err != nil {
			return err
		}
		if err := s.checkDuplicateVPSToken(ctx, tx, "", credential); err != nil {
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
			(id, provider, name, credential_ciphertext, credential_revision, edit_revision, display_order)
			VALUES (?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(display_order), 0) + 1
				FROM provider_traffic_accounts WHERE settings_id = 1 AND provider = ?))`,
			accountID, ProviderVPS, name, ciphertext, revision, revision, ProviderVPS); err != nil {
			return fmt.Errorf("创建 V.PS 账号失败: %w", err)
		}
		in.AccountID = accountID
		return s.writeHost(ctx, tx, in, definition, false)
	})
}

// DeleteVPSAccount 按编辑修订删除未被主机引用的账号。
func (s *Service) DeleteVPSAccount(ctx context.Context, id, editRevision string) error {
	_, err := s.deleteVPSAccount(ctx, id, editRevision)
	return err
}

func (s *Service) deleteVPSAccount(ctx context.Context, id, editRevision string) (settingsChange, error) {
	return s.changeSettings(ctx, func(tx *sql.Tx) error {
		if _, err := readVPSAccountForEdit(ctx, tx, id, editRevision); err != nil {
			return err
		}
		return deleteVPSAccount(ctx, tx, id)
	})
}

func readVPSAccountForEdit(ctx context.Context, tx *sql.Tx, id, editRevision string) (string, error) {
	var name, current string
	err := tx.QueryRowContext(ctx, `SELECT name, edit_revision FROM provider_traffic_accounts
		WHERE id = ? AND provider = ?`, id, ProviderVPS).Scan(&name, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrRevisionConflict
	}
	if err != nil {
		return "", fmt.Errorf("读取 V.PS 账号编辑修订失败: %w", err)
	}
	if current != editRevision {
		return "", ErrRevisionConflict
	}
	return name, nil
}

func (s *Service) updateVPSAccount(ctx context.Context, id, editRevision, name string, credential CredentialInput) (settingsChange, error) {
	name = strings.TrimSpace(name)
	if !validDisplayName(name) {
		return settingsChange{}, ErrInvalidAccountName
	}
	if err := validateCredentialInput(credential); err != nil {
		return settingsChange{}, err
	}
	return s.changeSettings(ctx, func(tx *sql.Tx) error {
		currentName, err := readVPSAccountForEdit(ctx, tx, id, editRevision)
		if err != nil {
			return err
		}
		if credential.Omitted && currentName == name {
			return nil
		}
		revision, err := s.newRevision()
		if err != nil {
			return fmt.Errorf("生成 V.PS 账号修订失败: %w", err)
		}
		if credential.Omitted {
			if _, err := tx.ExecContext(ctx, `UPDATE provider_traffic_accounts SET name = ?, edit_revision = ? WHERE id = ?`,
				name, revision, id); err != nil {
				return fmt.Errorf("修改 V.PS 账号名称失败: %w", err)
			}
			return nil
		}
		if err := s.checkDuplicateVPSToken(ctx, tx, id, credential.Value); err != nil {
			return err
		}
		ciphertext, err := s.cfg.EncryptWithTx(ctx, tx, credential.Value)
		if err != nil {
			return fmt.Errorf("加密 V.PS 账号凭据失败: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE provider_traffic_accounts
			SET name = ?, credential_ciphertext = ?, credential_revision = ?, edit_revision = ? WHERE id = ?`,
			name, ciphertext, revision, revision, id); err != nil {
			return fmt.Errorf("修改 V.PS 账号凭据失败: %w", err)
		}
		return reviseAccountHosts(ctx, tx, id)
	})
}

func reviseAccountHosts(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE provider_traffic_hosts SET revision = lower(hex(randomblob(16))),
		edit_revision = lower(hex(randomblob(16))) WHERE account_id = ?`, id); err != nil {
		return fmt.Errorf("更新 V.PS 主机修订失败: %w", err)
	}
	return nil
}

// checkDuplicateVPSToken 在账号写事务内比较当前密文解出的值，无需额外保存凭据指纹。
func (s *Service) checkDuplicateVPSToken(ctx context.Context, tx *sql.Tx, accountID, credential string) error {
	rows, err := tx.QueryContext(ctx, `SELECT credential_ciphertext FROM provider_traffic_accounts
		WHERE provider = ? AND id <> ? AND credential_ciphertext IS NOT NULL`, ProviderVPS, accountID)
	if err != nil {
		return fmt.Errorf("查询现有 V.PS 凭据失败: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return rows.Err()
	}
	key, err := s.cfg.GetSigningKeyTx(ctx, tx)
	if err != nil {
		return err
	}
	for {
		var ciphertext string
		if err := rows.Scan(&ciphertext); err != nil {
			return fmt.Errorf("读取现有 V.PS 凭据失败: %w", err)
		}
		plain, err := config.Decrypt(ciphertext, key)
		if err != nil {
			return fmt.Errorf("解密现有 V.PS 凭据失败: %w", err)
		}
		if string(plain) == credential {
			return ErrDuplicateVPSToken
		}
		if !rows.Next() {
			return rows.Err()
		}
	}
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
		(id, provider, name, legacy, credential_ciphertext, credential_revision, edit_revision, display_order)
		VALUES (?, ?, 'V.PS', 1, ?, ?, ?, (SELECT COALESCE(MAX(display_order), 0) + 1
			FROM provider_traffic_accounts WHERE settings_id = 1 AND provider = ?))
		ON CONFLICT(id) DO UPDATE SET credential_ciphertext = excluded.credential_ciphertext,
			credential_revision = excluded.credential_revision, edit_revision = excluded.edit_revision`,
		legacyVPSAccountID, ProviderVPS, ciphertext, revision, revision, ProviderVPS); err != nil {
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
