package restore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"vpn-sub/internal/assembly"
	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/mail"
	"vpn-sub/internal/node"
	"vpn-sub/internal/platform"
	"vpn-sub/internal/pool"
	"vpn-sub/internal/proxytrust"
	"vpn-sub/internal/setup"
	"vpn-sub/internal/store"
	"vpn-sub/internal/user"
	"vpn-sub/internal/version"
	"vpn-sub/migrations"
)

var syntheticKey = []byte{0, 0xff, 0xfe, 0x80, 13, 0, 1, 2, 3}

func TestValidateArchivePreservesBusinessData(t *testing.T) {
	st, cfg, source := newRestoreSource(t, migrations.FS)
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	must(t, cfg.Set(ctx, "smtp_password", "synthetic-smtp"))
	must(t, cfg.Set(ctx, config.KeyAdvancedMode, "true"))
	_, err := node.NewService(st, cfg, logger).CreateManual(ctx, node.CreateManualInput{
		Name: "synthetic-node", Protocol: "vless", Host: "node.example.org", Port: 443,
		ProtocolJSON: map[string]any{"uuid": "3877d169-db1a-401c-9b00-83424e3f3e54"},
	})
	must(t, err)
	// 同一归档同时包含现行状态和只保存协议参数的历史 v1 状态。
	execFixture(t, st, `INSERT INTO nodes (source,name,protocol,host,port,protocol_json)
		SELECT source,'legacy-node',protocol,host,port,protocol_json FROM nodes WHERE name='synthetic-node'`)
	poolSvc := pool.NewService(st, logger)
	p, err := poolSvc.Create(ctx, "synthetic-rules", nil, false, "04:00")
	must(t, err)
	_, err = poolSvc.CreateEntry(ctx, p.ID, "DOMAIN-SUFFIX", "example.org")
	must(t, err)
	credential, err := config.Encrypt([]byte("synthetic-provider"), syntheticKey)
	must(t, err)
	execFixture(t, st, `
		INSERT INTO provider_traffic_settings (id,enabled) VALUES (1,1);
		INSERT INTO subscriptions (id,slug,name,platform_id) VALUES (1,'sub-synthetic','synthetic',1);
		INSERT INTO custom_subscriptions (id,slug,user_id,platform_id) VALUES (1,'custom-synthetic',1,1);
		INSERT INTO download_tokens (token,user_id,platform_id,custom_sub_id) VALUES ('synthetic-download',1,1,1);
		INSERT INTO share_subscriptions (id,slug,name) VALUES (1,'share-synthetic','synthetic');
		INSERT INTO share_tokens (token,share_id) VALUES ('synthetic-share',1);
		INSERT INTO rules (id,slug,name) VALUES (1,'rule-synthetic','synthetic');
		INSERT INTO rule_tokens (token,rule_id) VALUES ('synthetic-rule',1);`)
	execFixture(t, st, `INSERT INTO provider_traffic_accounts
		(id,provider,name,credential_ciphertext,credential_revision,edit_revision) VALUES ('vps-synthetic','vps','synthetic',?,'credential-r1','account-r1')`, credential)
	execFixture(t, st, `INSERT INTO provider_traffic_hosts
		(id,provider,instance_id,name,account_id,revision,edit_revision) VALUES ('host-synthetic','vps','123','synthetic','vps-synthetic','host-r1','host-edit-r1');
		INSERT INTO provider_traffic_latest (host_id,binding_revision,attempted_at,sampled_at,remaining,unit)
			VALUES ('host-synthetic','host-r1',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,100,'GB');`)
	execFixture(t, st, `INSERT INTO xray_ext_accounts (name,email,uuid_encrypted,proxy_secret_encrypted)
		VALUES ('synthetic','xray@example.org',?,?)`, credential, credential)
	versions := version.NewService(st, source, logger)
	for _, plan := range []string{`{}`, `{"head":{},"manual_proxies":[],"proxy_groups":[],"rules":[]}`} {
		_, _, err = versions.CreateVersion(ctx, version.OwnerSubscription, 1,
			version.TextContent{Text: []byte("proxies: []"), Name: "synthetic.yaml"}, version.CreateOptions{
				Activate: true,
				AfterCreate: func(tx *sql.Tx, versionID int64, _ []byte) error {
					return assembly.NewService(st, cfg, logger).SaveBlueprintTx(ctx, tx, versionID,
						assembly.GenerateInput{TargetSyntax: assembly.ClashYAML, PlatformID: 1}, []byte(plan))
				},
			})
		must(t, err)
	}
	// Build6 的明文字符串数组仍走下载的历史占位替换路径。
	execFixture(t, st, `UPDATE assembly_blueprints SET render_plan_json =
		'{"manual_proxies":[],"proxy_groups":[],"rules":["DOMAIN-SUFFIX,example.org,PROXY"]}' WHERE version_id=1`)
	_, err = platform.NewService(st, source, versions, logger).UploadInstaller(ctx, 1, strings.NewReader("synthetic"), "synthetic.bin")
	must(t, err)
	admin := config.NewAdminService(cfg, st, nil, source, "prod", logger, nil)
	must(t, admin.SaveSiteInfo(ctx, "Synthetic", bytes.NewReader([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}), "site.png"))

	for _, envelope := range []backup.Envelope{backup.PlainGzip, backup.AgeV1} {
		t.Run(string(envelope), func(t *testing.T) {
			candidate, _ := extractFixture(t, st, source, envelope)
			name := filepath.Join(candidate.Root().Name(), "app.db")
			before, err := os.ReadFile(name)
			must(t, err)
			paths, err := Validate(t.Context(), candidate)
			must(t, err)
			if paths != (Authentication{Local: true}) {
				t.Fatalf("静态认证路径判断错误: %+v", paths)
			}
			after, err := os.ReadFile(name)
			must(t, err)
			if !bytes.Equal(before, after) {
				t.Fatal("无需迁移的候选 SQLite 被修改")
			}
			db, err := store.OpenReadOnly(name)
			must(t, err)
			defer func() { must(t, db.Close()) }()
			var key []byte
			must(t, db.QueryRow(`SELECT value FROM system_config WHERE key = 'signing_key'`).Scan(&key))
			if !bytes.Equal(key, syntheticKey) {
				t.Fatal("签名密钥原字节未保留")
			}
		})
	}
	execFixture(t, st, `UPDATE assembly_blueprints SET render_plan_json='{"format_version":200}' WHERE version_id=1`)
	candidate, _ := extractFixture(t, st, source, backup.PlainGzip)
	if _, err := Validate(ctx, candidate); !errors.Is(err, ErrDomain) || !strings.Contains(err.Error(), "装配蓝图 1") {
		t.Fatalf("未知计划未被拒绝: %v", err)
	}
}

