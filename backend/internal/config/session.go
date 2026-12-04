package config

import (
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"

	"vpn-sub/internal/store"
)

const (
	keySessionGeneration      = "restore_session_generation"
	KeyRestoreAuthRevision    = "restore_auth_revision"
	KeyRecoveryTakeover       = store.KeyRecoveryTakeover
	RecoveryPendingTakeover   = store.RecoveryPendingTakeover
	sessionGenerationBytes    = 32
	restoredSessionKeyPurpose = "vpn-sub/session-signing/v1"
)

type sessionKeyReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// readSessionSigningKey 用同一条语句读取业务密钥及会话代次，避免混用两次配置读取。
// 仅从未恢复且尚无密钥时返回空值，供普通会话签发兼容旧站的首次生成。
func readSessionSigningKey(ctx context.Context, reader sessionKeyReader) ([]byte, error) {
	var key, generation sql.NullString
	var restored, hasKey bool
	err := reader.QueryRowContext(ctx, `SELECT
		(SELECT value FROM system_config WHERE key = ?),
		(SELECT value FROM system_config WHERE key = ?),
		EXISTS(SELECT 1 FROM system_config WHERE key IN (?, ?, ?)),
		EXISTS(SELECT 1 FROM system_config WHERE key = ?)`,
		KeySigningKey, keySessionGeneration, keySessionGeneration, KeyRestoreAuthRevision, KeyRecoveryTakeover,
		KeySigningKey).Scan(&key, &generation, &restored, &hasKey)
	if err != nil {
		return nil, fmt.Errorf("%w: 读取会话签名上下文失败: %w", ErrSigningKeyUnavailable, err)
	}
	if !restored {
		if hasKey && !key.Valid {
			return nil, ErrSigningKeyUnavailable
		}
		return []byte(key.String), nil
	}
	salt, err := hex.DecodeString(generation.String)
	if err != nil || len(salt) != sessionGenerationBytes || key.String == "" {
		return nil, fmt.Errorf("%w: 恢复会话签名上下文无效", ErrSigningKeyUnavailable)
	}
	derived, err := hkdf.Key(sha256.New, []byte(key.String), salt, restoredSessionKeyPurpose, sha256.Size)
	if err != nil {
		return nil, fmt.Errorf("%w: 派生恢复会话密钥失败: %w", ErrSigningKeyUnavailable, err)
	}
	return derived, nil
}

// GetSessionSigningKey 读取会话密钥，旧站沿用原签名合同。
func (s *Service) GetSessionSigningKey(ctx context.Context) ([]byte, error) {
	if s.store == nil {
		return nil, ErrSigningKeyUnavailable
	}
	key, err := readSessionSigningKey(ctx, s.store.DB())
	if err == nil && len(key) == 0 {
		return nil, ErrSigningKeyUnavailable
	}
	return key, err
}

// GetSessionSigningKeyTx 在调用方事务内读取会话密钥。
func (s *Service) GetSessionSigningKeyTx(ctx context.Context, tx *sql.Tx) ([]byte, error) {
	key, err := readSessionSigningKey(ctx, tx)
	if err == nil && len(key) == 0 {
		return nil, ErrSigningKeyUnavailable
	}
	return key, err
}

// EnsureSessionSigningKey 保留旧站的签发前生成行为，恢复站必须已有完整签名上下文。
func (s *Service) EnsureSessionSigningKey(ctx context.Context) ([]byte, error) {
	if s.store == nil {
		return nil, ErrSigningKeyUnavailable
	}
	key, err := readSessionSigningKey(ctx, s.store.DB())
	if err != nil || len(key) > 0 {
		return key, err
	}
	err = s.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		key, err = readSessionSigningKey(ctx, tx)
		if err != nil || len(key) > 0 {
			return err
		}
		key, err = s.EnsureSigningKeyTx(ctx, tx)
		return err
	})
	return key, err
}

// RenewSessionGenerationTx 在候选恢复事务中覆盖源代次，保留原业务密钥字节。
func (s *Service) RenewSessionGenerationTx(ctx context.Context, tx *sql.Tx) error {
	salt := make([]byte, sessionGenerationBytes)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("生成恢复会话代次失败: %w", err)
	}
	if err := s.SetTx(ctx, tx, keySessionGeneration, hex.EncodeToString(salt)); err != nil {
		return err
	}
	_, err := s.GetSessionSigningKeyTx(ctx, tx)
	return err
}
