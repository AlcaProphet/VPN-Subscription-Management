package backup

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vpn-sub/internal/config"
	"vpn-sub/internal/dataclear"
	"vpn-sub/internal/store"
)

func TestScheduleCalendar(t *testing.T) {
	for _, tt := range []struct{ expression, zone, after, want string }{
		{"30 2 * * *", "America/New_York", "2026-03-08T00:00:00Z", "2026-03-09T06:30:00Z"},
		{"30 1 * * *", "America/New_York", "2026-11-01T04:00:00Z", "2026-11-01T05:30:00Z"},
		{"30 1 * * *", "America/New_York", "2026-11-01T05:30:00Z", "2026-11-02T06:30:00Z"},
		{"30 1 * * *", "America/New_York", "2026-11-01T06:00:00Z", "2026-11-02T06:30:00Z"},
		{"15 2 * * *", "Australia/Lord_Howe", "2026-10-03T00:00:00Z", "2026-10-04T15:15:00Z"},
		{"45 1 * * *", "Australia/Lord_Howe", "2026-04-04T14:45:00Z", "2026-04-05T15:15:00Z"},
		{"0 9 * * MON-FRI", "Asia/Kathmandu", "2026-12-05T00:00:00Z", "2026-12-07T03:15:00Z"},
		{"0 13 1 JAN MON", "UTC", "2026-12-30T00:00:00Z", "2027-01-01T13:00:00Z"},
		{"0 0 * * *", "America/New_York", "2040-12-30T11:00:00Z", "2040-12-31T05:00:00Z"},
	} {
		t.Run(tt.zone+"/"+tt.after, func(t *testing.T) {
			calendar, err := parseScheduleCalendar(tt.expression, tt.zone)
			mustBackup(t, err)
			got := nextScheduleTimes(calendar, scheduleTime(t, tt.after), previewLimit)
			if len(got) != previewLimit || !got[0].Equal(scheduleTime(t, tt.want)) || got[0].Location().String() != tt.zone {
				t.Fatalf("预览不符合日历: %v，期望首个 %s", got, tt.want)
			}
		})
	}
	for _, bad := range []string{"* * * *", "0 * * * * *", "@daily", "TZ=UTC * * * *", "CRON_TZ=UTC * * * * *", "*/0 * * * *", "0,,1 * * * *", "60 0 * * *"} {
		if _, err := parseScheduleCalendar(bad, "UTC"); !errors.Is(err, errScheduleCron) {
			t.Errorf("接受非法表达式 %q: %v", bad, err)
		}
	}
	for _, bad := range []string{"", "Local", "Mars/Cydonia", "/etc/localtime", "UTC+08:00"} {
		if _, err := parseScheduleCalendar("* * * * *", bad); !errors.Is(err, errScheduleTimezone) {
			t.Errorf("接受非法时区 %q: %v", bad, err)
		}
	}
	calendar, err := parseScheduleCalendar("0 0 29 FEB *", "UTC")
	mustBackup(t, err)
	if times := nextScheduleTimes(calendar, scheduleTime(t, "2026-01-01T00:00:00Z"), previewLimit); len(times) != 1 || times[0].Year() != 2028 {
		t.Fatalf("预览超出固定五年窗口: %v", times)
	}
}

func scheduleTime(t *testing.T, raw string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, raw)
	mustBackup(t, err)
	return at
}

func newScheduleFixture(t *testing.T, now *time.Time, directory string) (*ScheduleService, *Service, *config.Service) {
	t.Helper()
	st, svc, _ := newTestBackup(t)
	cfg := config.NewService(st, svc.log)
	mustBackup(t, cfg.Set(t.Context(), config.KeyConfigured, "true"))
	schedule := NewSchedule(st, cfg, NewJobs(svc, directory))
	schedule.now = func() time.Time { return *now }
	return schedule, svc, cfg
}

func armSchedule(t *testing.T, s *ScheduleService, want time.Time) string {
	t.Helper()
	plan, got, err := s.nextRun(t.Context())
	mustBackup(t, err)
	if !got.Equal(want) {
		t.Fatalf("下一次定时备份为 %v，预期 %v", got, want)
	}
	return plan.Generation
}

