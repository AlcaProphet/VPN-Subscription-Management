package config

import (
	"database/sql"
	"errors"
	"testing"
)

func TestSessionSigningKeyFailsOnInvalidRestoreContext(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		value     any
		remove    bool
	}{
		{name: "代次为空", key: keySessionGeneration, value: ""},
		{name: "代次为 NULL", key: keySessionGeneration},
		{name: "代次被删除", key: keySessionGeneration, remove: true},
		{name: "代次不是十六进制", key: keySessionGeneration, value: "invalid"},
		{name: "代次长度错误", key: keySessionGeneration, value: "0011"},
		{name: "原密钥为空", key: KeySigningKey, value: ""},
		{name: "原密钥为 NULL", key: KeySigningKey},
		{name: "原密钥被删除", key: KeySigningKey, remove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, cfg := newTestStore(t)
			ctx := t.Context()
			if err := cfg.Set(ctx, KeySigningKey, "synthetic-signing-key"); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Set(ctx, KeyRecoveryTakeover, RecoveryPendingTakeover); err != nil {
				t.Fatal(err)
			}
			if err := st.TxImmediate(ctx, func(tx *sql.Tx) error {
				return cfg.RenewSessionGenerationTx(ctx, tx)
			}); err != nil {
				t.Fatal(err)
			}
			var err error
			if tc.remove {
				_, err = st.DB().ExecContext(ctx, `DELETE FROM system_config WHERE key=?`, tc.key)
			} else {
				_, err = st.DB().ExecContext(ctx, `UPDATE system_config SET value=? WHERE key=?`, tc.value, tc.key)
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, read := range []func() ([]byte, error){
				func() ([]byte, error) { return cfg.GetSessionSigningKey(ctx) },
				func() ([]byte, error) { return cfg.EnsureSessionSigningKey(ctx) },
			} {
				if key, err := read(); len(key) != 0 || !errors.Is(err, ErrSigningKeyUnavailable) {
					t.Fatalf("损坏的恢复上下文应拒绝读取或生成密钥: %v", err)
				}
			}
			err = st.TxImmediate(ctx, func(tx *sql.Tx) error {
				_, err := cfg.GetSessionSigningKeyTx(ctx, tx)
				return err
			})
			if !errors.Is(err, ErrSigningKeyUnavailable) {
				t.Fatalf("事务内损坏的恢复上下文应报错: %v", err)
			}
		})
	}
}
