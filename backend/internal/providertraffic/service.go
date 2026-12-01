// Package providertraffic 提供基础模式服务器剩余流量的绑定管理与采集。
package providertraffic

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

var (
	// ErrUnknownProvider 表示服务商枚举不在固定范围内。
	ErrUnknownProvider = errors.New("未知的服务商")
	// ErrNotBound 表示当前服务商尚未绑定实例。
	ErrNotBound = errors.New("服务商未绑定")
	// ErrInvalidInstanceID 表示实例 ID 不是规范的正十进制数字字符串。
	ErrInvalidInstanceID = errors.New("实例 ID 必须为正十进制数字")
	// ErrInvalidCredential 表示显式提交的凭据为空串、纯空白或 null。
	ErrInvalidCredential = errors.New("凭据必须为非空字符串")
	// ErrCredentialRequired 表示首次绑定或更换实例时未提交凭据。
	ErrCredentialRequired = errors.New("首次绑定或更换实例必须填写凭据")
	// ErrRevisionConflict 表示绑定修订缺失、为空或与当前绑定不匹配。
	ErrRevisionConflict    = errors.New("绑定修订冲突")
	ErrInvalidHostName     = errors.New("显示名称必须为 1 到 64 个字符")
	ErrInvalidAccountName  = errors.New("账号名称必须为 1 到 64 个字符")
	ErrInvalidInterval     = errors.New("采集周期必须为 5 到 1440 分钟")
	ErrDuplicateInstance   = errors.New("该实例已添加")
	ErrVPSAccountRequired  = errors.New("请先保存 V.PS 账号凭据")
	ErrVPSHostsExist       = errors.New("请先解除所有 V.PS 主机绑定")
	ErrVPSSharedCredential = errors.New("请在 V.PS 账号设置中管理共享凭据")
	ErrDuplicateVPSToken   = errors.New("该 Refresh Token 已保存，请使用已有 V.PS 账号")
)

// CredentialInput 表示一次绑定保存请求中的凭据字段。
// Omitted 为 true 表示请求省略该字段（同一实例保留现有密文）；
// 未省略时 Null 或纯空白 Value 均视为无效输入。
type CredentialInput struct {
	Omitted bool
	Null    bool
	Value   string
}

// SaveBindingInput 是保存单家绑定的入参。
// Revision 为 nil 表示 JSON null；首次绑定必须为 nil，修改或解除绑定必须提交当前非空修订。
type SaveBindingInput struct {
	Provider   Provider
	Enabled    bool
	InstanceID string
	Revision   *string
	Credential CredentialInput
}

// ProviderBinding 是单家已提交的本地状态；不包含凭据密文。
type ProviderBinding struct {
	ID                   string
	AccountID            string
	Name                 string
	HalfRemaining        bool
	EditRevision         string
	Provider             Provider
	Enabled              bool
	InstanceID           string
	Revision             string
	CredentialConfigured bool
	accountRevision      string
	Latest               *LatestSnapshot
}

// Settings 是两家固定顺序的本地设置；无功能表记录时返回默认关闭且未绑定。
type Settings struct {
	Enabled          bool
	HomeEnabled      bool
	IntervalMinutes  int
	Providers        []ProviderBinding
	Hosts            []ProviderBinding
	Accounts         []VPSAccount
	VPSRevision      string
	accountRevisions map[string]string
}

const (
	defaultIntervalMinutes = 15
	MinIntervalMinutes     = 5
	MaxIntervalMinutes     = 1440
)

type hostKey struct {
	provider Provider
	id       string
}

func legacyKey(provider Provider) hostKey {
	return hostKey{provider: provider, id: string(provider)}
}

func (b ProviderBinding) key() hostKey {
	return hostKey{provider: b.Provider, id: b.ID}
}

// SaveHostInput 保存一个主机。ID 为空时新建，修改时校验编辑修订。
type SaveHostInput struct {
	Provider      Provider
	ID            string
	AccountID     string
	Name          string
	Enabled       bool
	HalfRemaining bool
	InstanceID    string
	Revision      *string
	Credential    CredentialInput
}