func TestScheduleFoldAndRestartNeverRetry(t *testing.T) {
	first := scheduleTime(t, "2026-11-01T05:30:00Z")
	second := first.Add(time.Hour)
	next := scheduleTime(t, "2026-11-02T06:30:00Z")
	for _, want := range []JobState{"offline", JobReady, JobSkipped, JobFailed} {
		t.Run(string(want), func(t *testing.T) {
			now := first.Add(-time.Minute)
			schedule, svc, cfg := newScheduleFixture(t, &now, "")
			plan := SchedulePlan{Enabled: true, Cron: "30 1 * * *", Timezone: "America/New_York", RetentionDays: 7, Envelope: PlainGzip}
			mustBackup(t, schedule.Save(t.Context(), ScheduleUpdate{SchedulePlan: plan}))
			gen := armSchedule(t, schedule, first)
			if want != "offline" {
				now = first
				var finish func()
				if want == JobSkipped {
					var err error
					_, finish, err = svc.begin(t.Context())
					mustBackup(t, err)
				}
				if want == JobFailed {
					svc.archiveSpace = func(*os.Root, *os.Root, spaceNeed) error { return ErrInsufficientSpace }
				}
				schedule.fire(t.Context(), gen, first)
				if finish != nil {
					finish()
				}
				waitBackupJob(t, svc)
				svc.archiveSpace = checkSpace
			}
			reopened := NewSchedule(svc.store, cfg, NewJobs(svc, ""))
			reopened.now = func() time.Time { return now }
			if want != "offline" {
				// 即使同一时点被重复提交，重开的磁盘索引仍保留原结果。
				reopened.fire(t.Context(), gen, first)
			}
			now = first.Add(15 * time.Minute)
			armSchedule(t, reopened, next)
			now = second
			reopened.fire(t.Context(), gen, second)
			armSchedule(t, reopened, next)
			hist, err := reopened.jobs.History(t.Context())
			mustBackup(t, err)
			if want == "offline" && len(hist.Jobs) == 0 {
				return
			}
			if len(hist.Jobs) != 1 || hist.Jobs[0].State != want || !hist.Jobs[0].ScheduledFor.Equal(first) {
				t.Fatalf("重启或回拨后改写了原结果: %+v", hist.Jobs)
			}
		})
	}
}

func TestScheduleUsesAcceptedPasswordAndNextPlan(t *testing.T) {
	now := scheduleTime(t, "2026-12-01T00:00:00Z")
	due := now.Add(time.Minute)
	schedule, svc, cfg := newScheduleFixture(t, &now, "")
	plan := SchedulePlan{Enabled: true, Cron: "* * * * *", Timezone: "UTC", RetentionDays: 7, Envelope: AgeV1}
	first, second := "synthetic-first-encryption", "synthetic-second-encryption"
	mustBackup(t, schedule.Save(t.Context(), ScheduleUpdate{SchedulePlan: plan, Password: &first}))
	gen := armSchedule(t, schedule, due)
	before, err := cfg.Get(t.Context(), config.KeyBackupSchedule)
	mustBackup(t, err)
	if strings.Contains(before, first) {
		t.Fatal("业务库包含明文密码")
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	svc.SetCredentialCheck(func() func(context.Context, *sql.DB) (bool, error) {
		close(entered)
		<-resume
		return nil
	})
	now = due
	schedule.fire(t.Context(), gen, due)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("定时备份没有进入快照阶段")
	}
	plan.RetentionDays = 2
	mustBackup(t, schedule.Save(t.Context(), ScheduleUpdate{SchedulePlan: plan, Password: &second}))
	newGen := armSchedule(t, schedule, now.Add(time.Minute))
	if gen == newGen {
		t.Fatal("更改计划后代次未更新")
	}
	schedule.fire(t.Context(), newGen, now)
	release()
	waitBackupJob(t, svc)
	svc.SetCredentialCheck(nil)

	now = now.Add(time.Minute)
	schedule.fire(t.Context(), newGen, now)
	waitBackupJob(t, svc)
	history, err := schedule.jobs.History(t.Context())
	mustBackup(t, err)
	if len(history.Artifacts) != 2 || len(history.Jobs) != 2 {
		t.Fatalf("编辑前后应各发布一件产物: %+v", history)
	}
	for _, a := range history.Artifacts {
		password, days := second, 2
		if a.ScheduledFor.Equal(due) {
			password, days = first, 7
		}
		schedule.jobs.mu.Lock()
		record := schedule.jobs.records[a.ID]
		schedule.jobs.mu.Unlock()
		if record.Schedule.RetentionDays != days {
			t.Fatal("执行期间修改计划改变了已受理作业的保留期")
		}
		_, f, done, err := schedule.jobs.OpenDownload(t.Context(), a.ID)
		mustBackup(t, err)
		candidate, err := svc.ExtractArchive(t.Context(), f, password)
		mustBackup(t, done())
		mustBackup(t, err)
		mustBackup(t, candidate.Close())
	}
}

