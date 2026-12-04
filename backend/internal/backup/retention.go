package backup

import (
	"context"
	"os"
	"time"
)

func expiration(record jobRecord) time.Time {
	if record.Schedule != nil {
		return time.Time{}
	}
	return record.Job.PublishedAt.Add(manualArtifactTTL)
}

func manualExpired(record jobRecord, at time.Time) bool {
	return record.Schedule == nil && !at.Before(record.Artifact.ExpiresAt)
}

// expireScheduled 只使用已成功发布并持久登记的快照作为保留期基准。
// 重启和下载释放后可重试同一清理，时钟前进或新作业失败不会扩大清理范围。
func (j *Jobs) expireScheduled(ctx context.Context, root *os.Root) {
	var cutoff time.Time
	for id, record := range j.records {
		if record.Schedule == nil || record.Job.PublishedAt.IsZero() || j.invalid[id] {
			continue
		}
		at := record.Job.SnapshotAt.Add(-time.Duration(record.Schedule.RetentionDays) * 24 * time.Hour)
		if at.After(cutoff) {
			cutoff = at
		}
	}
	if cutoff.IsZero() {
		return
	}
	for id, record := range j.records {
		if ctx.Err() != nil {
			return
		}
		if record.Schedule != nil && record.Job.State == JobReady && !record.Job.SnapshotAt.After(cutoff) && j.leases[id] == 0 {
			if err := j.remove(root, record, JobExpired); err != nil {
				j.warn("清理过期定时备份失败", id, err)
			}
		}
	}
}