type settingsChange struct {
	before Settings
	after  Settings
}

// Service 是服务器剩余流量的本地存储服务。
type Service struct {
	store   *store.Store
	cfg     *config.Service
	log     *slog.Logger
	catalog providerCatalog
	// newRevision 生成不可复用的绑定修订号；测试可替换。
	newRevision func() (string, error)
}

// NewService 构造本地存储服务。
func NewService(st *store.Store, cfg *config.Service, lg *slog.Logger) *Service {
	return &Service{store: st, cfg: cfg, log: lg, catalog: builtinProviderCatalog(), newRevision: generateRevision}
}

// SupportsProvider 检查平台是否在当前内置目录中。
func (s *Service) SupportsProvider(provider Provider) bool {
	_, ok := s.catalog.lookup(provider)
	return ok
}

// ProviderCatalog 返回按展示顺序排列的元数据副本。
func (s *Service) ProviderCatalog() []ProviderMetadata {
	metadata := make([]ProviderMetadata, 0, len(s.catalog))
	for _, definition := range s.catalog {
		metadata = append(metadata, definition.ProviderMetadata)
	}
	return metadata
}

// GetSettings 读取已提交的本地设置；无记录视为总开关关闭且两家未绑定。
func (s *Service) GetSettings(ctx context.Context) (Settings, error) {
	return s.readSettings(ctx, s.store.DB())
}

// homeSettings 在一致的只读事务中读取基础模式资格、设置和快照。
func (s *Service) homeSettings(ctx context.Context) (Settings, error) {
	tx, err := s.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Settings{}, fmt.Errorf("开启流量首页读取事务失败: %w", err)
	}
	var settings Settings
	available, err := s.basicModeAvailableTx(ctx, tx)
	if err == nil && available {
		settings, err = s.readSettings(ctx, tx)
	}
	if err != nil {
		rollbackErr := tx.Rollback()
		if rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, rollbackErr)
		}
		return Settings{}, err
	}
	if err := tx.Commit(); err != nil {
		return Settings{}, fmt.Errorf("完成流量首页读取事务失败: %w", err)
	}
	return settings, nil
}

// SetEnabled 只保存总开关；正常服务的设置入口使用 Collector.SetEnabled 交接调度。
func (s *Service) SetEnabled(ctx context.Context, enabled bool) (Settings, error) {
	change, err := s.setEnabled(ctx, enabled)
	return change.after, err
}

func (s *Service) setEnabled(ctx context.Context, enabled bool) (settingsChange, error) {
	return s.changeSettings(ctx, func(tx *sql.Tx) error {
		if err := ensureSettingsRow(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE provider_traffic_settings SET enabled = ? WHERE id = 1`, boolToInt(enabled)); err != nil {
			return fmt.Errorf("保存服务器剩余流量总开关失败: %w", err)
		}
		return nil
	})
}

// SaveSiteSettings 保存独立的采集开关、首页开关和采集周期。
func (s *Service) SaveSiteSettings(ctx context.Context, enabled, homeEnabled bool, intervalMinutes int) (Settings, error) {
	change, err := s.saveSiteSettings(ctx, enabled, homeEnabled, intervalMinutes)
	return change.after, err
}

func (s *Service) saveSiteSettings(ctx context.Context, enabled, homeEnabled bool, intervalMinutes int) (settingsChange, error) {
	if intervalMinutes < MinIntervalMinutes || intervalMinutes > MaxIntervalMinutes {
		return settingsChange{}, ErrInvalidInterval
	}
	return s.changeSettings(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO provider_traffic_settings (id, enabled, home_enabled, interval_minutes)
			VALUES (1, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled,
				home_enabled = excluded.home_enabled, interval_minutes = excluded.interval_minutes`,
			boolToInt(enabled), boolToInt(homeEnabled), intervalMinutes); err != nil {
			return fmt.Errorf("保存云服务商流量站点设置失败: %w", err)
		}
		return nil
	})
}