func TestValidateArchiveUpgradesOnlyCandidate(t *testing.T) {
	prefix := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.FS, ".")
	must(t, err)
	for _, entry := range entries[:4] {
		data, err := fs.ReadFile(migrations.FS, entry.Name())
		must(t, err)
		prefix[entry.Name()] = &fstest.MapFile{Data: data}
	}
	st, _, source := newRestoreSource(t, prefix)
	credential, err := config.Encrypt([]byte("synthetic-credential"), syntheticKey)
	must(t, err)
	execFixture(t, st, `INSERT INTO provider_traffic_settings (id) VALUES (1)`)
	execFixture(t, st, `INSERT INTO provider_traffic_hosts
		(id,provider,instance_id,name,credential_ciphertext,revision,edit_revision)
		VALUES ('host-b','kiwivm','100','synthetic',?,'r1','e1'),
		       ('host-a','kiwivm','200','synthetic',?,'r2','e2')`, credential, credential)
	execFixture(t, st, `INSERT INTO provider_traffic_latest (host_id,binding_revision,attempted_at,sampled_at,remaining,unit)
		VALUES ('host-b','r1',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,123.5,'GiB')`)
	candidate, target := extractFixture(t, st, source, backup.PlainGzip)
	marker := filepath.Join(target, "app-prod.db")
	must(t, os.WriteFile(marker, []byte("target-marker"), 0o600))
	_, err = Validate(t.Context(), candidate)
	must(t, err)
	db, err := store.OpenReadOnly(filepath.Join(candidate.Root().Name(), "app.db"))
	must(t, err)
	defer func() { must(t, db.Close()) }()
	var order string
	must(t, db.QueryRow(`SELECT group_concat(id) FROM (SELECT id FROM provider_traffic_hosts ORDER BY display_order)`).Scan(&order))
	var remaining float64
	must(t, db.QueryRow(`SELECT remaining FROM provider_traffic_latest WHERE host_id='host-b' AND binding_revision='r1'`).Scan(&remaining))
	var sourceVersion int
	must(t, st.DB().QueryRow(`SELECT max(version) FROM schema_migrations`).Scan(&sourceVersion))
	bytes, err := os.ReadFile(marker)
	must(t, err)
	if order != "host-b,host-a" || remaining != 123.5 || sourceVersion != 4 || string(bytes) != "target-marker" {
		t.Fatalf("候选迁移改变了预期顺序、读数或源/目标: %s %g %d", order, remaining, sourceVersion)
	}
}

