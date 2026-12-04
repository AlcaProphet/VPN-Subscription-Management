package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"vpn-sub/internal/auth"
	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

var (
	ErrScheduleInput        = errors.New("定时备份计划无效")
	ErrScheduleUnconfigured = errors.New("站点尚未完成初始化")
	errScheduleCron         = errors.New("请输入有效的五段 Cron 表达式")
	errScheduleTimezone     = errors.New("请输入有效的 IANA 时区")
	errScheduleRetention    = errors.New("定时备份保留天数须为 1 至 365")
	errSchedulePassword     = errors.New("请填写有效的定时备份密码（至少 8 个字符）")
	errScheduleKey          = errors.New("无法解密定时备份密码，请更新计划密码")
	errScheduleSnapshot     = errors.New("站点已清空或已更换，定时备份未发布")
)

type SchedulePlan struct {
	Enabled       bool     `json:"enabled"`
	Cron          string   `json:"cron"`
	Timezone      string   `json:"timezone"`
	RetentionDays int      `json:"retention_days"`
	Envelope      Envelope `json:"envelope"`
}

type ScheduleUpdate struct {
	SchedulePlan
	Password *string `json:"password"`
}

type ScheduleSettings struct {
	SchedulePlan
	PasswordConfigured bool `json:"password_configured"`
}

type ScheduleStatus struct {
	ScheduleSettings
	State      string                 `json:"state"`
	NextRunAt  time.Time              `json:"next_run_at,omitzero"`
	LastRun    *Job                   `json:"last_run,omitempty"`
	Directory  ArchiveDirectoryStatus `json:"backup_directory"`
	Diagnostic string                 `json:"diagnostic,omitempty"`
}

type savedSchedule struct {
	SchedulePlan
	Generation  string    `json:"generation"`
	SiteID      string    `json:"site_id"`
	EffectiveAt time.Time `json:"effective_at"`
	Ciphertext  string    `json:"password_ciphertext,omitempty"`
}

type ScheduleService struct {
	store *store.Store
	cfg   *config.Service
	jobs  *Jobs
	now   func() time.Time
	wake  chan struct{}
	mu    sync.Mutex // 计划保存与当期作业受理串行。
	last  *Job       // 目录无法登记时的最近一次失败，目录可用时以持久记录为准。
}

func NewSchedule(st *store.Store, cfg *config.Service, jobs *Jobs) *ScheduleService {
	return &ScheduleService{store: st, cfg: cfg, jobs: jobs, now: time.Now, wake: make(chan struct{}, 1)}
}

func validRetention(days int) bool { return days >= 1 && days <= 365 }

func (p SchedulePlan) validate() error {
	if !validRetention(p.RetentionDays) {
		return errScheduleRetention
	}
	if p.Envelope != AgeV1 && p.Envelope != PlainGzip {
		return ErrArchiveInvalid
	}
	_, err := parseScheduleCalendar(p.Cron, p.Timezone)
	return err
}

func decodeSchedule(raw string) (savedSchedule, error) {
	if raw == "" {
		return savedSchedule{SchedulePlan: SchedulePlan{Cron: "0 3 * * *", Timezone: "UTC", RetentionDays: 7, Envelope: AgeV1}}, nil
	}
	var plan savedSchedule
	if err := json.Unmarshal([]byte(raw), &plan); err != nil || !validJobID(plan.Generation) || !validJobID(plan.SiteID) ||
		plan.EffectiveAt.IsZero() || plan.validate() != nil || (plan.Enabled && plan.Envelope == AgeV1 && plan.Ciphertext == "") {
		return savedSchedule{}, errors.New("已保存的定时备份计划格式无效")
	}
	return plan, nil
}

func (p savedSchedule) password(key []byte) (string, error) {
	plain, err := config.Decrypt(p.Ciphertext, key)
	if err != nil || auth.ValidatePassword(string(plain)) != nil || !config.SecretUsable(string(plain)) {
		return "", errScheduleKey
	}
	return string(plain), nil
}

func (p savedSchedule) save(ctx context.Context, tx *sql.Tx, cfg *config.Service) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return cfg.SetTx(ctx, tx, config.KeyBackupSchedule, string(data))
}

