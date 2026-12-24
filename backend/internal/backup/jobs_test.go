package backup

import (
	"bytes"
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

	"vpn-sub/internal/dataclear"

	"github.com/google/uuid"
)

func waitBackupJob(t *testing.T, svc *Service) {
	t.Helper()
	svc.mu.Lock()
	done := svc.done
	svc.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("等待备份作业超时")
	}
}

func TestJobKeepsSnapshotSlotAndPublishesAfterSync(t *testing.T) {
	_, svc, dir := newTestBackup(t)
	jobs := NewJobs(svc, "")
	started, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	svc.SetCredentialCheck(func() func(context.Context, *sql.DB) (bool, error) {
		return func(ctx context.Context, _ *sql.DB) (bool, error) {
			close(started)
			select {
			case <-resume:
				return false, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
	})
	req := JobRequest{Mode: Maintenance, Envelope: AgeV1, Password: archiveTestPassword}
	accepted, err := jobs.Submit(req)
	mustBackup(t, err)
	if accepted.State != JobQueued {
		t.Fatal(accepted)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("快照未进入固定阶段")
	}
	if _, err := jobs.Submit(req); !errors.Is(err, ErrBusy) {
		t.Fatalf("重复提交未被拦截: %v", err)
	}
	current, err := jobs.Job(t.Context(), accepted.ID)
	mustBackup(t, err)
	if current.State != JobSnapshotting || !current.SnapshotAt.IsZero() {
		t.Fatal(current)
	}
	release()
	waitBackupJob(t, svc)
	reopened := NewJobs(svc, "")
	h, err := reopened.History(t.Context())
	mustBackup(t, err)
	if len(h.Artifacts) != 1 || len(h.Jobs) != 1 || h.Jobs[0].ID != accepted.ID || h.Jobs[0].State != JobReady ||
		h.Jobs[0].ResumedAt.Before(h.Jobs[0].SnapshotAt) || h.Diagnostic != "" {
		t.Fatalf("发布结果异常: %+v", h)
	}
	a, f, done, err := reopened.OpenDownload(t.Context(), accepted.ID)
	mustBackup(t, err)
	defer func() { mustBackup(t, done()) }()
	if a.Envelope != AgeV1 || a.FileName != artifactFilename(h.Jobs[0].SnapshotAt) || a.Size <= 0 {
		t.Fatal(a)
	}
	archive, err := io.ReadAll(f)
	mustBackup(t, err)
	if int64(len(archive)) != a.Size || !bytes.HasPrefix(archive, []byte(ageIntro)) {
		t.Fatal("索引与实际封装不一致")
	}
	candidate, err := svc.ExtractArchive(t.Context(), bytes.NewReader(archive), archiveTestPassword)
	mustBackup(t, err)
	mustBackup(t, candidate.Close())
	persisted, err := os.ReadFile(filepath.Join(dir, archiveDirectory, recordName(a.ID)))
	mustBackup(t, err)
	if bytes.Contains(persisted, []byte(archiveTestPassword)) {
		t.Fatal("备份密码进入索引")
	}
}

func TestJobRestartReconcilesOwnedResidueAndRejectsInvalidIndex(t *testing.T) {
	_, svc, dir := newTestBackup(t)
	jobs := NewJobs(svc, "")
	req := JobRequest{Mode: Online, Envelope: PlainGzip}
	makeReady := func() string {
		job, err := jobs.Submit(req)
		mustBackup(t, err)
		waitBackupJob(t, svc)
		return job.ID
	}
	good, corruptFile, corruptIndex := makeReady(), makeReady(), makeReady()
	root, err := openArchiveDirectory(dir, "")
	mustBackup(t, err)
	defer func() { mustBackup(t, root.Close()) }()
	id := uuid.NewString()
	mustBackup(t, writeJobRecord(root, jobRecord{Version: recordVersion,
		Job: Job{ID: id, State: JobQueued, Mode: Online, Envelope: PlainGzip, CreatedAt: time.Now().UTC()}}))
	business, err := openWorkDirectory(dir)
	mustBackup(t, err)
	defer func() { mustBackup(t, business.Close()) }()
	mustBackup(t, business.Mkdir(stageName(id), 0o700))
	mustBackup(t, root.Mkdir(stageName(id), 0o700))
	unrelated, err := newWorkspace(business)
	mustBackup(t, err)
	defer func() { mustBackup(t, unrelated.remove()) }()
	mustBackup(t, root.WriteFile(artifactName(id), []byte("已改名但索引未提交"), 0o600))
	mustBackup(t, root.WriteFile(recordName(id)+".tmp", []byte("{"), 0o600))
	mustBackup(t, root.WriteFile(recordName(corruptIndex), []byte("{"), 0o600))
	data, err := root.ReadFile(artifactName(corruptFile))
	mustBackup(t, err)
	info, err := root.Stat(artifactName(corruptFile))
	mustBackup(t, err)
	data[len(data)-1] ^= 1
	mustBackup(t, root.WriteFile(artifactName(corruptFile), data, 0o600))
	mustBackup(t, os.Chtimes(filepath.Join(root.Name(), artifactName(corruptFile)), info.ModTime(), info.ModTime()))
	bad, err := root.Stat(artifactName(corruptFile))
	mustBackup(t, err)
	if !bad.ModTime().Equal(info.ModTime()) {
		t.Fatal("测试必须在不改变大小和修改时间的情况下验证摘要")
	}

	restart := NewJobs(svc, "")
	restart.sweep(t.Context())
	h, err := restart.History(t.Context())
	mustBackup(t, err)
	if len(h.Artifacts) != 1 || h.Artifacts[0].ID != good || h.Diagnostic == "" {
		t.Fatalf("重启后发布列表异常: %+v", h)
	}
	job, err := restart.Job(t.Context(), id)
	mustBackup(t, err)
	record, err := readJobRecord(root, id)
	mustBackup(t, err)
	if job.State != JobInterrupted || record.Job.State != JobInterrupted {
		t.Fatalf("中断终态未持久化: %+v / %+v", job, record)
	}
	if job, err := restart.Job(t.Context(), corruptFile); err != nil || job.State != JobUnavailable {
		t.Fatalf("文件篡改仍可用: %+v / %v", job, err)
	}
	for _, name := range []string{artifactName(id), stageName(id), recordName(id) + ".tmp"} {
		if _, err := root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("中断残留未清理 %s: %v", name, err)
		}
	}
	if _, err := business.Lstat(stageName(id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("业务卷备份暂存未清理: %v", err)
	}
	_, err = business.Lstat(unrelated.name)
	mustBackup(t, err)
}

func TestJobDeletionAndExpiryRespectDownloadLease(t *testing.T) {
	_, svc, dir := newTestBackup(t)
	jobs := NewJobs(svc, "")
	makeReady := func() string {
		job, err := jobs.Submit(JobRequest{Mode: Online, Envelope: PlainGzip})
		mustBackup(t, err)
		waitBackupJob(t, svc)
		return job.ID
	}
	id, deleteID := makeReady(), makeReady()
	a, f, release, err := jobs.OpenDownload(t.Context(), id)
	mustBackup(t, err)
	at := a.ExpiresAt
	jobs.now = func() time.Time { return at }
	jobs.sweep(t.Context())
	if err := jobs.Delete(t.Context(), id); !errors.Is(err, ErrDownloadActive) {
		t.Fatalf("读租约未阻止删除: %v", err)
	}
	if _, _, _, err := jobs.OpenDownload(t.Context(), id); !errors.Is(err, ErrArtifactMissing) {
		t.Fatalf("过期后仍接纳新下载: %v", err)
	}
	n, err := io.Copy(io.Discard, f)
	mustBackup(t, err)
	if n != a.Size {
		t.Fatal("TTL 清理中断了在途下载")
	}
	mustBackup(t, release())
	jobs.sweep(t.Context())
	if _, err := os.Stat(filepath.Join(dir, archiveDirectory, artifactName(id))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("租约结束后未清理过期文件: %v", err)
	}

	name := filepath.Join(dir, archiveDirectory, artifactName(deleteID))
	mustBackup(t, os.Rename(name, name+".held"))
	mustBackup(t, os.Mkdir(name, 0o700))
	if err := jobs.Delete(t.Context(), deleteID); !errors.Is(err, ErrArtifactStorage) {
		t.Fatalf("删除失败未报告: %v", err)
	}
	restart := NewJobs(svc, "")
	job, err := restart.Job(t.Context(), deleteID)
	mustBackup(t, err)
	if job.State != JobDeleted {
		t.Fatal("删除意图未持久保存", job)
	}
	mustBackup(t, os.Remove(name))
	mustBackup(t, os.Rename(name+".held", name))
	restart.sweep(t.Context())
	mustBackup(t, restart.Delete(t.Context(), deleteID))
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("替换回同一文件后未完成清理: %v", err)
	}
}

func TestJobRechecksPublishReserveWithoutTouchingEarlierArtifact(t *testing.T) {
	for _, separate := range []bool{false, true} {
		label := "业务及归档共享"
		if separate {
			label = "归档"
		}
		t.Run(label, func(t *testing.T) {
			_, svc, dir := newTestBackup(t)
			jobs := NewJobs(svc, "")
			req := JobRequest{Mode: Online, Envelope: PlainGzip}
			old, err := jobs.Submit(req)
			mustBackup(t, err)
			waitBackupJob(t, svc)
			index := filepath.Join(dir, archiveDirectory, recordName(old.ID))
			before, err := os.ReadFile(index)
			mustBackup(t, err)
			svc.archiveSpace = func(business, archive *os.Root, need spaceNeed) error {
				b := volumeSpace{device: 1, available: 8 << 30}
				a := b
				if separate {
					a.device = 2
				}
				if strings.HasPrefix(filepath.Base(business.Name()), "backup-work-") &&
					filepath.Base(archive.Name()) == archiveDirectory {
					a.available = businessReserve
					if separate {
						a.available = archiveReserve
					}
				}
				return checkVolumeSpace(b, &a, need)
			}
			failed, err := jobs.Submit(req)
			mustBackup(t, err)
			waitBackupJob(t, svc)
			h, err := jobs.History(t.Context())
			mustBackup(t, err)
			if len(h.Artifacts) != 1 || h.Artifacts[0].ID != old.ID || h.LastPublishedAt.IsZero() {
				t.Fatalf("旧成功产物未保留: %+v", h)
			}
			job, err := jobs.Job(t.Context(), failed.ID)
			mustBackup(t, err)
			if job.State != JobFailed || !strings.Contains(job.Error, label+"卷可用空间不足") || job.ResumedAt.IsZero() {
				t.Fatal(job)
			}
			after, err := os.ReadFile(index)
			mustBackup(t, err)
			if !bytes.Equal(before, after) {
				t.Fatal("旧索引发生变化")
			}
			if _, err := os.Stat(filepath.Join(dir, archiveDirectory, artifactName(failed.ID))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("发布空间不足仍创建了最终产物: %v", err)
			}
		})
	}
}

func TestClearAllDuringPrivateArchiveAndDownload(t *testing.T) {
	st, svc, dir := newTestBackup(t)
	ctx := t.Context()
	jobs := NewJobs(svc, "")
	job, err := jobs.Submit(JobRequest{Mode: Online, Envelope: PlainGzip})
	mustBackup(t, err)
	waitBackupJob(t, svc)
	artifact, file, release, err := jobs.OpenDownload(ctx, job.ID)
	mustBackup(t, err)
	defer func() { mustBackup(t, release()) }()

	var temporary string
	mustBackup(t, svc.WithArchive(ctx, Online, "", "test", PlainGzip, "",
		func(ctx context.Context, _ Manifest, name string) error {
			temporary = name
			if err := dataclear.NewService(st, dir, svc.log).ClearAll(ctx, dataclear.ConfirmWordReset); err != nil {
				return err
			}
			_, err := os.Stat(name)
			return err
		}))
	if _, err := os.Stat(temporary); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("归档回调退出后仍有临时文件: %v", err)
	}
	if size, err := io.Copy(io.Discard, file); err != nil || size != artifact.Size {
		t.Fatalf("清空中断了已有下载: %d / %d，%v", size, artifact.Size, err)
	}
}
