package backup

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type JobState string

const (
	JobQueued       JobState = "queued"
	JobDraining     JobState = "draining"
	JobSnapshotting JobState = "snapshotting"
	JobPackaging    JobState = "packaging"
	JobReady        JobState = "ready"
	JobFailed       JobState = "failed"
	JobSkipped      JobState = "skipped"
	JobInterrupted  JobState = "interrupted"
	JobUnavailable  JobState = "unavailable"
	JobDeleted      JobState = "deleted"
	JobExpired      JobState = "expired"
)

// buildVersion 由镜像构建写入诊断用的源码版本。
var buildVersion string

type Job struct {
	ID           string    `json:"id"`
	State        JobState  `json:"state"`
	Mode         Mode      `json:"mode"`
	Envelope     Envelope  `json:"envelope"`
	CreatedAt    time.Time `json:"created_at"`
	ScheduledFor time.Time `json:"scheduled_for,omitzero"`
	SnapshotAt   time.Time `json:"snapshot_at,omitzero"`
	ResumedAt    time.Time `json:"resumed_at,omitzero"`
	PublishedAt  time.Time `json:"published_at,omitzero"`
	ArtifactID   string    `json:"artifact_id,omitempty"`
	Error        string    `json:"error,omitempty"`
}

type JobRequest struct {
	Mode     Mode
	Envelope Envelope
	Password string
}

type History struct {
	Jobs            []Job
	Artifacts       []Artifact
	Diagnostic      string
	LastPublishedAt time.Time
}

// Jobs 保存备份任务和历史，所有状态文件均独立于业务库。
type Jobs struct {
	backup     *Service
	dir        string
	appVersion string
	now        func() time.Time

	mu        sync.Mutex
	indexRoot os.FileInfo
	records   map[string]jobRecord
	invalid   map[string]bool
	leases    map[string]int
	warning   bool
}

func NewJobs(service *Service, directory string) *Jobs {
	return &Jobs{backup: service, dir: directory, appVersion: backupBuildVersion(), leases: make(map[string]int),
		now: func() time.Time { return time.Now().UTC() }}
}

func backupBuildVersion() string {
	if buildVersion != "" {
		return buildVersion
	}
	version := "(devel)"
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Version != "" {
			version = info.Main.Version
		}
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
	}
	return version
}

// Submit 在返回前占用共享作业槽并持久登记。请求结束后由进程持有作业。
func (j *Jobs) Submit(req JobRequest) (Job, error) {
	if j.backup.mode != "prod" {
		return Job{}, ErrMode
	}
	if req.Mode != Online && req.Mode != Maintenance {
		return Job{}, ErrInvalidMode
	}
	if req.Envelope != PlainGzip && req.Envelope != AgeV1 {
		return Job{}, ErrArchiveInvalid
	}
	if req.Envelope == AgeV1 && req.Password == "" {
		return Job{}, ErrArchivePassword
	}
	ctx, finish, err := j.backup.begin(context.Background())
	if err != nil {
		return Job{}, err
	}
	root, job, err := j.accept(ctx, req)
	if err != nil {
		finish()
		return Job{}, err
	}
	go j.run(ctx, finish, root, job, req.Password, nil)
	return job, nil
}

func (j *Jobs) accept(ctx context.Context, req JobRequest) (*os.Root, Job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	root, err := j.openIndex(ctx)
	if err != nil {
		return nil, Job{}, err
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, Job{}, errors.Join(ErrArtifactStorage, err, root.Close())
	}
	if err := j.checkPublishSpace(root); err != nil {
		return nil, Job{}, errors.Join(err, root.Close())
	}
	job := Job{ID: id.String(), State: JobQueued, Mode: req.Mode, Envelope: req.Envelope, CreatedAt: j.now()}
	record := jobRecord{Version: recordVersion, Job: job}
	if err := writeJobRecord(root, record); err != nil {
		j.warn("无法写入备份索引", job.ID, err)
		return nil, Job{}, errors.Join(ErrArtifactStorage, err, root.Close())
	}
	j.records[job.ID] = record
	return root, job, nil
}

func (j *Jobs) checkPublishSpace(root *os.Root) error {
	business, err := os.OpenRoot(j.backup.dataDir)
	if err != nil {
		return errors.Join(ErrArtifactStorage, err)
	}
	return errors.Join(j.backup.archiveSpace(business, root, spaceNeed{publishRecord: publishReserve}), business.Close())
}