// SaveUsageHost 保存正式版主机。新主机默认停用，旧接口保留原有保存语义。
func (s *Service) SaveUsageHost(ctx context.Context, in SaveHostInput) (Settings, error) {
	change, err := s.saveUsageHost(ctx, in)
	return change.after, err
}

func (s *Service) saveUsageHost(ctx context.Context, in SaveHostInput) (settingsChange, error) {
	if in.ID == "" {
		definition, ok := s.catalog.lookup(in.Provider)
		if ok && definition.CredentialScope == CredentialAccount && in.AccountID == "" {
			return settingsChange{}, ErrVPSAccountRequired
		}
		in.Enabled = false
	}
	return s.saveHost(ctx, in, false)
}

// SaveBinding 在单个 TxImmediate 事务内完成当前绑定读取、修订校验、凭据加密和写入。
// 首次绑定要求 revision=null 且提交凭据；已有绑定按编辑修订校验。
// 正常服务的设置入口使用 Collector.SaveBinding 交接调度。
func (s *Service) SaveBinding(ctx context.Context, in SaveBindingInput) (Settings, error) {
	change, err := s.saveBinding(ctx, in)
	return change.after, err
}

func (s *Service) saveBinding(ctx context.Context, in SaveBindingInput) (settingsChange, error) {
	return s.saveHost(ctx, SaveHostInput{
		Provider: in.Provider, ID: string(in.Provider), Enabled: in.Enabled,
		InstanceID: in.InstanceID, Revision: in.Revision, Credential: in.Credential,
	}, true)
}

func (s *Service) saveHost(ctx context.Context, in SaveHostInput, legacy bool) (settingsChange, error) {
	definition, err := s.validateHostInput(&in, legacy)
	if err != nil {
		return settingsChange{}, err
	}
	return s.changeSettings(ctx, func(tx *sql.Tx) error {
		if err := ensureSettingsRow(ctx, tx); err != nil {
			return err
		}
		return s.writeHost(ctx, tx, in, definition, legacy)
	})
}

func (s *Service) validateHostInput(in *SaveHostInput, legacy bool) (providerDefinition, error) {
	definition, ok := s.catalog.lookup(in.Provider)
	if !ok {
		return providerDefinition{}, ErrUnknownProvider
	}
	if !definition.validateInstance(in.InstanceID) {
		return providerDefinition{}, ErrInvalidInstanceID
	}
	in.Name = strings.TrimSpace(in.Name)
	if !legacy && !validDisplayName(in.Name) {
		return providerDefinition{}, ErrInvalidHostName
	}
	if err := validateCredentialInput(in.Credential); err != nil {
		return providerDefinition{}, err
	}
	if !legacy && definition.CredentialScope == CredentialAccount && !in.Credential.Omitted {
		return providerDefinition{}, ErrInvalidCredential
	}
	if definition.CredentialScope == CredentialHost && in.AccountID != "" {
		return providerDefinition{}, ErrInvalidCredential
	}
	return definition, nil
}

