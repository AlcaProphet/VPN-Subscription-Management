// Package restore 实现私有工作区内的整站恢复。
package restore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"vpn-sub/internal/auth"
	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/oidc"
	"vpn-sub/internal/store"
	"vpn-sub/migrations"
)

var (
	ErrUnconfigured = errors.New("备份来源尚未完成 Setup")
	ErrNoAdmin      = errors.New("备份没有可用的原活跃管理员登录路径，请在原站恢复本地登录或验证管理员的 OIDC 绑定后重新备份")
	ErrDomain       = errors.New("候选业务数据不兼容")
)

// Authentication 提供候选准备所需的静态判断。OIDC 须在回调地址就绪后，
// 由原活跃管理员通过实际提供方完成验证。
type Authentication struct {
	Local              bool
	OIDC               bool
	AddressNeedsUpdate bool
}

type candidateAuthentication struct {
	Authentication
	oidcReady bool
}

// Validate 只接收归档校验成功且由调用方独占的候选。成功后调用方继续持有，
// 并负责关闭候选。失败时关闭并撤销本次工作区，包含未完成的候选迁移。
func Validate(ctx context.Context, candidate *backup.Candidate) (Authentication, error) {
	result, err := validate(ctx, candidate)
	return result.Authentication, err
}

func validate(ctx context.Context, candidate *backup.Candidate) (_ candidateAuthentication, retErr error) {
	root := candidate.Root()
	defer func() {
		if retErr != nil && candidate.Close() != nil {
			retErr = errors.Join(retErr, backup.ErrCandidateStorage)
		}
	}()
	if candidate.Manifest.SourceMode != "prod" {
		return candidateAuthentication{}, backup.ErrMode
	}
	info, err := root.Lstat("app.db")
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return candidateAuthentication{}, store.ErrCandidateSQLite
	}
	if info.Size() > 1<<30 {
		return candidateAuthentication{}, backup.ErrDatabaseLimit
	}
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		if _, err := root.Lstat("app.db" + suffix); !errors.Is(err, os.ErrNotExist) {
			return candidateAuthentication{}, store.ErrCandidateSQLite
		}
	}
	logger := slog.New(slog.DiscardHandler)
	var paths candidateAuthentication
	err = store.PreflightSQLite(ctx, filepath.Join(root.Name(), "app.db"), candidate.Manifest.SchemaVersion,
		migrations.FS, func() error { return candidate.ReserveSQLiteWrite(info.Size()) },
		func(ctx context.Context, st *store.Store, version int) error {
			cfg := config.NewService(st, logger)
			mode, err := cfg.Get(ctx, config.KeyAppMode)
			if err != nil || mode != candidate.Manifest.SourceMode {
				return backup.ErrMode
			}
			configured, err := cfg.GetBoolStrict(ctx, config.KeyConfigured, false)
			if err != nil || !configured {
				return ErrUnconfigured
			}
			if err := cfg.CheckProductionOIDC(ctx); err != nil {
				if errors.Is(err, config.ErrMockModeRestricted) {
					return err
				}
				return domainError("OIDC 配置", 0)
			}
			key, err := cfg.GetSigningKey(ctx)
			if err != nil {
				return domainError("站点签名密钥", 0)
			}
			if err := validateDomains(ctx, st, cfg, key, root, version); err != nil {
				return err
			}
			paths, err = authentication(ctx, st.DB(), cfg, key)
			return err
		})
	if err != nil {
		return candidateAuthentication{}, err
	}
	return paths, nil
}

func authentication(ctx context.Context, db *sql.DB, cfg *config.Service, key []byte) (candidateAuthentication, error) {
	oidcReady, err := oidc.CheckBackupConfiguration(ctx, db, cfg, key)
	if err != nil {
		return candidateAuthentication{}, domainError("OIDC 配置", 0)
	}
	allowLocal, err := cfg.GetBoolStrict(ctx, config.KeyAllowLocalLogin, true)
	if err != nil {
		return candidateAuthentication{}, domainError("本地认证配置", 0)
	}
	frontend, err := cfg.Get(ctx, config.KeyFrontendURL)
	if err != nil {
		return candidateAuthentication{}, domainError("站点地址", 0)
	}
	callback, err := cfg.Get(ctx, config.KeyCallbackURL)
	if err != nil {
		return candidateAuthentication{}, domainError("站点地址", 0)
	}
	paths := candidateAuthentication{
		Authentication: Authentication{AddressNeedsUpdate: config.CheckRestoreAddresses(frontend, callback, oidcReady) != nil},
		oidcReady:      oidcReady,
	}
	rows, err := db.QueryContext(ctx, `SELECT COALESCE(email,''), COALESCE(password_hash,''), COALESCE(oidc_subject,'')
		FROM users WHERE role = 'admin' AND status = 'active'`)
	if err != nil {
		return candidateAuthentication{}, domainError("管理员账号", 0)
	}
	defer rows.Close()
	for rows.Next() {
		var email, hash, subject string
		if err := rows.Scan(&email, &hash, &subject); err != nil {
			return candidateAuthentication{}, domainError("管理员账号", 0)
		}
		normalized, err := auth.NormalizeEmail(email)
		paths.Local = paths.Local || (allowLocal && err == nil && normalized == email && auth.RecognizesPasswordHash(hash))
		paths.OIDC = paths.OIDC || (oidcReady && strings.TrimSpace(subject) != "")
	}
	if rows.Err() != nil {
		return candidateAuthentication{}, domainError("管理员账号", 0)
	}
	if !paths.Local && !paths.OIDC {
		return candidateAuthentication{}, ErrNoAdmin
	}
	return paths, nil
}

func domainError(domain string, id int64) error {
	if id > 0 {
		return fmt.Errorf("%w（%s %d）", ErrDomain, domain, id)
	}
	return fmt.Errorf("%w（%s）", ErrDomain, domain)
}