func (j *Jobs) run(ctx context.Context, finish func(), root *os.Root, job Job, password string, checkSnapshot func(context.Context, *sql.DB) error) {
	defer finish()
	defer func() {
		if err := root.Close(); err != nil {
			j.backup.log.Warn("关闭私有备份目录失败", "err", err)
		}
	}()
	j.progress(job.ID, JobDraining, FixedSnapshot{})
	err := j.backup.runSnapshot(ctx, job.Mode, stageName(job.ID), func() {
		j.progress(job.ID, JobSnapshotting, FixedSnapshot{})
	}, checkSnapshot, func(ctx context.Context, snap FixedSnapshot) (retErr error) {
		j.progress(job.ID, JobPackaging, snap)
		work, err := createWorkspace(root, stageName(job.ID))
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, work.remove()) }()
		_, digest, err := j.backup.writeArchive(ctx, snap, work, j.appVersion, job.Envelope, password, publishReserve)
		if err != nil {
			return err
		}
		return j.publish(ctx, root, snap, work, digest, job.ID)
	})
	if err != nil {
		j.fail(root, job.ID, err)
	}
}

func (j *Jobs) progress(id string, state JobState, snap FixedSnapshot) {
	j.mu.Lock()
	defer j.mu.Unlock()
	record := j.records[id]
	record.Job.State, record.Job.SnapshotAt, record.Job.ResumedAt = state, snap.SnapshotAt, snap.ResumedAt
	j.records[id] = record
}

func (j *Jobs) fail(root *os.Root, id string, cause error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	record := j.records[id]
	if record.Job.State == JobReady {
		j.backup.log.Warn("已发布备份的暂存清理失败", "job_id", id, "err", cause)
		return
	}
	record.Job.State, record.Job.Error = JobFailed, PublicError(cause)
	if errors.Is(cause, context.Canceled) {
		record.Job.State, record.Job.Error = JobInterrupted, "备份任务已中断"
	}
	if !record.Job.ScheduledFor.IsZero() && errors.Is(cause, ErrBusy) {
		record.Job.State = JobSkipped
		j.backup.log.Info("作业槽已占用，跳过本期定时备份", "job_id", id)
	} else {
		j.backup.log.Warn("备份作业或暂存清理失败", "job_id", id, "err", cause)
	}
	j.records[id] = record
	if err := writeJobRecord(root, record); err != nil {
		j.warn("持久登记备份失败终态未完成", id, err)
		return
	}
	if err := discardArtifact(root, id); err != nil {
		j.warn("清理未发布备份失败", id, err)
	}
}

