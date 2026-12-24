package restore

import (
	"context"
	"database/sql"
	"os"

	"vpn-sub/internal/assembly"
	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/download"
	"vpn-sub/internal/mail"
	"vpn-sub/internal/node"
	"vpn-sub/internal/platform"
	"vpn-sub/internal/pool"
	"vpn-sub/internal/providertraffic"
	"vpn-sub/internal/store"
	"vpn-sub/internal/xray"
)

func validateDomains(ctx context.Context, st *store.Store, cfg *config.Service, key []byte, root *os.Root, version int) error {
	db := st.DB()
	var uid sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT (
		SELECT u.id FROM users u LEFT JOIN groups g ON g.id = u.group_id
		WHERE u.group_id IS NOT NULL AND g.id IS NULL LIMIT 1)`).Scan(&uid)
	if err != nil || uid.Valid {
		return domainError("用户分组", uid.Int64)
	}
	if _, err := cfg.GetBoolStrict(ctx, config.KeyAdvancedMode, false); err != nil {
		return domainError("高级模式设置", 0)
	}
	if _, err := cfg.Get(ctx, "smtp_password"); err != nil {
		return domainError("SMTP 凭据", 0)
	}
	if err := checkMailTemplates(ctx, cfg); err != nil {
		return domainError("邮件模板", 0)
	}
	if err := backup.CheckBackupSchedule(ctx, cfg, key); err != nil {
		return domainError("定时备份计划", 0)
	}
	if id, err := download.CheckBackupTokens(ctx, db); err != nil {
		return domainError("下载 Token 归属", id)
	}
	if id, err := platform.CheckBackupPlatforms(ctx, db); err != nil {
		return domainError("平台配置", id)
	}
	if id, err := node.CheckBackupNodes(ctx, db, key); err != nil {
		return domainError("节点", id)
	}
	if id, err := pool.CheckBackupSnapshots(ctx, db); err != nil {
		return domainError("规则素材", id)
	}
	if id, err := assembly.CheckBackupBlueprints(ctx, db, key); err != nil {
		return domainError("装配蓝图", id)
	}
	if id, err := assembly.CheckBackupProxyGroups(ctx, db); err != nil {
		return domainError("代理组", id)
	}
	if id, err := xray.CheckBackupXray(ctx, db, key); err != nil {
		return domainError("Xray 记录", id)
	}
	if err := providertraffic.CheckBackupTraffic(ctx, db, key, version); err != nil {
		return domainError("云流量记录", 0)
	}
	files, err := backup.ReadManagedFiles(ctx, db)
	if err != nil {
		return domainError("版本或公开资源引用", 0)
	}
	if err := files.VerifyCandidate(ctx, root); err != nil {
		return domainError("业务文件清单", 0)
	}
	return nil
}

func checkMailTemplates(ctx context.Context, cfg *config.Service) error {
	overrides := make(map[string]string)
	for _, def := range mail.Definitions() {
		present, err := cfg.Exists(ctx, def.ConfigKey)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		value, err := cfg.Get(ctx, def.ConfigKey)
		if err != nil {
			return err
		}
		overrides[def.ConfigKey] = value
	}
	return mail.ValidateTemplateOverrides(overrides)
}