func (s *Service) writeHost(ctx context.Context, tx *sql.Tx, in SaveHostInput, definition providerDefinition, legacy bool) error {
	accountCredential := definition.CredentialScope == CredentialAccount
	key := hostKey{provider: in.Provider, id: in.ID}
	current, err := readHost(ctx, tx, key)
	if err != nil {
		return err
	}
	creating := current.ID == ""
	if legacy {
		in.Name = current.Name
		in.HalfRemaining = current.HalfRemaining
		if creating {
			in.Name = definition.Label
		}
	}
	if creating {
		if in.Revision != nil || (!legacy && in.ID != "") {
			return ErrRevisionConflict
		}
		if !legacy {
			key.id, err = generateRevision()
			if err != nil {
				return fmt.Errorf("生成主机标识失败: %w", err)
			}
		}
	} else if in.Revision == nil || *in.Revision != current.EditRevision {
		return ErrRevisionConflict
	}
	targetChanged := creating || current.InstanceID != in.InstanceID
	if (!accountCredential || legacy) && targetChanged && in.Credential.Omitted {
		return ErrCredentialRequired
	}

	var accountID any
	if accountCredential {
		id := in.AccountID
		if id == "" {
			id = current.AccountID
		}
		if id == "" {
			id = legacyVPSAccountID
		}
		targetChanged = targetChanged || id != current.AccountID
		if targetChanged || !in.Credential.Omitted {
			if err := checkHostAccount(ctx, tx, key, id, legacy && !in.Credential.Omitted); err != nil {
				return err
			}
		}
		accountID = id
	}

	revision := current.Revision
	if targetChanged || !in.Credential.Omitted {
		revision, err = s.newRevision()
		if err != nil {
			return fmt.Errorf("生成绑定修订失败: %w", err)
		}
	}
	editRevision := current.EditRevision
	if revision != current.Revision {
		editRevision = revision
	} else if in.Name != current.Name || in.Enabled != current.Enabled || in.HalfRemaining != current.HalfRemaining {
		editRevision, err = s.newRevision()
		if err != nil {
			return fmt.Errorf("生成设置修订失败: %w", err)
		}
	}
	ciphertext := current.Ciphertext
	if !in.Credential.Omitted {
		if accountCredential {
			if err := s.checkDuplicateVPSToken(ctx, tx, legacyVPSAccountID, in.Credential.Value); err != nil {
				return err
			}
		}
		encrypted, err := s.cfg.EncryptWithTx(ctx, tx, in.Credential.Value)
		if err != nil {
			return fmt.Errorf("加密服务商凭据失败: %w", err)
		}
		if accountCredential {
			if err := writeLegacyVPSAccount(ctx, tx, encrypted, revision); err != nil {
				return err
			}
		} else {
			ciphertext = sql.NullString{String: encrypted, Valid: true}
		}
	}
	query := `UPDATE provider_traffic_hosts SET provider = ?, instance_id = ?, name = ?, enabled = ?,
		half_remaining = ?, account_id = ?, credential_ciphertext = ?, revision = ?, edit_revision = ? WHERE id = ?`
	args := []any{key.provider, in.InstanceID, in.Name, boolToInt(in.Enabled),
		boolToInt(in.HalfRemaining), accountID, ciphertext, revision, editRevision, key.id}
	if creating {
		query = `INSERT INTO provider_traffic_hosts
			(provider, instance_id, name, enabled, half_remaining, account_id, credential_ciphertext, revision, edit_revision, id, display_order)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(display_order), 0) + 1
				FROM provider_traffic_hosts WHERE settings_id = 1 AND provider = ?))`
		args = append(args, key.provider)
	}
	_, err = tx.ExecContext(ctx, query, args...)
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return ErrDuplicateInstance
	}
	if err != nil {
		return fmt.Errorf("保存服务商主机失败: %w", err)
	}
	return nil
}

// ClearBinding 解除旧版接口对应的单台主机。
func (s *Service) ClearBinding(ctx context.Context, provider Provider, revision string) (Settings, error) {
	change, err := s.clearHost(ctx, legacyKey(provider), revision, true)
	return change.after, err
}

