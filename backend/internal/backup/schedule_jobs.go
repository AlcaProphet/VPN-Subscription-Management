package backup

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/google/uuid"
)

const localMinuteFormat = "2006-01-02T15:04"

type scheduleSlot struct {
	Generation    string `json:"generation"`
	Timezone      string `json:"timezone"`
	LocalMinute   string `json:"local_minute"`
	RetentionDays int    `json:"retention_days"`
}

func (s scheduleSlot) id() string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("vpn-sub/backup-schedule\x00"+s.Generation+"\x00"+s.Timezone+"\x00"+s.LocalMinute)).String()
}

func (s scheduleSlot) valid(id string) bool {
	_, err := time.Parse(localMinuteFormat, s.LocalMinute)
	return err == nil && validJobID(s.Generation) && s.Timezone != "" && len(s.Timezone) <= 128 && validRetention(s.RetentionDays) && s.id() == id
}

// claimScheduled 在争抢作业槽前写入索引，失败或占用也消耗本期时点。
func (j *Jobs) claimScheduled(ctx context.Context, slot scheduleSlot, at time.Time, envelope Envelope) (*os.Root, Job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	root, err := j.openIndex(ctx)
	if err != nil {
		return nil, Job{}, err
	}
	id := slot.id()
	if _, err := root.Lstat(recordName(id)); !errors.Is(err, fs.ErrNotExist) {
		// 即使同一时点的索引已损坏，仍须保留占领并报告原诊断。
		return nil, Job{}, errors.Join(err, root.Close())
	}
	job := Job{ID: id, State: JobQueued, Mode: Online, Envelope: envelope, CreatedAt: j.now(), ScheduledFor: at.UTC()}
	record := jobRecord{Version: recordVersion, Job: job, Schedule: &slot}
	if err := writeJobRecord(root, record); err != nil {
		j.warn("无法持久登记定时备份时点", id, err)
		return nil, Job{}, errors.Join(ErrArtifactStorage, err, root.Close())
	}
	j.records[id] = record
	return root, job, nil
}

func (j *Jobs) submitScheduled(ctx context.Context, slot scheduleSlot, at time.Time, req JobRequest, checkSnapshot func(context.Context, *sql.DB) error, preflightErr error) error {
	root, job, err := j.claimScheduled(ctx, slot, at, req.Envelope)
	if err != nil || root == nil {
		return err
	}
	if preflightErr == nil {
		var finish func()
		ctx, finish, preflightErr = j.backup.begin(ctx)
		if preflightErr == nil {
			preflightErr = j.checkPublishSpace(root)
			if preflightErr == nil {
				go j.run(ctx, finish, root, job, req.Password, checkSnapshot)
				return nil
			}
			finish()
		}
	}
	j.fail(root, job.ID, preflightErr)
	if err := root.Close(); err != nil {
		j.backup.log.Warn("关闭私有备份目录失败", "err", err)
	}
	return nil
}

func (j *Jobs) lastScheduled(ctx context.Context) (*Job, string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	root, err := j.openIndex(ctx)
	if err != nil {
		return nil, ErrArtifactStorage.Error()
	}
	var latest jobRecord
	for _, record := range j.records {
		if record.Schedule != nil && record.Job.ScheduledFor.After(latest.Job.ScheduledFor) {
			latest = record
		}
	}
	var last *Job
	if latest.Schedule != nil {
		job, _ := j.view(root, latest)
		if job.State == JobExpired || job.State == JobDeleted {
			job.State = JobReady // 执行结果保留成功，产物已独立回收。
		}
		last = &job
	}
	if err := root.Close(); err != nil {
		j.warn("关闭私有备份目录失败", "", err)
	}
	if j.warning {
		return last, "部分备份索引或暂存文件需要检查，请查看服务日志"
	}
	return last, ""
}
