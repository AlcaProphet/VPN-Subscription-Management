package config

import (
	"context"
	"encoding/base64"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"vpn-sub/internal/log"
	"vpn-sub/internal/store"
)

// newTestStore 创建临时库并迁移
func newTestStore(t *testing.T) (*store.Store, *Service) {
	t.Helper()
	st, err := store.Open(t.TempDir(), "test.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	// 用最小内联迁移（避免依赖 embed FS 中的其他迁移）
	fsys := fstest.MapFS{
		"0001_test.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY, applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP);
			CREATE TABLE IF NOT EXISTS system_config (
			key TEXT PRIMARY KEY, value TEXT, updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP);`)},
	}
	if err := st.Migrate(context.Background(), fsys); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	cfg := NewService(st, log.New("error", "console"))
	return st, cfg
}

// TestEncryptDecryptRoundTrip 加密/解密往返一致
func TestEncryptDecryptRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef") // 32 字节
	plain := "smtp-password-secret"
	enc, err := Encrypt([]byte(plain), key)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	// 密文应为 base64url 且不含明文
	if strings.Contains(enc, plain) {
		t.Error("密文不应包含明文")
	}
	if _, err := base64.RawURLEncoding.DecodeString(enc); err != nil {
		t.Errorf("密文不是合法 base64url: %v", err)
	}
	dec, err := Decrypt(enc, key)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if string(dec) != plain {
		t.Errorf("往返不一致: got %q want %q", dec, plain)
	}
}

// TestDecryptTampered 篡改密文返回错误（防篡改）
func TestDecryptTampered(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	enc, err := Encrypt([]byte("secret"), key)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(enc)
	raw[len(raw)-1] ^= 0x01 // 篡改最后一个字节
	if _, err := Decrypt(base64.RawURLEncoding.EncodeToString(raw), key); err == nil {
		t.Error("篡改后的密文应解密失败")
	}
	// 错误密钥解密失败
	if _, err := Decrypt(enc, []byte("another-key-another-key-1234")); err == nil {
		t.Error("错误密钥应解密失败")
	}
}

// TestSensitiveSetGet 编译期固定敏感键 smtp_password 的 Set/Get 自动加解密；
// 未知键（如验证码密钥）保持明文，不依赖运行期注册。
func TestSensitiveSetGet(t *testing.T) {
	_, cfg := newTestStore(t)
	ctx := context.Background()

	if err := cfg.Set(ctx, "smtp_password", "plain-value"); err != nil {
		t.Fatalf("Set 失败: %v", err)
	}
	// 库内应为密文
	raw, err := cfg.GetRaw(ctx, "smtp_password")
	if err != nil {
		t.Fatalf("GetRaw 失败: %v", err)
	}
	if raw == "plain-value" {
		t.Error("敏感值应以密文落库")
	}
	// 读取自动解密
	got, err := cfg.Get(ctx, "smtp_password")
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if got != "plain-value" {
		t.Errorf("Get 解密结果不一致: got %q", got)
	}
	// 未知键仍明文，不受固定敏感键集合影响
	if err := cfg.Set(ctx, "captcha_secret_key", "plain-captcha"); err != nil {
		t.Fatalf("未知键 Set 失败: %v", err)
	}
	if raw, err := cfg.GetRaw(ctx, "captcha_secret_key"); err != nil || raw != "plain-captcha" {
		t.Fatalf("未知键应明文落库: raw=%q err=%v", raw, err)
	}
}

func TestEffectiveSiteName(t *testing.T) {
	_, cfg := newTestStore(t)
	ctx := context.Background()

	if got := cfg.EffectiveSiteName(ctx); got != DefaultSiteName {
		t.Fatalf("缺失配置应回退默认站点名: %q", got)
	}
	if err := cfg.Set(ctx, KeySiteName, "  \t\n"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectiveSiteName(ctx); got != DefaultSiteName {
		t.Fatalf("纯空白配置应回退默认站点名: %q", got)
	}
	if err := cfg.Set(ctx, KeySiteName, "  自定义站点  "); err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectiveSiteName(ctx); got != "自定义站点" {
		t.Fatalf("应优先返回去除首尾空白的已保存站点名: %q", got)
	}
	var nilCfg *Service
	if got := nilCfg.EffectiveSiteName(ctx); got != DefaultSiteName {
		t.Fatalf("nil Service 应回退默认站点名: %q", got)
	}
}

// TestGetSetBasic 普通键读写与类型化读取
func TestGetSetBasic(t *testing.T) {
	_, cfg := newTestStore(t)
	ctx := context.Background()
	if err := cfg.Set(ctx, "some_key", "some_value"); err != nil {
		t.Fatalf("Set 失败: %v", err)
	}
	v, err := cfg.Get(ctx, "some_key")
	if err != nil || v != "some_value" {
		t.Errorf("Get 结果异常: v=%q err=%v", v, err)
	}
	// 覆盖写入
	if err := cfg.Set(ctx, "some_key", "new_value"); err != nil {
		t.Fatalf("Set 覆盖失败: %v", err)
	}
	v, _ = cfg.Get(ctx, "some_key")
	if v != "new_value" {
		t.Errorf("覆盖写入失败: got %q", v)
	}
	// 未设置返回空串
	v, err = cfg.Get(ctx, "missing")
	if err != nil || v != "" {
		t.Errorf("未设置键应返回空串: v=%q err=%v", v, err)
	}
	// 类型化读取
	if err := cfg.Set(ctx, "flag", "true"); err != nil {
		t.Fatal(err)
	}
	if !cfg.GetBool(ctx, "flag", false) {
		t.Error("GetBool(true) 应返回 true")
	}
	if !cfg.GetBool(ctx, "missing", true) {
		t.Error("GetBool 默认值应生效")
	}
	if err := cfg.Set(ctx, "num", "42"); err != nil {
		t.Fatal(err)
	}
	if n := cfg.GetInt(ctx, "num", 0); n != 42 {
		t.Errorf("GetInt 异常: got %d", n)
	}
}

// TestEnsureSigningKey 签名密钥确保：生成后复用不重复生成
func TestEnsureSigningKey(t *testing.T) {
	_, cfg := newTestStore(t)
	ctx := context.Background()
	k1, err := cfg.EnsureSigningKey(ctx)
	if err != nil {
		t.Fatalf("EnsureSigningKey 失败: %v", err)
	}
	if len(k1) != 32 {
		t.Errorf("签名密钥长度应为 32: got %d", len(k1))
	}
	k2, err := cfg.EnsureSigningKey(ctx)
	if err != nil {
		t.Fatalf("再次 EnsureSigningKey 失败: %v", err)
	}
	if string(k1) != string(k2) {
		t.Error("签名密钥应复用不重复生成")
	}
}

// TestConfigDelete 通用单键删除：幂等、不影响其他键，供邮件模板恢复默认使用。
func TestConfigDelete(t *testing.T) {
	_, cfg := newTestStore(t)
	ctx := context.Background()
	if err := cfg.Set(ctx, "keep_key", "keep-value"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(ctx, "mail_template_password_reset", `{"subject":"x","body":"y"}`); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Delete(ctx, "mail_template_password_reset"); err != nil {
		t.Fatalf("删除已存在键失败: %v", err)
	}
	if v, err := cfg.Get(ctx, "mail_template_password_reset"); err != nil || v != "" {
		t.Fatalf("删除后应为缺键: v=%q err=%v", v, err)
	}
	if v, err := cfg.Get(ctx, "keep_key"); err != nil || v != "keep-value" {
		t.Fatalf("删除不应影响其他键: v=%q err=%v", v, err)
	}
	if err := cfg.Delete(ctx, "mail_template_password_reset"); err != nil {
		t.Fatalf("重复删除应幂等成功: %v", err)
	}
}

// readSystemConfigSnapshot 读取 system_config 全表（测试辅助）。
func readSystemConfigSnapshot(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.DB().Query(`SELECT key, value FROM system_config`)
	if err != nil {
		t.Fatalf("读取 system_config 失败: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatalf("扫描 system_config 失败: %v", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 system_config 失败: %v", err)
	}
	return out
}

func equalStringMap(a, b map[string]string) bool {
	return reflect.DeepEqual(a, b)
}