func (s *Service) clearHost(ctx context.Context, key hostKey, revision string, legacy bool) (settingsChange, error) {
	definition, ok := s.catalog.lookup(key.provider)
	if !ok {
		return settingsChange{}, ErrUnknownProvider
	}
	if revision == "" {
		return settingsChange{}, ErrRevisionConflict
	}
	return s.changeSettings(ctx, func(tx *sql.Tx) error {
		current, err := readHost(ctx, tx, key)
		if err != nil {
			return err
		}
		if current.EditRevision != revision {
			return ErrRevisionConflict
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM provider_traffic_hosts WHERE id = ?`, key.id); err != nil {
			return fmt.Errorf("解除服务商绑定失败: %w", err)
		}
		if legacy && definition.CredentialScope == CredentialAccount {
			if _, err := tx.ExecContext(ctx, `DELETE FROM provider_traffic_accounts WHERE id = ? AND legacy = 1
				AND NOT EXISTS (SELECT 1 FROM provider_traffic_hosts WHERE account_id = ?)`, current.AccountID, current.AccountID); err != nil {
				return fmt.Errorf("清除 V.PS 账号失败: %w", err)
			}
		}
		return nil
	})
}

func (s *Service) saveVPSAccount(ctx context.Context, revision, credential string) (settingsChange, error) {
	return s.changeSettings(ctx, func(tx *sql.Tx) error {
		if err := ensureSettingsRow(ctx, tx); err != nil {
			return err
		}
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT credential_revision
			FROM provider_traffic_accounts WHERE id = ?), '')`, legacyVPSAccountID).Scan(&current); err != nil {
			return fmt.Errorf("读取 V.PS 账号修订失败: %w", err)
		}
		if current != revision {
			return ErrRevisionConflict
		}
		if credential == "" {
			return deleteVPSAccount(ctx, tx, legacyVPSAccountID)
		}
		if err := s.checkDuplicateVPSToken(ctx, tx, legacyVPSAccountID, credential); err != nil {
			return err
		}
		ciphertext, err := s.cfg.EncryptWithTx(ctx, tx, credential)
		if err != nil {
			return fmt.Errorf("加密 V.PS 账号凭据失败: %w", err)
		}
		next, err := s.newRevision()
		if err != nil {
			return fmt.Errorf("生成 V.PS 账号修订失败: %w", err)
		}
		if err := writeLegacyVPSAccount(ctx, tx, ciphertext, next); err != nil {
			return err
		}
		return reviseAccountHosts(ctx, tx, legacyVPSAccountID)
	})
}

// changeSettings 在同一写事务内验证模式并记录变更前后状态，只交付成功提交的变化。
func (s *Service) changeSettings(ctx context.Context, write func(*sql.Tx) error) (settingsChange, error) {
	var change settingsChange
	err := s.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		available, err := s.basicModeAvailableTx(ctx, tx)
		if err != nil {
			return err
		}
		if !available {
			return ErrModeUnavailable
		}
		before, err := s.readSettings(ctx, tx)
		if err != nil {
			return err
		}
		if err := write(tx); err != nil {
			return err
		}
		after, err := s.readSettings(ctx, tx)
		if err != nil {
			return err
		}
		change = settingsChange{before: before, after: after}
		return nil
	})
	if err != nil {
		return settingsChange{}, err
	}
	return change, nil
}

func (s *Service) basicModeAvailableTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	configured, err := s.readBoolTx(ctx, tx, config.KeyConfigured)
	if err != nil || !configured {
		return false, err
	}
	advanced, err := s.readBoolTx(ctx, tx, config.KeyAdvancedMode)
	return !advanced, err
}

func (s *Service) readBoolTx(ctx context.Context, tx *sql.Tx, key string) (bool, error) {
	value, err := s.cfg.GetTx(ctx, tx, key)
	if err != nil || value == "" {
		return false, err
	}
	v, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("解析配置 %s 失败: %w", key, err)
	}
	return v, nil
}

// UpdateCredentialByRevision 提交当前账号的续期结果，不改变账号修订。
func (s *Service) UpdateCredentialByRevision(ctx context.Context, provider Provider, revision, credential string) (bool, error) {
	definition, ok := s.catalog.lookup(provider)
	if !ok {
		return false, ErrUnknownProvider
	}
	if definition.CredentialScope == CredentialAccount {
		return s.updateAccountCredential(ctx, legacyVPSAccountID, revision, credential)
	}
	return s.rotateCredential(ctx, revision, credential,
		`SELECT EXISTS(SELECT 1 FROM provider_traffic_hosts WHERE revision = ? AND provider = ? AND id = ?)`,
		`UPDATE provider_traffic_hosts SET credential_ciphertext = ? WHERE revision = ? AND provider = ? AND id = ?`,
		provider, legacyKey(provider).id)
}

