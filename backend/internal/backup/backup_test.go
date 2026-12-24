package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"vpn-sub/internal/config"
	"vpn-sub/internal/log"
	"vpn-sub/internal/providertraffic"
	"vpn-sub/internal/store"
	"vpn-sub/migrations"
)

// newTestBackup 创建临时库 + 备份服务（含 contents/public 数据）
func newTestBackup(t *testing.T) (*store.Store, *Service, string) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(dataDir, "test.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	// 造数据文件：版本文件（含当前指针符号链接）+ public 资源
	verDir := filepath.Join(dataDir, "contents", "subscription", "1")
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatalf("创建版本目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "v1"), []byte("proxies: []"), 0o644); err != nil {
		t.Fatalf("写版本文件失败: %v", err)
	}
	if err := os.Symlink("v1", filepath.Join(verDir, "current")); err != nil { // 「当前」指针符号链接
		t.Fatalf("创建符号链接失败: %v", err)
	}
	pubDir := filepath.Join(dataDir, "public", "site")
	if err := os.MkdirAll(pubDir, 0o755); err != nil {
		t.Fatalf("创建 public 目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pubDir, "icon.png"), []byte("\x89PNG\r\n\x1a\nicon"), 0o644); err != nil {
		t.Fatalf("写 public 文件失败: %v", err)
	}
	// 造库数据（快照应包含）
	if _, err := st.DB().Exec(`
		INSERT INTO system_config (key, value) VALUES ('site_name','快照验证'), ('site_icon_url','/public/site/icon.png?v=1')
			ON CONFLICT (key) DO UPDATE SET value = excluded.value;
		INSERT INTO platforms (id, slug, name) VALUES (1, 'synthetic-platform', '快照平台');
		INSERT INTO subscriptions (id, slug, name, platform_id, current_version) VALUES (1, 'synthetic-sub', '快照订阅', 1, 1);
		INSERT INTO versions (owner_type, owner_id, version_no, file_path) VALUES ('subscription', 1, 1, 'subscription/1/v1');
	`); err != nil {
		t.Fatalf("写配置失败: %v", err)
	}
	svc := NewService(st, dataDir, "prod", log.New("error", "console"))
	return st, svc, dataDir
}

// TestSnapshotTo 一致性快照：VACUUM INTO 生成首部合法的 SQLite 文件
func TestSnapshotTo(t *testing.T) {
	st, _, _ := newTestBackup(t)
	dest := filepath.Join(t.TempDir(), "snap.db")
	if _, err := st.VacuumSnapshot(context.Background(), dest, func(uint64) error { return nil }); err != nil {
		t.Fatalf("快照失败: %v", err)
	}
	f, err := os.Open(dest)
	if err != nil {
		t.Fatalf("打开快照失败: %v", err)
	}
	defer f.Close()
	head := make([]byte, 16)
	if _, err := f.Read(head); err != nil {
		t.Fatalf("读取快照失败: %v", err)
	}
	if !bytes.HasPrefix(head, []byte("SQLite format 3")) {
		t.Error("快照应为首部合法的 SQLite 文件")
	}
}

// TestArchivePreservesProviderTrafficBinding 整库快照应保留功能表密文和原签名密钥。
func TestArchivePreservesProviderTrafficBinding(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(dataDir, "test.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx, migrations.FS); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	lg := log.New("error", "console")
	cfg := config.NewService(st, lg)
	const signingKey = "backup-signing-key-0123456789abcdef"
	if err := cfg.Set(ctx, config.KeySigningKey, signingKey); err != nil {
		t.Fatalf("写入签名密钥失败: %v", err)
	}
	if err := cfg.Set(ctx, config.KeyConfigured, "true"); err != nil {
		t.Fatalf("置位 Setup 状态失败: %v", err)
	}
	trafficSvc := providertraffic.NewService(st, cfg, lg)
	const credential = "synthetic-backup-credential"
	const vpsCredential = "synthetic-backup-vps-credential"
	if _, err := trafficSvc.SaveSiteSettings(ctx, true, true, 90); err != nil {
		t.Fatalf("开启功能总开关失败: %v", err)
	}
	if _, err := trafficSvc.SaveBinding(ctx, providertraffic.SaveBindingInput{
		Provider:   providertraffic.ProviderKiwiVM,
		Enabled:    true,
		InstanceID: "123456",
		Credential: providertraffic.CredentialInput{Value: credential},
	}); err != nil {
		t.Fatalf("保存功能绑定失败: %v", err)
	}
	var ciphertext, revision string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT credential_ciphertext, revision FROM provider_traffic_hosts WHERE id = 'kiwivm'`).Scan(&ciphertext, &revision); err != nil {
		t.Fatalf("读取功能绑定失败: %v", err)
	}
	settings, err := trafficSvc.SaveBinding(ctx, providertraffic.SaveBindingInput{
		Provider: providertraffic.ProviderVPS, Enabled: true, InstanceID: "2002",
		Credential: providertraffic.CredentialInput{Value: vpsCredential},
	})
	if err != nil {
		t.Fatal(err)
	}
	vps := settings.Hosts[1]
	sampledAt := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	if err := trafficSvc.SaveLatestSnapshot(ctx, vps.ID, vps.Revision, sampledAt,
		&providertraffic.TrafficSample{Remaining: 0, Unit: providertraffic.UnitGB}, ""); err != nil {
		t.Fatal(err)
	}
	sourceSettings, err := trafficSvc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewService(st, dataDir, "prod", lg)
	target := NewService(nil, t.TempDir(), "prod", lg)
	var candidate *Candidate
	mustBackup(t, svc.WithArchive(ctx, Online, "", "test", PlainGzip, "",
		func(ctx context.Context, _ Manifest, name string) error {
			f, err := os.Open(name)
			if err != nil {
				return err
			}
			candidate, err = target.ExtractArchive(ctx, f, "")
			return errors.Join(err, f.Close())
		}))
	defer func() { mustBackup(t, candidate.Close()) }()
	snapshot, err := candidate.Root().ReadFile("app.db")
	mustBackup(t, err)
	if bytes.Contains(snapshot, []byte(credential)) || bytes.Contains(snapshot, []byte(vpsCredential)) {
		t.Fatal("整库快照不得包含功能凭据明文")
	}
	snapDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(snapDir, "app.db"), snapshot, 0o600); err != nil {
		t.Fatalf("写入快照文件失败: %v", err)
	}
	snapSt, err := store.Open(snapDir, "app.db")
	if err != nil {
		t.Fatalf("打开快照库失败: %v", err)
	}
	defer snapSt.Close()

	var enabled int
	var instanceID, snapshotCiphertext, snapshotRevision string
	if err := snapSt.DB().QueryRow(
		`SELECT s.enabled, h.instance_id, h.credential_ciphertext, h.revision
		 FROM provider_traffic_settings s JOIN provider_traffic_hosts h ON h.settings_id = s.id WHERE h.id = 'kiwivm' `).Scan(
		&enabled, &instanceID, &snapshotCiphertext, &snapshotRevision); err != nil {
		t.Fatalf("快照读取功能绑定失败: %v", err)
	}
	if enabled != 1 || instanceID != "123456" || snapshotCiphertext != ciphertext || snapshotRevision != revision {
		t.Fatalf("快照功能绑定不一致: enabled=%d instance=%q ciphertext=%q revision=%q",
			enabled, instanceID, snapshotCiphertext, snapshotRevision)
	}
	var snapshotSigningKey string
	if err := snapSt.DB().QueryRow(
		`SELECT value FROM system_config WHERE key = ?`, config.KeySigningKey).Scan(&snapshotSigningKey); err != nil {
		t.Fatalf("快照读取签名密钥失败: %v", err)
	}
	if snapshotSigningKey != signingKey {
		t.Fatalf("快照签名密钥被改变: got %q want %q", snapshotSigningKey, signingKey)
	}
	plain, err := config.Decrypt(snapshotCiphertext, []byte(snapshotSigningKey))
	if err != nil {
		t.Fatalf("快照密文无法用原签名密钥解密: %v", err)
	}
	if string(plain) != credential {
		t.Fatalf("快照密文解密结果不一致: %q", string(plain))
	}
	restored := providertraffic.NewService(snapSt, config.NewService(snapSt, lg), lg)
	restoredSettings, err := restored.GetSettings(ctx)
	if err != nil || !restoredSettings.HomeEnabled || restoredSettings.IntervalMinutes != 90 ||
		!reflect.DeepEqual(restoredSettings.Hosts, sourceSettings.Hosts) {
		t.Fatalf("备份恢复后的正式版设置或 V.PS 账号关系异常: %v", err)
	}
	_, _, restoredCredential, err := restored.LoadCredential(ctx, providertraffic.ProviderVPS)
	if err != nil || restoredCredential != vpsCredential {
		t.Fatalf("恢复后应能解密 V.PS 账号凭据: %v", err)
	}
	restoredSample, err := restored.LatestSnapshot(ctx, vps.ID)
	if err != nil || restoredSample == nil || restoredSample.Sample == nil || restoredSample.Sample.Remaining != 0 ||
		restoredSample.Sample.Unit != providertraffic.UnitGB || !restoredSample.SampledAt.Equal(sampledAt) {
		t.Fatalf("备份恢复后应保留快照零值和采集时间: %+v, %v", restoredSample, err)
	}
}
