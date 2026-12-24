// Package dataclear 提供数据清理服务（Build3 Step 4）：一键清空所有数据（RESET 确认词 + 二次确认）。
// 执行顺序：先清库（事务）再删数据文件；文件删除失败记录错误日志并提示，不阻断回到 Setup 状态（Design1 §4.8）。
package dataclear

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

const ConfirmWordReset = "RESET" // 一键清空确认词（固定，二次确认由前端负责）

// ErrClearLifecycle 清库前的生命周期暂停失败；数据库不得被清空，调用方应返回可重试的服务不可用错误。
var ErrClearLifecycle = errors.New("清空前置生命周期操作失败")

// Service 数据清理服务
type Service struct {
	store   *store.Store
	dataDir string
	log     *slog.Logger
	// resetRuntimeState 内存态复位回调（server.New 装配注入）：限流计数、实时日志缓冲等
	resetRuntimeState func()
	// beforeClear/afterClear R32-02 邮件生命周期 hook；afterClear 的 cleared 表示数据库清空是否成功。
	beforeClear func(ctx context.Context) error
	afterClear  func(ctx context.Context, cleared bool)
}

func NewService(st *store.Store, dataDir string, lg *slog.Logger) *Service {
	return &Service{store: st, dataDir: dataDir, log: lg}
}

// SetResetRuntimeState 注入内存态复位回调（Build3 Step 5 追加 SSE 连接与短期 Token 复位）
func (s *Service) SetResetRuntimeState(fn func()) {
	s.resetRuntimeState = fn
}

// SetClearHooks 注入清库前后生命周期 hook；after 在所有错误返回路径上保证至少执行一次。
func (s *Service) SetClearHooks(before func(ctx context.Context) error, after func(ctx context.Context, cleared bool)) {
	s.beforeClear = before
	s.afterClear = after
}

// ClearTablesTx 清空全部业务数据表 + 系统配置（单事务内；应急重新初始化与一键清空共用，Build3 Step 6）。
// schema_migrations 保留（迁移框架自持）
func (s *Service) ClearTablesTx(ctx context.Context, tx *sql.Tx) error {
	tables := []string{
		// Build16 素材池新表（先子后父）
		"pool_rule_origins", "pool_source_snapshots", "pool_canonical_rules",
		"pool_sync_tasks", "rule_pool_sources", "rule_pools",
		"xray_ext_traffic", "xray_ext_users", "xray_ext_accounts",
		"traffic_records", "xray_users", "group_nodes", "assembly_blueprints",
		"nodes", "xray_instances", "proxy_groups",
		// 既有表（保留）
		"download_tokens", "share_tokens", "rule_tokens", "password_reset_tokens", "oidc_login_tickets", "oidc_states",
		"mail_result_logs", "access_logs", "versions",
		"custom_subscriptions", "share_subscriptions", "rules", "subscriptions",
		"users", "groups", "platforms",
	}
	// 服务器剩余流量功能表为 Build41 新增；仅含 0001 的旧库或迁移失败后的应急路径允许其尚未建立。
	providerTrafficExists, err := store.TableExistsTx(ctx, tx, "provider_traffic_settings")
	if err != nil {
		return fmt.Errorf("检查服务器剩余流量功能表失败: %w", err)
	}
	if providerTrafficExists {
		if _, err := tx.ExecContext(ctx, "DELETE FROM provider_traffic_settings"); err != nil {
			return fmt.Errorf("清空表 provider_traffic_settings 失败: %w", err)
		}
	}
	for _, t := range tables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+t); err != nil {
			return fmt.Errorf("清空表 %s 失败: %w", t, err)
		}
	}
	// 运行模式由进程启动写入。保留该标记，清空后重新 Setup 无需重启即可生成可恢复的备份。
	if _, err := tx.ExecContext(ctx, "DELETE FROM system_config WHERE key <> ?", config.KeyAppMode); err != nil {
		return fmt.Errorf("清空表 system_config 失败: %w", err)
	}
	return nil
}

// ClearAll 一键清空所有数据——先执行前置邮件生命周期暂停，再清库（事务）、删数据文件、内存态复位；
// 旧会话凭据因签名密钥轮换验签失败自然失效；系统回到未配置状态，无需重启。
func (s *Service) ClearAll(ctx context.Context, confirmWord string) error {
	ctx, release, gateErr := s.store.Admission().Files(ctx)
	if gateErr != nil {
		return gateErr
	}
	defer release()
	if confirmWord != ConfirmWordReset {
		return errors.New("确认词不正确")
	}
	if s.beforeClear != nil {
		if err := s.beforeClear(ctx); err != nil {
			if s.afterClear != nil {
				s.afterClear(context.WithoutCancel(ctx), false)
			}
			return fmt.Errorf("%w: %v", ErrClearLifecycle, err)
		}
	}
	cleared := false
	afterCalled := false
	callAfter := func(cleared bool) {
		if s.afterClear == nil || afterCalled {
			return
		}
		afterCalled = true
		s.afterClear(context.WithoutCancel(ctx), cleared)
	}
	// 保证清库事务失败等所有错误路径恢复派发器；成功路径在清库提交后立即执行。
	defer func() { callAfter(cleared) }()
	// 1) 清库：单事务删除全部业务数据 + 系统配置（含签名密钥、configured 标记）
	//    系统回到未配置状态，回 Setup 后重新推导并写入前端地址等初始值
	if err := s.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		return s.ClearTablesTx(ctx, tx)
	}); err != nil {
		return err
	}
	cleared = true
	callAfter(true) // 清库成功后立即清空短期日志并启动新代次，避免文件删除期间阻塞业务
	// 2) 删版本文件及公开资源，私有备份和索引不在清理范围。失败记录目录并保留 Setup 入口。
	var fileErrs []string
	for _, dir := range []string{"contents", "public"} {
		if err := os.RemoveAll(filepath.Join(s.dataDir, dir)); err != nil {
			fileErrs = append(fileErrs, dir)
			s.log.Error("删除数据文件目录失败", "dir", dir, "err", err)
		}
	}
	// 3) 内存态复位：限流计数、实时日志缓冲（SSE 连接与短期 Token 由 Step 5 追加）同步重置
	if s.resetRuntimeState != nil {
		s.resetRuntimeState()
	}
	// 旧会话凭据因签名密钥轮换（configured 清除后重新 Setup 生成新密钥）验签失败自然失效
	s.log.Warn("一键清空所有数据已执行", "file_errors", fileErrs)
	return nil
}
