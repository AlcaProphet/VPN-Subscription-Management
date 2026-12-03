package config

import (
	"bytes"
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
			st, service := newTestExport(t, "prod")
			seedExportConfig(t, st, map[string]string{KeyRecoveryTakeover: RecoveryPendingTakeover})
			ctx := t.Context()
			if err := st.TxImmediate(ctx, func(tx *sql.Tx) error {
				return service.cfg.RenewSessionGenerationTx(ctx, tx)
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
				func() ([]byte, error) { return service.cfg.GetSessionSigningKey(ctx) },
				func() ([]byte, error) { return service.cfg.EnsureSessionSigningKey(ctx) },
			} {
				if key, err := read(); len(key) != 0 || !errors.Is(err, ErrSigningKeyUnavailable) {
					t.Fatalf("损坏的恢复上下文应拒绝读取或生成密钥: %v", err)
				}
			}
			err = st.TxImmediate(ctx, func(tx *sql.Tx) error {
				_, err := service.cfg.GetSessionSigningKeyTx(ctx, tx)
				return err
			})
			if !errors.Is(err, ErrSigningKeyUnavailable) {
				t.Fatalf("事务内损坏的恢复上下文应报错: %v", err)
			}
		})
	}
}

func TestLegacyConfigTransferPreservesTargetRestoreContext(t *testing.T) {
	st, service := newTestExport(t, "prod")
	ctx := t.Context()
	seedExportConfig(t, st, map[string]string{
		KeyRestoreAuthRevision: "target-revision",
		KeyRecoveryTakeover:    RecoveryPendingTakeover,
	})
	if err := st.TxImmediate(ctx, func(tx *sql.Tx) error {
		return service.cfg.RenewSessionGenerationTx(ctx, tx)
	}); err != nil {
		t.Fatal(err)
	}
	key, err := service.cfg.GetSessionSigningKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const password = "synthetic-export-password"
	data, err := service.Export(ctx, password)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := service.decrypt(data, password)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{keySessionGeneration, KeyRestoreAuthRevision, KeyRecoveryTakeover} {
		if _, found := payload.Config[k]; found {
			t.Fatalf("旧配置导出了本次恢复的运行标记 %s", k)
		}
		payload.Config[k] = "foreign-value"
	}
	payload.Config[KeySiteName] = "导入后站点"
	if err := service.Import(ctx, sealR3106Payload(t, *payload, password), password, ConfirmWordImport, false); err != nil {
		t.Fatal(err)
	}
	after, err := service.cfg.GetSessionSigningKey(ctx)
	if err != nil || !bytes.Equal(after, key) {
		t.Fatalf("导入改变了目标会话密钥: %v", err)
	}
	for k, want := range map[string]string{
		KeyRestoreAuthRevision: "target-revision",
		KeyRecoveryTakeover:    RecoveryPendingTakeover,
		KeySiteName:            "导入后站点",
	} {
		if got, err := service.cfg.Get(ctx, k); err != nil || got != want {
			t.Fatalf("导入配置 %s 不符: %q，%v", k, got, err)
		}
	}
}
