// Package cron 提供后台定时任务：访问日志定期清理。
package cron

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"vpn-sub/internal/admission"
	"vpn-sub/internal/store"
)

// StartAccessLogCleanup 访问日志 90 天自动清理（Design1 §3.4.9）：每日巡检一次；
// 返回 stop 函数供优雅退出时调用
func StartAccessLogCleanup(st *store.Store, lg *slog.Logger) (stop func()) {
	return startDailyCleanup(st.Admission(), func(context.Context) { cleanupOnce(st.DB(), lg) })
}

// cleanupOnce 删除 90 天前的访问日志
func cleanupOnce(db *sql.DB, lg *slog.Logger) {
	cutoff := time.Now().AddDate(0, 0, -90).Format("2006-01-02 15:04:05")
	if _, err := db.Exec(`DELETE FROM access_logs WHERE created_at < ?`, cutoff); err != nil {
		lg.Error("清理访问日志失败", "err", err)
	}
}

// StartMailResultCleanup 邮件终态结果保留 90 天：启动即清理，此后每日巡检一次。
func StartMailResultCleanup(st *store.Store, lg *slog.Logger) (stop func()) {
	return startDailyCleanup(st.Admission(), func(context.Context) { cleanupMailResultsOnce(st.DB(), lg) })
}

func cleanupMailResultsOnce(db *sql.DB, lg *slog.Logger) {
	cutoff := time.Now().AddDate(0, 0, -90)
	if _, err := db.Exec(`DELETE FROM mail_result_logs WHERE recorded_at < ?`, cutoff); err != nil {
		lg.Warn("清理邮件终态结果失败", "err", err)
	}
}

// StartResetTokenCleanup 每日清理过期/已使用的密码重置令牌。
func StartResetTokenCleanup(st *store.Store, lg *slog.Logger) (stop func()) {
	return startDailyCleanup(st.Admission(), func(context.Context) { cleanupResetTokensOnce(st.DB(), lg) })
}

func startDailyCleanup(gate *admission.Gate, run func(context.Context)) func() {
	ctx, cancel := context.WithCancel(context.Background())
	ticker := time.NewTicker(24 * time.Hour)
	go func() {
		defer ticker.Stop()
		for {
			cleanupCtx, release, err := gate.Background(ctx)
			if err != nil {
				return
			}
			run(cleanupCtx)
			release()
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	return cancel
}

// cleanupResetTokensOnce 删除过期或已使用的密码重置令牌。
func cleanupResetTokensOnce(db *sql.DB, lg *slog.Logger) {
	if _, err := db.Exec(`DELETE FROM password_reset_tokens WHERE expires_at < ? OR used = 1`, time.Now().Format("2006-01-02 15:04:05")); err != nil {
		lg.Error("清理密码重置令牌失败", "err", err)
	}
}