func (s *Service) updateAccountCredential(ctx context.Context, id, revision, credential string) (bool, error) {
	return s.rotateCredential(ctx, revision, credential,
		`SELECT EXISTS(SELECT 1 FROM provider_traffic_accounts WHERE credential_revision = ? AND id = ?)`,
		`UPDATE provider_traffic_accounts SET credential_ciphertext = ? WHERE credential_revision = ? AND id = ?`, id)
}

func (s *Service) rotateCredential(ctx context.Context, revision, credential, check, update string, keys ...any) (bool, error) {
	if revision == "" {
		return false, nil
	}
	if strings.TrimSpace(credential) == "" {
		return false, ErrInvalidCredential
	}
	args := append([]any{revision}, keys...)
	var updated bool
	err := s.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, check, args...).Scan(&exists); err != nil {
			return fmt.Errorf("校验服务商凭据修订失败: %w", err)
		}
		if !exists {
			return nil
		}
		ciphertext, err := s.cfg.EncryptWithTx(ctx, tx, credential)
		if err != nil {
			return fmt.Errorf("加密服务商凭据失败: %w", err)
		}
		result, err := tx.ExecContext(ctx, update, append([]any{ciphertext}, args...)...)
		if err != nil {
			return fmt.Errorf("更新服务商凭据失败: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("读取凭据更新行数失败: %w", err)
		}
		updated = affected == 1
		return nil
	})
	return err == nil && updated, err
}

// LoadCredential 读取旧版绑定，仅供采集模块和绑定校验使用。
func (s *Service) LoadCredential(ctx context.Context, provider Provider) (instanceID, revision, credential string, err error) {
	definition, ok := s.catalog.lookup(provider)
	if !ok {
		return "", "", "", ErrUnknownProvider
	}
	binding, err := readHost(ctx, s.store.DB(), legacyKey(provider))
	if err != nil {
		return "", "", "", err
	}
	if binding.ID == "" {
		return "", "", "", ErrNotBound
	}
	credentialRevision := binding.Revision
	if definition.CredentialScope == CredentialAccount {
		credentialRevision = binding.accountRevision
	}
	credential, err = s.loadCredential(ctx, binding.key(), credentialRevision)
	if err != nil {
		return "", "", "", err
	}
	return binding.InstanceID, binding.Revision, credential, nil
}

func (s *Service) loadCredential(ctx context.Context, key hostKey, revision string) (string, error) {
	definition, ok := s.catalog.lookup(key.provider)
	if !ok {
		return "", ErrUnknownProvider
	}
	var ciphertext string
	var err error
	if definition.CredentialScope == CredentialAccount {
		err = s.store.DB().QueryRowContext(ctx, `SELECT a.credential_ciphertext
			FROM provider_traffic_hosts h JOIN provider_traffic_accounts a ON a.id = h.account_id
			WHERE h.id = ? AND h.provider = ? AND a.credential_revision = ?`, key.id, key.provider, revision).Scan(&ciphertext)
	} else {
		err = s.store.DB().QueryRowContext(ctx, `SELECT credential_ciphertext
			FROM provider_traffic_hosts WHERE id = ? AND provider = ? AND revision = ?`,
			key.id, key.provider, revision).Scan(&ciphertext)
	}
	return s.decryptCredential(ctx, ciphertext, err)
}

func (s *Service) loadAccountCredential(ctx context.Context, id, revision string) (string, error) {
	var ciphertext string
	err := s.store.DB().QueryRowContext(ctx, `SELECT credential_ciphertext FROM provider_traffic_accounts
		WHERE id = ? AND credential_revision = ?`, id, revision).Scan(&ciphertext)
	return s.decryptCredential(ctx, ciphertext, err)
}