// Maintain 在后台启动扫描并定期重试过期产物及未完成清理。
func (j *Jobs) Maintain(ctx context.Context) {
	if j.backup.mode != "prod" {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		j.sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (j *Jobs) sweep(ctx context.Context) {
	j.mu.Lock()
	defer j.mu.Unlock()
	root, err := j.openIndex(ctx)
	if err != nil {
		if ctx.Err() == nil {
			j.warn("扫描备份目录失败", "", err)
		}
		return
	}
	j.expireScheduled(ctx, root)
	for id, record := range j.records {
		if ctx.Err() != nil {
			break
		}
		if j.leases[id] != 0 {
			continue
		}
		switch record.Job.State {
		case JobReady:
			if manualExpired(record, j.now()) {
				if err := j.remove(root, record, JobExpired); err != nil {
					j.warn("清理过期备份失败", id, err)
				}
			}
		case JobFailed, JobInterrupted, JobExpired, JobDeleted:
			if err := j.retryDiscard(root, record); err != nil {
				j.warn("重试备份清理失败", id, err)
			}
		}
	}
	if err := root.Close(); err != nil {
		j.warn("关闭备份目录失败", "", err)
	}
}

func (j *Jobs) warn(message, id string, err error) {
	j.warning = true
	j.backup.log.Warn(message, "job_id", id, "err", err)
}

// openIndex 在持有 mu 时复核备份根。启动只从完整、互证的记录恢复可下载状态。
func (j *Jobs) openIndex(ctx context.Context) (*os.Root, error) {
	root, err := openArchiveDirectory(j.backup.dataDir, j.dir)
	if err != nil {
		return nil, errors.Join(ErrArtifactStorage, err)
	}
	info, err := root.Stat(".")
	if err != nil {
		return nil, errors.Join(ErrArtifactStorage, err, root.Close())
	}
	if j.indexRoot != nil {
		if !os.SameFile(j.indexRoot, info) {
			return nil, errors.Join(ErrArtifactStorage, errors.New("运行期间备份目录已被替换"), root.Close())
		}
		return root, nil
	}
	if err := j.loadIndex(ctx, root); err != nil {
		return nil, errors.Join(ErrArtifactStorage, err, root.Close())
	}
	j.indexRoot = info
	return root, nil
}

func (j *Jobs) loadIndex(ctx context.Context, root *os.Root) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	if err := syncBackupDirectory(root); err != nil {
		return err
	}
	j.records, j.invalid = make(map[string]jobRecord), make(map[string]bool)
	j.warning = false
	probe, err := newWorkspace(root)
	if err != nil {
		j.warn("私有备份目录不可写", "", err)
	} else if err := probe.remove(); err != nil {
		j.warn("清理备份目录写入探测失败", "", err)
	}
	for _, entry := range entries {
		if id, ok := fileID(entry.Name(), ".json.tmp"); ok {
			if err := removeBackupFile(root, entry.Name()); err != nil {
				j.warn("清理暂存备份索引失败", id, err)
			}
		}
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, ok := fileID(entry.Name(), ".json")
		if !ok {
			continue
		}
		record, err := readJobRecord(root, id)
		if err != nil {
			j.warn("备份索引无效", id, err)
			continue
		}
		if record.Job.State == JobQueued {
			record.Job.State, record.Job.Error = JobInterrupted, "服务重启，备份任务已中断"
		}
		j.records[id] = record
		if record.Job.State == JobReady && !manualExpired(record, j.now()) {
			if err := verifyPublishedFile(ctx, root, *record.Artifact); err != nil {
				j.invalid[id] = true
				j.warn("备份产物复核失败", id, err)
			}
		}
	}
	for _, entry := range entries {
		if id, ok := fileID(entry.Name(), ".vpnbackup"); ok && j.records[id].Job.ID == "" {
			j.warn("备份产物缺少可验证索引", id, ErrArtifactMissing)
		}
	}
	j.cleanStages(root)
	return ctx.Err()
}

func (j *Jobs) cleanStages(archive *os.Root) {
	clean := func(root *os.Root) {
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			j.warn("读取备份暂存目录失败", "", err)
			return
		}
		for _, entry := range entries {
			id, prefixed := strings.CutPrefix(entry.Name(), "backup-work-")
			if !prefixed || j.records[id].Job.ID == "" {
				continue
			}
			if err := removeBackupStage(root, id); err != nil {
				j.warn("清理中断的备份暂存目录失败", id, err)
			}
		}
	}
	clean(archive)
	business, err := openWorkDirectory(j.backup.dataDir)
	if err != nil {
		j.warn("打开业务卷备份暂存目录失败", "", err)
		return
	}
	clean(business)
	if err := business.Close(); err != nil {
		j.warn("关闭业务卷备份暂存目录失败", "", err)
	}
}

func discardArtifact(root *os.Root, id string) error {
	name := artifactName(id)
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.Mode() != 0o600 || !ownedByProcess(info) || !singleLink(info):
		return errors.New("备份文件归属异常")
	default:
		if err := root.Remove(name); err != nil {
			return err
		}
		return syncBackupDirectory(root)
	}
}