func (s *ScheduleService) Save(ctx context.Context, update ScheduleUpdate) error {
	if err := update.validate(); err != nil {
		return fmt.Errorf("%w，%s", ErrScheduleInput, err)
	}
	if update.Password != nil && *update.Password != "" && auth.ValidatePassword(*update.Password) != nil {
		return fmt.Errorf("%w，%s", ErrScheduleInput, errSchedulePassword)
	}
	gen, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.store.TxImmediate(ctx, func(tx *sql.Tx) error {
		configured, err := s.cfg.GetTx(ctx, tx, config.KeyConfigured)
		if err != nil {
			return err
		}
		if configured != "true" {
			return ErrScheduleUnconfigured
		}
		raw, err := s.cfg.GetTx(ctx, tx, config.KeyBackupSchedule)
		if err != nil {
			return err
		}
		plan, err := decodeSchedule(raw)
		if err != nil {
			return err
		}
		plan.SchedulePlan = update.SchedulePlan
		plan.Cron = strings.Join(strings.Fields(plan.Cron), " ")
		plan.Generation = gen.String()
		if plan.SiteID == "" {
			plan.SiteID = plan.Generation
		}
		if update.Password != nil {
			plan.Ciphertext = ""
			if *update.Password != "" {
				plan.Ciphertext, err = s.cfg.EncryptWithTx(ctx, tx, *update.Password)
				if err != nil {
					return err
				}
			}
		}
		if plan.Enabled && plan.Envelope == AgeV1 {
			if plan.Ciphertext == "" {
				return fmt.Errorf("%w，%s", ErrScheduleInput, errSchedulePassword)
			}
			key, err := s.cfg.GetSigningKeyTx(ctx, tx)
			if err != nil {
				return err
			}
			if _, err := plan.password(key); err != nil {
				return fmt.Errorf("%w，%s", ErrScheduleInput, err)
			}
		}
		plan.EffectiveAt = s.now().UTC()
		return plan.save(ctx, tx, s.cfg)
	})
	if err == nil {
		s.NotifyChange()
	}
	return err
}

func (s *ScheduleService) NotifyChange() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *ScheduleService) load(ctx context.Context) (savedSchedule, error) {
	raw, err := s.cfg.Get(ctx, config.KeyBackupSchedule)
	if err != nil {
		return savedSchedule{}, err
	}
	return decodeSchedule(raw)
}

func (s *ScheduleService) Preview(expression, timezone string) ([]time.Time, error) {
	calendar, err := parseScheduleCalendar(expression, timezone)
	if err != nil {
		return nil, fmt.Errorf("%w，%s", ErrScheduleInput, err)
	}
	return nextScheduleTimes(calendar, s.now(), previewLimit), nil
}

// Settings 返回管理端和接管面板共用的计划及密码配置标记。
func (s *ScheduleService) Settings(ctx context.Context) (ScheduleSettings, error) {
	plan, err := s.load(ctx)
	if err != nil {
		return ScheduleSettings{}, err
	}
	return ScheduleSettings{SchedulePlan: plan.SchedulePlan, PasswordConfigured: plan.Ciphertext != ""}, nil
}

func (s *ScheduleService) Status(ctx context.Context) (ScheduleStatus, error) {
	settings, err := s.Settings(ctx)
	if err != nil {
		return ScheduleStatus{}, err
	}
	status := ScheduleStatus{ScheduleSettings: settings, State: "disabled"}
	pending, err := store.TakeoverPending(ctx, s.store.DB())
	if err != nil {
		return ScheduleStatus{}, err
	}
	if pending {
		status.State = store.RecoveryPendingTakeover
	} else if status.Enabled {
		status.State = store.RecoveryActive
		calendar, err := parseScheduleCalendar(status.Cron, status.Timezone)
		if err != nil {
			return status, err
		}
		now := s.now().UTC()
		status.NextRunAt = calendar.next(now, now.AddDate(5, 0, 0))
	}
	status.Directory = s.jobs.backup.ArchiveDirectory(s.jobs.dir)
	status.LastRun, status.Diagnostic = s.jobs.lastScheduled(ctx)
	if !status.Directory.Available && status.Diagnostic == "" {
		status.Diagnostic = ErrArtifactStorage.Error()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last != nil && (status.LastRun == nil || s.last.ScheduledFor.After(status.LastRun.ScheduledFor)) {
		status.LastRun = s.last
	}
	return status, nil
}

// CheckBackupSchedule 校验归档中业务库的计划及定时备份密码密文。
func CheckBackupSchedule(ctx context.Context, cfg *config.Service, key []byte) error {
	raw, err := cfg.Get(ctx, config.KeyBackupSchedule)
	if err != nil {
		return err
	}
	plan, err := decodeSchedule(raw)
	if err != nil || plan.Ciphertext == "" {
		return err
	}
	_, err = plan.password(key)
	return err
}

// RenewScheduleGenerationTx 让恢复后的计划时点与目标机历史记录独立判重。
func RenewScheduleGenerationTx(ctx context.Context, tx *sql.Tx, cfg *config.Service) error {
	raw, err := cfg.GetTx(ctx, tx, config.KeyBackupSchedule)
	if err != nil || raw == "" {
		return err
	}
	plan, err := decodeSchedule(raw)
	if err != nil {
		return err
	}
	gen, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	plan.Generation, plan.EffectiveAt = gen.String(), time.Now().UTC()
	return plan.save(ctx, tx, cfg)
}

func (p savedSchedule) checkSnapshot(ctx context.Context, db *sql.DB) error {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM system_config WHERE key = ?`, config.KeyBackupSchedule).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return errScheduleSnapshot
	}
	if err != nil {
		return err
	}
	current, err := decodeSchedule(raw)
	if err != nil {
		return err
	}
	if current.SiteID != p.SiteID {
		return errScheduleSnapshot
	}
	return nil
}
