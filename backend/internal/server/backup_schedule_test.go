package server

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

func TestBackupScheduleHTTP(t *testing.T) {
	srv := newFullMigrationServerInMode(t, "prod")
	if err := srv.cfg.Set(t.Context(), config.KeyConfigured, "true"); err != nil {
		t.Fatal(err)
	}
	admin := regUser(t, srv, "schedule-admin", "schedule-admin@example.test", "synthetic-login-password")
	path := backupsPath + "/schedule"
	backupResponse[any](t, profileReq(t, srv, http.MethodGet, path, "", nil), http.StatusUnauthorized)
	status := backupResponse[backup.ScheduleStatus](t, profileReq(t, srv, http.MethodGet, path, admin, nil), http.StatusOK)
	if status.Enabled || status.State != "disabled" || status.PasswordConfigured || !status.Directory.Available {
		t.Fatal(status)
	}
	secret := "synthetic-schedule-password"
	update := map[string]any{"enabled": true, "cron": "30 1 * * *", "timezone": "America/New_York", "envelope": "age-v1", "retention_days": 7}
	put := func(want int) backup.ScheduleStatus {
		w := profileReq(t, srv, http.MethodPut, path, admin, update)
		if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Body.String(), "password_ciphertext") {
			t.Fatal("计划响应包含凭据")
		}
		return backupResponse[backup.ScheduleStatus](t, w, want)
	}
	put(http.StatusBadRequest)
	update["password"] = "short"
	put(http.StatusBadRequest)
	update["password"] = secret
	update["retention_days"] = 366
	put(http.StatusBadRequest)
	update["retention_days"] = 1
	status = put(http.StatusOK)
	if !status.Enabled || !status.PasswordConfigured || status.State != "active" || status.NextRunAt.IsZero() {
		t.Fatal(status)
	}
	delete(update, "password")
	update["retention_days"] = 365
	if status := put(http.StatusOK); !status.PasswordConfigured {
		t.Fatal("更新时未保留已有密码")
	}
	update["password"] = ""
	put(http.StatusBadRequest)
	update["envelope"] = "gzip"
	if status := put(http.StatusOK); status.PasswordConfigured {
		t.Fatal("显式清除后仍显示已配置密码")
	}
	w := profileReq(t, srv, http.MethodPost, path+"/preview", admin, update)
	preview := backupResponse[struct{ Times []time.Time }](t, w, http.StatusOK)
	if len(preview.Times) != 5 || !preview.Times[0].Equal(put(http.StatusOK).NextRunAt) {
		t.Fatal("预览和保存后的后续时点不一致", preview)
	}
	update["cron"] = "@daily"
	backupResponse[any](t, profileReq(t, srv, http.MethodPost, path+"/preview", admin, update), http.StatusBadRequest)
	if err := srv.store.TxImmediate(t.Context(), func(tx *sql.Tx) error {
		if err := srv.cfg.RenewSessionGenerationTx(t.Context(), tx); err != nil {
			return err
		}
		return srv.cfg.SetTx(t.Context(), tx, store.KeyRecoveryTakeover, store.RecoveryPendingTakeover)
	}); err != nil {
		t.Fatal(err)
	}
	login := profileReq(t, srv, http.MethodPost, "/api/auth/login", "", map[string]string{
		"email": "schedule-admin@example.test", "password": "synthetic-login-password",
	})
	var session struct {
		Data struct{ Token string }
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || login.Code != http.StatusOK || session.Data.Token == "" {
		t.Fatalf("恢复站点登录失败，HTTP %d: %v", login.Code, err)
	}
	admin = session.Data.Token
	status = backupResponse[backup.ScheduleStatus](t, profileReq(t, srv, http.MethodGet, path, admin, nil), http.StatusOK)
	if status.State != store.RecoveryPendingTakeover || !status.NextRunAt.IsZero() || !status.Enabled {
		t.Fatal(status)
	}
	takeover := backupResponse[struct {
		Schedule backup.ScheduleSettings `json:"backup_schedule"`
	}](t, profileReq(t, srv, http.MethodGet, "/api/admin/settings/recovery/takeover", admin, nil), http.StatusOK)
	if !takeover.Schedule.Enabled || takeover.Schedule.Timezone != "America/New_York" || takeover.Schedule.PasswordConfigured {
		t.Fatal(takeover)
	}
	if _, err := srv.store.DB().ExecContext(t.Context(), `UPDATE users SET role='user' WHERE email='schedule-admin@example.test'`); err != nil {
		t.Fatal(err)
	}
	backupResponse[any](t, profileReq(t, srv, http.MethodGet, path, admin, nil), http.StatusForbidden)
}