func (j *Jobs) retryDiscard(root *os.Root, record jobRecord) error {
	id := record.Job.ID
	saved, err := readJobRecord(root, id)
	if err != nil {
		return err
	}
	if saved.Job.State != record.Job.State {
		if err := writeJobRecord(root, record); err != nil {
			return err
		}
	} else if _, err := root.Lstat(artifactName(id)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	// 确保持久终态先于清理，即使上次写索引在改名后同步失败。
	if err := syncBackupDirectory(root); err != nil {
		return err
	}
	return discardArtifact(root, id)
}

func (j *Jobs) view(root *os.Root, record jobRecord) (Job, *Artifact) {
	job := record.Job
	if job.State != JobReady {
		return job, nil
	}
	a := *record.Artifact
	if manualExpired(record, j.now()) {
		job.State, job.ArtifactID = JobExpired, ""
		return job, nil
	}
	if !j.invalid[job.ID] {
		// 每次使用前复核磁盘索引，避免把受损记录或已变动文件列为可下载。
		saved, err := readJobRecord(root, job.ID)
		if err == nil && saved.Artifact != nil && *saved.Artifact == a {
			f, err := openPublishedFile(root, a)
			if err == nil {
				if err := f.Close(); err == nil {
					return job, &a.Artifact
				}
			}
		}
		j.invalid[job.ID] = true
		j.warn("备份产物与索引不一致", job.ID, ErrArtifactMissing)
	}
	job.State, job.ArtifactID, job.Error = JobUnavailable, "", ErrArtifactMissing.Error()
	return job, nil
}

func (j *Jobs) History(ctx context.Context) (_ History, retErr error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	root, err := j.openIndex(ctx)
	if err != nil {
		return History{}, err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	h := History{Jobs: make([]Job, 0, len(j.records)), Artifacts: []Artifact{}}
	for _, r := range j.records {
		job, a := j.view(root, r)
		h.Jobs = append(h.Jobs, job)
		if a != nil {
			h.Artifacts = append(h.Artifacts, *a)
		}
		if !j.invalid[r.Job.ID] && r.Job.PublishedAt.After(h.LastPublishedAt) {
			h.LastPublishedAt = r.Job.PublishedAt
		}
	}
	if j.warning {
		h.Diagnostic = "部分备份索引或暂存文件需要检查，请查看服务日志"
	}
	slices.SortFunc(h.Jobs, func(a, b Job) int {
		if cmp := b.CreatedAt.Compare(a.CreatedAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ID, b.ID)
	})
	slices.SortFunc(h.Artifacts, func(a, b Artifact) int { return b.SnapshotAt.Compare(a.SnapshotAt) })
	return h, nil
}

func (j *Jobs) Job(ctx context.Context, id string) (_ Job, retErr error) {
	if !validIndexID(id) {
		return Job{}, ErrJobMissing
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	root, err := j.openIndex(ctx)
	if err != nil {
		return Job{}, err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	r, ok := j.records[id]
	if !ok {
		return Job{}, ErrJobMissing
	}
	job, _ := j.view(root, r)
	return job, nil
}

func (j *Jobs) remove(root *os.Root, record jobRecord, state JobState) error {
	record.Job.State, record.Job.ArtifactID, record.Artifact = state, "", nil
	if err := writeJobRecord(root, record); err != nil {
		return err
	}
	j.records[record.Job.ID] = record
	return discardArtifact(root, record.Job.ID)
}

func (j *Jobs) Delete(ctx context.Context, id string) (retErr error) {
	if !validIndexID(id) {
		return ErrArtifactMissing
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	root, err := j.openIndex(ctx)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	if j.leases[id] != 0 {
		return ErrDownloadActive
	}
	record := j.records[id]
	switch record.Job.State {
	case JobReady:
		err = j.remove(root, record, JobDeleted)
	case JobDeleted, JobExpired:
		err = j.retryDiscard(root, record)
	default:
		return ErrArtifactMissing
	}
	if err != nil {
		j.warn("删除备份产物失败", id, err)
		return errors.Join(ErrArtifactStorage, err)
	}
	return nil
}

// OpenDownload 在同一锁内验证索引、打开文件和登记读租约。
func (j *Jobs) OpenDownload(ctx context.Context, id string) (Artifact, *os.File, func() error, error) {
	if !validIndexID(id) {
		return Artifact{}, nil, nil, ErrArtifactMissing
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	root, err := j.openIndex(ctx)
	if err != nil {
		return Artifact{}, nil, nil, err
	}
	record := j.records[id]
	_, a := j.view(root, record)
	if a == nil {
		return Artifact{}, nil, nil, errors.Join(ErrArtifactMissing, root.Close())
	}
	f, err := openPublishedFile(root, *record.Artifact)
	if err := errors.Join(err, root.Close()); err != nil {
		if f != nil {
			err = errors.Join(err, f.Close())
		}
		return Artifact{}, nil, nil, errors.Join(ErrArtifactMissing, err)
	}
	j.leases[id]++
	return *a, f, sync.OnceValue(func() error {
		err := f.Close()
		j.mu.Lock()
		defer j.mu.Unlock()
		j.leases[id]--
		if j.leases[id] == 0 {
			delete(j.leases, id)
		}
		return err
	}), nil
}

func (j *Jobs) Downloadable(ctx context.Context, id string) error {
	job, err := j.Job(ctx, id)
	if errors.Is(err, ErrJobMissing) || (err == nil && job.State != JobReady) {
		return ErrArtifactMissing
	}
	return err
}