func TestValidateArchiveRejectsIncompatibleDomains(t *testing.T) {
	credential, err := config.Encrypt([]byte("synthetic-provider"), syntheticKey)
	must(t, err)
	for _, tc := range []struct {
		name, sql, file, domain string
		want                    error
		args                    []any
	}{
		{name: "非 Production", sql: "UPDATE system_config SET value='dev' WHERE key='app_mode'", want: backup.ErrMode},
		{name: "未初始化", sql: "UPDATE system_config SET value='false' WHERE key='configured'", want: ErrUnconfigured},
		{name: "mock 提供方", sql: "INSERT INTO system_config(key,value) VALUES ('oidc_provider_type','mock')", want: config.ErrMockModeRestricted},
		{name: "mock 空键", sql: "INSERT INTO system_config(key,value) VALUES ('oidc_params_mock','')", want: config.ErrMockModeRestricted},
		{name: "mock NULL 键", sql: "INSERT INTO system_config(key,value) VALUES ('oidc_params_mock',NULL)", want: config.ErrMockModeRestricted},
		{name: "无可用管理员", sql: "UPDATE users SET role='admin',status='pending'", want: ErrNoAdmin},
		{name: "本地登录已关闭", sql: "INSERT INTO system_config(key,value) VALUES ('allow_local_login','false')", want: ErrNoAdmin},
		{name: "异常哈希", sql: "UPDATE users SET password_hash='synthetic-private-marker'", want: ErrNoAdmin},
		{name: "用户分组", sql: "UPDATE users SET group_id=999", want: ErrDomain, domain: "用户分组 1"},
		{name: "SMTP 密文", sql: "INSERT INTO system_config(key,value) VALUES ('smtp_password','synthetic-private-marker')", want: ErrDomain, domain: "SMTP 凭据"},
		{name: "Token 跨平台", sql: `INSERT INTO subscriptions(id,slug,name,platform_id,product_type) SELECT 1,'sub-synthetic','synthetic',id,product_type FROM platforms WHERE id=1;
			INSERT INTO download_tokens(token,user_id,platform_id,subscription_id) VALUES ('synthetic-private-marker',1,2,1)`, want: ErrDomain, domain: "下载 Token 归属 1"},
		{name: "超前节点状态", sql: `INSERT INTO nodes(source,name,protocol,host,port,state_format_version)
			VALUES ('manual','synthetic-private-marker','vless','node.example.org',443,200)`, want: ErrDomain, domain: "节点 1"},
		{name: "超前素材统计", sql: `INSERT INTO rule_pools(id,name) VALUES (1,'synthetic');
			INSERT INTO rule_pool_sources(id,pool_id,kind,sort_order) VALUES (1,1,'manual',0);
			INSERT INTO pool_source_snapshots(id,source_id,status,stats_json)
			VALUES (1,1,'active','{"schema_version":200}')`, want: ErrDomain, domain: "规则素材 1"},
		{name: "独立账号坏密文", sql: `INSERT INTO xray_ext_accounts(name,email,uuid_encrypted,proxy_secret_encrypted)
			VALUES ('synthetic','xray@example.org','synthetic-private-marker','bad')`, want: ErrDomain, domain: "Xray 记录 1"},
		{name: "OIDC Client Secret 损坏", sql: `INSERT INTO system_config(key,value) VALUES
			('oidc_params_generic','{"base_url":"https://id.example.org","client_id":"synthetic","client_secret":"synthetic-private-marker"}')`, want: ErrDomain, domain: "OIDC 配置"},
		{name: "坏主机账号归属", sql: `INSERT INTO provider_traffic_settings (id) VALUES (1);
			INSERT INTO provider_traffic_hosts(id,provider,instance_id,name,credential_ciphertext,revision,edit_revision)
			VALUES ('host','vps','123','synthetic',?,'r1','e1')`, args: []any{credential}, want: ErrDomain, domain: "云流量记录"},
		{name: "旧绑定读数", sql: `INSERT INTO provider_traffic_settings (id) VALUES (1);
			INSERT INTO provider_traffic_hosts(id,provider,instance_id,name,credential_ciphertext,revision,edit_revision)
			VALUES ('host','kiwivm','123','synthetic',?,'r2','e1');
			INSERT INTO provider_traffic_latest (host_id,binding_revision,attempted_at,sampled_at,remaining,unit)
			VALUES ('host','r1',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,123.5,'GiB')`, args: []any{credential}, want: ErrDomain, domain: "云流量记录"},
		{name: "多余公开文件", file: "public/synthetic-extra.bin", want: ErrDomain, domain: "业务文件清单"},
		{name: "候选 SQLite 附属文件", file: "app.db-wal", want: store.ErrCandidateSQLite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _, source := newRestoreSource(t, migrations.FS)
			if tc.sql != "" {
				execFixture(t, st, tc.sql, tc.args...)
			}
			candidate, target := extractFixture(t, st, source, backup.PlainGzip)
			name := candidate.Root().Name()
			if tc.file != "" {
				must(t, candidate.Root().MkdirAll(filepath.Dir(tc.file), 0o700))
				must(t, candidate.Root().WriteFile(tc.file, []byte("synthetic"), 0o600))
			}
			marker := filepath.Join(target, "app-prod.db")
			must(t, os.WriteFile(marker, []byte("untouched"), 0o600))
			_, err := Validate(t.Context(), candidate)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.domain) || strings.Contains(err.Error(), "synthetic-private-marker") {
				t.Fatalf("拒绝分类错误或泄露输入: %v", err)
			}
			if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("失败工作区未清理: %v", err)
			}
			m, err := os.ReadFile(marker)
			must(t, err)
			if string(m) != "untouched" {
				t.Fatal("失败修改了原目标")
			}
		})
	}
}

