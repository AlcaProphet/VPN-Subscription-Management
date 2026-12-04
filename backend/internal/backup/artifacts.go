package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	manualArtifactTTL = 24 * time.Hour
	maxJobRecord      = 4 << 10
	publishReserve    = 16 << 10
	recordVersion     = 1
)

var (
	ErrArtifactStorage = errors.New("私有备份目录或索引暂不可用，请查看服务日志")
	ErrArtifactMissing = errors.New("备份产物不存在、已过期或不可下载")
	ErrDownloadActive  = errors.New("备份正在下载，请在传输结束后重试")
	ErrJobMissing      = errors.New("备份任务不存在")
)

type Artifact struct {
	ID           string    `json:"id"`
	FileName     string    `json:"file_name"`
	Envelope     Envelope  `json:"envelope"`
	Size         int64     `json:"size"`
	SnapshotAt   time.Time `json:"snapshot_at"`
	PublishedAt  time.Time `json:"published_at"`
	ExpiresAt    time.Time `json:"expires_at,omitzero"`
	ScheduledFor time.Time `json:"scheduled_for,omitzero"`
}

type jobRecord struct {
	Version  int           `json:"version"`
	Job      Job           `json:"job"`
	Artifact *artifactFile `json:"artifact,omitempty"`
	Schedule *scheduleSlot `json:"schedule,omitempty"`
}

type artifactFile struct {
	Artifact
	Digest     string    `json:"sha256"`
	ModifiedAt time.Time `json:"modified_at"`
}

func artifactName(id string) string { return "backup-" + id + ".vpnbackup" }
func recordName(id string) string   { return "backup-" + id + ".json" }
func stageName(id string) string    { return "backup-work-" + id }

func artifactFilename(at time.Time) string {
	return "vpn-sub-" + at.UTC().Format("20060102T150405.000000000Z") + ".vpnbackup"
}

func validJobID(id string) bool {
	value, err := uuid.Parse(id)
	return err == nil && value.Version() == 4 && value.String() == id
}

func fileID(name, suffix string) (string, bool) {
	id, ok := strings.CutPrefix(name, "backup-")
	if !ok {
		return "", false
	}
	id, ok = strings.CutSuffix(id, suffix)
	return id, ok && validIndexID(id)
}

func validIndexID(id string) bool {
	value, err := uuid.Parse(id)
	return err == nil && (value.Version() == 4 || value.Version() == 5) && value.String() == id
}

func readJobRecord(root *os.Root, id string) (_ jobRecord, retErr error) {
	f, info, err := openRegularFile(root, recordName(id))
	if err != nil {
		return jobRecord{}, err
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	if info.Size() > maxJobRecord || info.Mode().Perm() != 0o600 || !ownedByProcess(info) {
		return jobRecord{}, errors.New("备份索引文件大小、权限或属主不匹配")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxJobRecord+1))
	if err != nil {
		return jobRecord{}, err
	}
	var record jobRecord
	if len(data) > maxJobRecord || json.Unmarshal(data, &record) != nil || !record.valid(id) {
		return jobRecord{}, errors.New("备份索引内容无效")
	}
	return record, nil
}

func (r jobRecord) valid(id string) bool {
	j := r.Job
	if r.Version != recordVersion || j.ID != id || j.CreatedAt.IsZero() ||
		(j.Mode != Online && j.Mode != Maintenance) || (j.Envelope != PlainGzip && j.Envelope != AgeV1) {
		return false
	}
	if r.Schedule == nil {
		if !validJobID(id) || !j.ScheduledFor.IsZero() || j.State == JobSkipped {
			return false
		}
	} else if j.Mode != Online || j.ScheduledFor.IsZero() || !r.Schedule.valid(id) {
		return false
	}
	switch j.State {
	case JobQueued, JobFailed, JobInterrupted, JobDeleted, JobExpired, JobSkipped:
		return r.Artifact == nil && j.ArtifactID == ""
	case JobReady:
		a := r.Artifact
		if a == nil || a.ID != id || j.ArtifactID != id || a.Envelope != j.Envelope ||
			a.SnapshotAt.IsZero() || !a.SnapshotAt.Equal(j.SnapshotAt) || a.PublishedAt.IsZero() || !a.PublishedAt.Equal(j.PublishedAt) ||
			!a.ExpiresAt.Equal(expiration(r)) || !a.ScheduledFor.Equal(j.ScheduledFor) || a.FileName != artifactFilename(a.SnapshotAt) ||
			a.Size <= 0 || a.Size > maxUploadBytes || a.ModifiedAt.IsZero() || len(a.Digest) != 2*sha256.Size {
			return false
		}
		_, err := hex.DecodeString(a.Digest)
		return err == nil
	default:
		return false
	}
}