func (s *Service) decryptCredential(ctx context.Context, ciphertext string, err error) (string, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotBound
	}
	if err != nil {
		return "", fmt.Errorf("读取服务商凭据失败: %w", err)
	}
	signingKey, err := s.cfg.GetSigningKey(ctx)
	if err != nil {
		return "", fmt.Errorf("读取签名密钥失败: %w", err)
	}
	plain, err := config.Decrypt(ciphertext, signingKey)
	if err != nil {
		return "", fmt.Errorf("解密服务商凭据失败: %w", err)
	}
	return string(plain), nil
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// readCollectionBinding 按主机 ID 复核两级开关和关联账号，不加载其他主机或凭据密文。
func readCollectionBinding(ctx context.Context, q rowQuerier, key hostKey) (ProviderBinding, error) {
	binding := ProviderBinding{ID: key.id, Provider: key.provider, Enabled: true, CredentialConfigured: true}
	var accountID, accountRevision sql.NullString
	err := q.QueryRowContext(ctx, `SELECT h.instance_id, h.name, h.half_remaining, h.revision, h.edit_revision,
		h.account_id, a.credential_revision
		FROM provider_traffic_hosts h JOIN provider_traffic_settings s ON s.id = h.settings_id
		LEFT JOIN provider_traffic_accounts a ON a.id = h.account_id
		WHERE h.id = ? AND h.provider = ? AND h.enabled = 1 AND s.enabled = 1
			AND (h.account_id IS NULL OR a.credential_revision IS NOT NULL)`, key.id, key.provider).Scan(
		&binding.InstanceID, &binding.Name, &binding.HalfRemaining, &binding.Revision, &binding.EditRevision,
		&accountID, &accountRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return ProviderBinding{}, ErrNotReady
	}
	if err != nil {
		return ProviderBinding{}, fmt.Errorf("读取采集主机失败: %w", err)
	}
	binding.AccountID = accountID.String
	binding.accountRevision = accountRevision.String
	return binding, nil
}