func TestValidateArchiveMissingReferencedContent(t *testing.T) {
	st, _, source := newRestoreSource(t, migrations.FS)
	execFixture(t, st, `INSERT INTO subscriptions (id,slug,name,platform_id) VALUES (1,'sub-synthetic','synthetic',1)`)
	versions := version.NewService(st, source, slog.New(slog.DiscardHandler))
	_, _, err := versions.CreateVersion(t.Context(), version.OwnerSubscription, 1,
		version.TextContent{Text: []byte("synthetic"), Name: "synthetic.yaml"}, version.CreateOptions{Activate: true})
	must(t, err)
	candidate, _ := extractFixture(t, st, source, backup.PlainGzip)
	root := candidate.Root().Name()
	must(t, candidate.Root().Remove("contents/subscription/1/v1"))
	if _, err := Validate(t.Context(), candidate); !errors.Is(err, ErrDomain) || !strings.Contains(err.Error(), "业务文件清单") {
		t.Fatalf("缺少业务文件未被预检拒绝: %v", err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("失败工作区未清理: %v", err)
	}
}

func TestValidateArchiveRejectsDamagedMailTemplate(t *testing.T) {
	st, cfg, source := newRestoreSource(t, migrations.FS)
	ctx := t.Context()
	must(t, cfg.Set(ctx, "mail_template_future", "unknown extension"))
	candidate, _ := extractFixture(t, st, source, backup.PlainGzip)
	_, err := Validate(ctx, candidate)
	must(t, err)
	var stored string
	db, err := store.OpenReadOnly(filepath.Join(candidate.Root().Name(), "app.db"))
	must(t, err)
	must(t, db.QueryRowContext(ctx, "SELECT value FROM system_config WHERE key = 'mail_template_future'").Scan(&stored))
	must(t, db.Close())
	if stored != "unknown extension" {
		t.Fatal("预检后未知邮件模板键应保持原值")
	}

	must(t, cfg.Set(ctx, mail.ConfigKeyPasswordReset, `{"subject":"缺少链接","body":"缺少重置链接"}`))
	damaged, _ := extractFixture(t, st, source, backup.PlainGzip)
	path := damaged.Root().Name()
	if _, err := Validate(ctx, damaged); !errors.Is(err, ErrDomain) || !strings.Contains(err.Error(), "邮件模板") {
		t.Fatalf("损坏的邮件模板应由候选预检拒绝: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("失败候选工作区未清理: %v", err)
	}
}

func TestValidateArchiveOIDCOnlyAndRepairableAddress(t *testing.T) {
	st, cfg, source := newRestoreSource(t, migrations.FS)
	ctx := t.Context()
	secret, err := config.Encrypt([]byte("synthetic-oidc"), syntheticKey)
	must(t, err)
	for k, v := range map[string]string{
		config.KeyAllowLocalLogin: "false", "oidc_configured": "true", "oidc_provider_type": "generic",
		"oidc_params_generic": `{"base_url":"https://id.example.org","client_id":"synthetic","client_secret":"` + secret + `"}`,
	} {
		must(t, cfg.Set(ctx, k, v))
	}
	candidate, _ := extractFixture(t, st, source, backup.PlainGzip)
	if _, err := Validate(ctx, candidate); !errors.Is(err, ErrNoAdmin) {
		t.Fatalf("未绑定原管理员不应通过: %v", err)
	}
	execFixture(t, st, `UPDATE users SET oidc_subject='synthetic-subject' WHERE role='admin'`)
	candidate, _ = extractFixture(t, st, source, backup.PlainGzip)
	paths, err := Validate(ctx, candidate)
	must(t, err)
	if paths != (Authentication{OIDC: true}) {
		t.Fatalf("OIDC 静态认证路径判断错误: %+v", paths)
	}
	must(t, cfg.Set(ctx, config.KeyCallbackURL, "https://site.example.org/wrong-path"))
	candidate, _ = extractFixture(t, st, source, backup.PlainGzip)
	paths, err = Validate(ctx, candidate)
	must(t, err)
	if paths != (Authentication{OIDC: true, AddressNeedsUpdate: true}) {
		t.Fatalf("可修正地址分支丢失: %+v", paths)
	}
}

func newRestoreSource(t *testing.T, sequence fs.FS) (*store.Store, *config.Service, string) {
	t.Helper()
	dir := t.TempDir()
	log := slog.New(slog.DiscardHandler)
	st, err := store.Open(dir, "app-prod.db", store.WithLogger(log))
	must(t, err)
	t.Cleanup(func() { must(t, st.Close()) })
	must(t, st.Migrate(t.Context(), sequence))
	cfg := config.NewService(st, log)
	must(t, cfg.Set(t.Context(), config.KeyAppMode, "prod"))
	must(t, cfg.Set(t.Context(), config.KeySigningKey, string(syntheticKey)))
	trust, err := proxytrust.Parse("off", "")
	must(t, err)
	must(t, setup.NewService(st, cfg, log, trust).CompleteQuickStart(t.Context(), httptest.NewRequest("POST", "https://site.example.org", nil)))
	_, err = user.NewService(st, cfg, log).Register(t.Context(), "synthetic-admin", "admin@example.org", "synthetic-password")
	must(t, err)
	return st, cfg, dir
}

func extractFixture(t *testing.T, st *store.Store, source string, envelope backup.Envelope) (*backup.Candidate, string) {
	t.Helper()
	ctx := t.Context()
	log := slog.New(slog.DiscardHandler)
	target := t.TempDir()
	src := backup.NewService(st, source, "prod", log)
	dst := backup.NewService(nil, target, "prod", log)
	var candidate *backup.Candidate
	const password = "synthetic-archive-password"
	must(t, src.WithArchive(ctx, backup.Online, "", "diagnostic-only", envelope, password,
		func(ctx context.Context, _ backup.Manifest, name string) error {
			f, err := os.Open(name)
			if err != nil {
				return err
			}
			candidate, err = dst.ExtractArchive(ctx, f, password)
			return errors.Join(err, f.Close())
		}))
	t.Cleanup(func() { must(t, candidate.Close()) })
	return candidate, target
}

func execFixture(t *testing.T, st *store.Store, sql string, args ...any) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), sql, args...)
	must(t, err)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