func writeJobRecord(root *os.Root, record jobRecord) (retErr error) {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	name := recordName(record.Job.ID)
	temp := name + ".tmp"
	out, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, removeBackupFile(root, temp))
		}
	}()
	if err := finishArchiveFile(out, func() error {
		_, err := out.Write(data)
		return err
	}, func() error { return nil }); err != nil {
		return err
	}
	if err := root.Rename(temp, name); err != nil {
		return err
	}
	return syncBackupDirectory(root)
}

func removeBackupFile(root *os.Root, name string) error {
	if err := root.Remove(name); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func removeBackupStage(root *os.Root, id string) error {
	name := stageName(id)
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.Mode() != os.ModeDir|0o700 || !ownedByProcess(info):
		return errors.New("暂存目录权限或归属异常")
	default:
		return root.RemoveAll(name)
	}
}

func openPublishedFile(root *os.Root, a artifactFile) (*os.File, error) {
	f, info, err := openRegularFile(root, artifactName(a.ID))
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm() != 0o600 || !ownedByProcess(info) ||
		info.Size() != a.Size || !info.ModTime().Equal(a.ModifiedAt) {
		return nil, errors.Join(errors.New("备份产物大小、时间、权限或属主与索引不符"), f.Close())
	}
	return f, nil
}

func verifyPublishedFile(ctx context.Context, root *os.Root, a artifactFile) (retErr error) {
	f, err := openPublishedFile(root, a)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	hash := sha256.New()
	if err := copyExact(ctx, hash, f, a.Size, nil); err != nil {
		return err
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != a.Digest {
		return errors.New("备份产物摘要与索引不符")
	}
	return nil
}

// publish 先同步归档目录，再提交索引。索引提交失败时由调用方登记终态后清理。
func (j *Jobs) publish(ctx context.Context, root *os.Root, snap FixedSnapshot, work *workspace, digest string, id string) error {
	info, err := work.root.Lstat(archiveTempName)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := j.backup.archiveSpace(snap.work.root, root, spaceNeed{publishRecord: publishReserve}); err != nil {
		return err
	}
	name := artifactName(id)
	if _, err := root.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(errors.New("备份产物目标已存在或无法确认"), err)
	}
	if err := root.Rename(path.Join(work.name, archiveTempName), name); err != nil {
		return err
	}
	if err := errors.Join(syncBackupDirectory(root), syncBackupDirectory(work.root)); err != nil {
		return err
	}
	record := j.records[id]
	job := &record.Job
	at := j.now()
	job.State, job.ArtifactID, job.PublishedAt = JobReady, id, at
	record.Artifact = &artifactFile{
		Artifact: Artifact{ID: id, FileName: artifactFilename(snap.SnapshotAt), Size: info.Size(),
			Envelope: job.Envelope, SnapshotAt: snap.SnapshotAt, PublishedAt: at, ExpiresAt: expiration(record), ScheduledFor: job.ScheduledFor},
		Digest: digest, ModifiedAt: info.ModTime().UTC(),
	}
	if err := writeJobRecord(root, record); err != nil {
		return err
	}
	j.records[id] = record
	if record.Schedule != nil {
		j.expireScheduled(ctx, root)
	}
	return nil
}