func (s *Service) readSettings(ctx context.Context, q rowQuerier) (Settings, error) {
	settings := Settings{
		IntervalMinutes:  defaultIntervalMinutes,
		Providers:        make([]ProviderBinding, 0, len(s.catalog)),
		Hosts:            []ProviderBinding{},
		Accounts:         []VPSAccount{},
		accountRevisions: make(map[string]string),
	}
	hosts := make(map[Provider][]ProviderBinding, len(s.catalog))
	legacy := make(map[Provider]ProviderBinding, len(s.catalog))
	accountOrders := make(map[string]int64)
	// 账号修订与主机来自同一个数据库快照，未绑定主机的账号也保留在结果中。
	rows, err := q.QueryContext(ctx, `SELECT s.enabled, s.home_enabled, COALESCE(s.interval_minutes, ?),
		legacy.credential_revision, h.id, h.provider, h.instance_id, h.name, h.enabled,
		h.half_remaining, h.revision, h.edit_revision, a.id, a.credential_revision, a.name, a.edit_revision, a.display_order,
		l.attempted_at, l.error_category, l.sampled_at, l.remaining, l.used, l.total, l.unit
		FROM provider_traffic_settings s
		LEFT JOIN (provider_traffic_hosts h FULL OUTER JOIN provider_traffic_accounts a ON a.id = h.account_id)
			ON COALESCE(h.settings_id, a.settings_id) = s.id
		LEFT JOIN provider_traffic_accounts legacy ON legacy.id = ?
		LEFT JOIN provider_traffic_latest l ON l.host_id = h.id AND l.binding_revision = h.revision
		WHERE s.id = 1 ORDER BY h.display_order, h.id`, defaultIntervalMinutes, legacyVPSAccountID)
	if err != nil {
		return Settings{}, fmt.Errorf("读取服务器剩余流量设置失败: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var legacyRevision, id, provider, instance, name, revision, editRevision, accountID, accountRevision sql.NullString
		var accountName, accountEditRevision sql.NullString
		var accountOrder sql.NullInt64
		var hostEnabled, half sql.NullBool
		var latest snapshotRow
		if err := rows.Scan(&settings.Enabled, &settings.HomeEnabled, &settings.IntervalMinutes,
			&legacyRevision, &id, &provider, &instance, &name, &hostEnabled, &half, &revision,
			&editRevision, &accountID, &accountRevision, &accountName, &accountEditRevision, &accountOrder,
			&latest.attemptedAt, &latest.category, &latest.sampledAt,
			&latest.remaining, &latest.used, &latest.total, &latest.unit); err != nil {
			return Settings{}, fmt.Errorf("读取服务器剩余流量主机失败: %w", err)
		}
		settings.VPSRevision = legacyRevision.String
		if _, seen := settings.accountRevisions[accountID.String]; accountID.Valid && !seen {
			settings.accountRevisions[accountID.String] = accountRevision.String
			accountOrders[accountID.String] = accountOrder.Int64
			settings.Accounts = append(settings.Accounts, VPSAccount{
				ID: accountID.String, Name: accountName.String, EditRevision: accountEditRevision.String,
				CredentialConfigured: accountRevision.Valid,
			})
		}
		if !id.Valid {
			continue
		}
		definition, ok := s.catalog.lookup(Provider(provider.String))
		if !ok {
			return Settings{}, ErrUnknownProvider
		}
		binding := ProviderBinding{
			ID: id.String, AccountID: accountID.String, Provider: definition.ID, InstanceID: instance.String,
			Name: name.String, Enabled: hostEnabled.Bool, HalfRemaining: half.Bool,
			Revision: revision.String, EditRevision: editRevision.String,
			CredentialConfigured: definition.CredentialScope == CredentialHost || accountRevision.Valid,
			accountRevision:      accountRevision.String,
			Latest:               latest.snapshot(),
		}
		hosts[binding.Provider] = append(hosts[binding.Provider], binding)
		if binding.ID == string(binding.Provider) {
			legacy[binding.Provider] = binding
		}
	}
	if err := rows.Err(); err != nil {
		return Settings{}, fmt.Errorf("读取服务器剩余流量设置失败: %w", err)
	}
	slices.SortFunc(settings.Accounts, func(a, b VPSAccount) int {
		return cmp.Or(cmp.Compare(accountOrders[a.ID], accountOrders[b.ID]), cmp.Compare(a.ID, b.ID))
	})
	for _, definition := range s.catalog {
		binding, exists := legacy[definition.ID]
		if !exists {
			binding.Provider = definition.ID
		}
		settings.Providers = append(settings.Providers, binding)
		settings.Hosts = append(settings.Hosts, hosts[definition.ID]...)
	}
	return settings, nil
}

type hostRow struct {
	ProviderBinding
	Ciphertext sql.NullString
}

func readHost(ctx context.Context, q rowQuerier, key hostKey) (hostRow, error) {
	host := hostRow{ProviderBinding: ProviderBinding{Provider: key.provider}}
	var accountID, accountRevision sql.NullString
	err := q.QueryRowContext(ctx, `SELECT h.id, h.instance_id, h.name, h.enabled, h.half_remaining,
		h.credential_ciphertext, h.revision, h.edit_revision, h.account_id, a.credential_revision
		FROM provider_traffic_hosts h LEFT JOIN provider_traffic_accounts a ON a.id = h.account_id
		WHERE h.id = ? AND h.provider = ?`, key.id, key.provider).Scan(
		&host.ID, &host.InstanceID, &host.Name, &host.Enabled, &host.HalfRemaining,
		&host.Ciphertext, &host.Revision, &host.EditRevision, &accountID, &accountRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return hostRow{}, nil
	}
	if err != nil {
		return hostRow{}, fmt.Errorf("读取服务商主机失败: %w", err)
	}
	host.AccountID = accountID.String
	host.accountRevision = accountRevision.String
	return host, nil
}

func ensureSettingsRow(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO provider_traffic_settings (id) VALUES (1) ON CONFLICT(id) DO NOTHING`); err != nil {
		return fmt.Errorf("初始化服务器剩余流量设置失败: %w", err)
	}
	return nil
}

func validateCredentialInput(input CredentialInput) error {
	if input.Omitted {
		return nil
	}
	if input.Null || strings.TrimSpace(input.Value) == "" {
		return ErrInvalidCredential
	}
	return nil
}

func validDisplayName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= 64 && !strings.ContainsRune(name, 0)
}

func generateRevision() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