func TestScheduleRetentionWaitsForPublicationAndLease(t *testing.T) {
	for _, separate := range []bool{false, true} {
		name := "共享卷"
		if separate {
			name = "独立归档卷"
		}
		t.Run(name, func(t *testing.T) {
			var dir string
			if separate {
				dir = t.TempDir()
				mustBackup(t, os.Chmod(dir, 0o700))
			}
			now := scheduleTime(t, "2026-12-01T00:00:00Z")
			schedule, svc, _ := newScheduleFixture(t, &now, dir)
			plan := SchedulePlan{Enabled: true, Cron: "* * * * *", Timezone: "UTC", RetentionDays: 1, Envelope: PlainGzip}
			mustBackup(t, schedule.Save(t.Context(), ScheduleUpdate{SchedulePlan: plan}))
			fireNext := func() Job {
				t.Helper()
				gen := armSchedule(t, schedule, now.Add(time.Minute))
				now = now.Add(time.Minute)
				schedule.fire(t.Context(), gen, now)
				waitBackupJob(t, svc)
				status, err := schedule.Status(t.Context())
				mustBackup(t, err)
				if status.LastRun == nil || !status.LastRun.ScheduledFor.Equal(now) {
					t.Fatal("缺少当期持久状态")
				}
				return *status.LastRun
			}
			old := fireNext()
			if old.State != JobReady {
				t.Fatal(old)
			}
			ageScheduledArtifact(t, schedule.jobs, old.ID, 48*time.Hour)
			manual, err := schedule.jobs.Submit(JobRequest{Mode: Online, Envelope: PlainGzip})
			mustBackup(t, err)
			waitBackupJob(t, svc)
			svc.archiveSpace = func(business, archive *os.Root, need spaceNeed) error {
				b := volumeSpace{device: 1, available: 8 << 30}
				a := b
				if separate {
					a.device = 2
				}
				if strings.HasPrefix(filepath.Base(business.Name()), "backup-work-") && !strings.HasPrefix(filepath.Base(archive.Name()), "backup-work-") {
					a.available = businessReserve
					if separate {
						a.available = archiveReserve
					}
				}
				return checkVolumeSpace(b, &a, need)
			}
			if failed := fireNext(); failed.State != JobFailed || !strings.Contains(failed.Error, "可用空间不足") {
				t.Fatal(failed)
			}
			schedule.jobs.sweep(t.Context())
			a, f, release, err := schedule.jobs.OpenDownload(t.Context(), old.ID)
			mustBackup(t, err)
			svc.archiveSpace = checkSpace
			if success := fireNext(); success.State != JobReady {
				t.Fatal(success)
			}
			if err := schedule.jobs.Delete(t.Context(), old.ID); !errors.Is(err, ErrDownloadActive) {
				t.Fatalf("清理期间活动下载未保护: %v", err)
			}
			size, err := io.Copy(io.Discard, f)
			mustBackup(t, err)
			mustBackup(t, release())
			if size != a.Size {
				t.Fatal("历史下载未完整传输")
			}
			reopened := NewJobs(svc, dir)
			reopened.sweep(t.Context())
			job, err := reopened.Job(t.Context(), old.ID)
			mustBackup(t, err)
			if job.State != JobExpired {
				t.Fatal("重启后未完成延期清理", job)
			}
			mustBackup(t, reopened.Downloadable(t.Context(), manual.ID))
		})
	}
}

func ageScheduledArtifact(t *testing.T, jobs *Jobs, id string, age time.Duration) {
	t.Helper()
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	root, err := jobs.openIndex(t.Context())
	mustBackup(t, err)
	defer func() { mustBackup(t, root.Close()) }()
	r := jobs.records[id]
	r.Job.SnapshotAt = r.Job.SnapshotAt.Add(-age)
	r.Artifact.SnapshotAt = r.Job.SnapshotAt
	r.Artifact.FileName = artifactFilename(r.Job.SnapshotAt)
	mustBackup(t, writeJobRecord(root, r))
	jobs.records[id] = r
}

func TestScheduleTakeoverAndClear(t *testing.T) {
	now := scheduleTime(t, "2026-12-01T00:00:00Z")
	schedule, svc, cfg := newScheduleFixture(t, &now, "")
	ctx := t.Context()
	due := now.Add(time.Minute)
	plan := SchedulePlan{Enabled: true, Cron: "* * * * *", Timezone: "UTC", RetentionDays: 7, Envelope: PlainGzip}
	mustBackup(t, schedule.Save(ctx, ScheduleUpdate{SchedulePlan: plan}))
	gen := armSchedule(t, schedule, due)
	mustBackup(t, cfg.Set(ctx, store.KeyRecoveryTakeover, store.RecoveryPendingTakeover))
	armSchedule(t, schedule, time.Time{})
	now = due
	schedule.fire(ctx, gen, due)
	status, err := schedule.Status(ctx)
	mustBackup(t, err)
	if status.LastRun != nil || status.State != store.RecoveryPendingTakeover || !status.NextRunAt.IsZero() {
		t.Fatal("待接管状态运行了计划", status)
	}
	mustBackup(t, cfg.Set(ctx, store.KeyRecoveryTakeover, store.RecoveryActive))
	svc.store.NotifyTakeover()
	armSchedule(t, schedule, now.Add(time.Minute))
	now = now.Add(time.Minute)
	schedule.fire(ctx, gen, now)
	waitBackupJob(t, svc)
	status, err = schedule.Status(ctx)
	mustBackup(t, err)
	if status.LastRun == nil || status.LastRun.State != JobReady {
		t.Fatal("接管后未执行下一次计划", status)
	}
	id := status.LastRun.ID
	mustBackup(t, dataclear.NewService(svc.store, svc.dataDir, svc.log).ClearAll(ctx, dataclear.ConfirmWordReset))
	now = now.Add(time.Minute)
	schedule.fire(ctx, gen, now)
	armSchedule(t, schedule, time.Time{})
	status, err = schedule.Status(ctx)
	mustBackup(t, err)
	if status.Enabled || status.LastRun == nil || status.LastRun.ID != id {
		t.Fatal("清空后计划未停止或历史丢失", status)
	}
	mustBackup(t, schedule.jobs.Downloadable(ctx, id))
}
