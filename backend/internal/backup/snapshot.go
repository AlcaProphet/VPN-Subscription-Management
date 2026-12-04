package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

type Mode string

const (
	Online      Mode = "online"
	Maintenance Mode = "maintenance"
)

var (
	ErrBusy          = errors.New("已有备份任务运行中")
	ErrStopped       = errors.New("备份服务正在停止")
	ErrDrainTimeout  = errors.New("等待在途操作结束超时，请稍后重试")
	ErrFixTimeout    = errors.New("固定备份快照超时，请稍后重试")
	ErrDatabaseLimit = errors.New("SQLite 文件超过 1 GiB 备份上限")
	ErrExpandedLimit = errors.New("固定内容超过 2 GiB 备份上限")
	ErrMode          = errors.New("整站备份仅支持 Production")
	ErrRotation      = errors.New("V.PS 凭据续期结果待确认，请重新绑定账号后重试")
	ErrInvalidMode   = errors.New("备份快照模式无效")
)

// Service 持有一份站点快照作业槽，并为后续归档保留固定副本。
type Service struct {
	store   *store.Store
	dataDir string
	mode    string
	log     *slog.Logger

	mu     sync.Mutex
	active context.CancelFunc
	done   chan struct{}
	closed bool

	drainLimit             time.Duration
	fixLimit               time.Duration
	captureCredentialCheck func() func(context.Context, *sql.DB) (bool, error)
	archiveSpace           func(*os.Root, *os.Root, spaceNeed) error
	scrypt                 chan struct{}
}

func NewService(st *store.Store, dataDir, mode string, lg *slog.Logger) *Service {
	return &Service{store: st, dataDir: dataDir, mode: mode, log: lg,
		drainLimit: drainTimeout, fixLimit: snapshotTimeout, archiveSpace: checkSpace, scrypt: make(chan struct{}, 1)}
}

// SetCredentialCheck 在装配期注入 V.PS 轮换结果检查。
func (s *Service) SetCredentialCheck(capture func() func(context.Context, *sql.DB) (bool, error)) {
	s.captureCredentialCheck = capture
}

// FixedSnapshot 的工作区仅在消费回调期间有效。
type FixedSnapshot struct {
	SnapshotAt     time.Time
	ResumedAt      time.Time
	SchemaVersion  int
	DatabaseBytes  int64
	ExcludedPublic int
	work           *workspace
	files          inspectedFiles
	managed        ManagedFiles
}

// WithSnapshot 是手动和定时任务共用的固定入口。归档回调开始前即恢复业务。
func (s *Service) WithSnapshot(ctx context.Context, mode Mode, consume func(context.Context, FixedSnapshot) error) error {
	if s.mode != "prod" {
		return ErrMode
	}
	return s.withSnapshot(ctx, mode, consume)
}

func (s *Service) withSnapshot(ctx context.Context, mode Mode, consume func(context.Context, FixedSnapshot) error) (retErr error) {
	if mode != Online && mode != Maintenance {
		return ErrInvalidMode
	}
	ctx, finish, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer finish()
	return s.runSnapshot(ctx, mode, "", func() {}, nil, consume)
}

func (s *Service) runSnapshot(ctx context.Context, mode Mode, workName string, snapshotting func(), checkSnapshot func(context.Context, *sql.DB) error, consume func(context.Context, FixedSnapshot) error) (retErr error) {
	root, err := openWorkDirectory(s.dataDir)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	if err := checkSpace(root, nil, spaceNeed{}); err != nil {
		return err
	}
	var work *workspace
	if workName == "" {
		work, err = newWorkspace(root)
	} else {
		work, err = createWorkspace(root, workName)
	}
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, work.remove()) }()
	snap, err := s.fix(ctx, mode, work, snapshotting, checkSnapshot)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return consume(ctx, snap)
}

func (s *Service) begin(ctx context.Context) (context.Context, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return ctx, nil, ErrStopped
	case s.active != nil:
		return ctx, nil, ErrBusy
	case ctx.Err() != nil:
		return ctx, nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(ctx)
	s.active, s.done = cancel, make(chan struct{})
	return ctx, func() {
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		close(s.done)
		s.done = nil
		s.active = nil
	}, nil
}

// Stop 拒绝新作业并取消在途快照及归档。
func (s *Service) Stop() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.active != nil {
		s.active()
	}
	return s.done
}

func (s *Service) fix(ctx context.Context, mode Mode, work *workspace, snapshotting func(), checkSnapshot func(context.Context, *sql.DB) error) (snap FixedSnapshot, retErr error) {
	resume, drain, err := s.store.Admission().Pause(mode == Maintenance)
	if err != nil {
		return snap, err
	}
	defer func() {
		resume()
		snap.ResumedAt = time.Now().UTC()
	}()
	waitCtx, cancel := context.WithTimeoutCause(ctx, s.drainLimit, ErrDrainTimeout)
	err = drain(waitCtx)
	cause := context.Cause(waitCtx)
	cancel()
	if err != nil {
		return snap, errors.Join(cause, err)
	}
	snapshotting()
	fixCtx, stop := context.WithTimeoutCause(ctx, s.fixLimit, ErrFixTimeout)
	defer stop()
	snap, err = s.fixFiles(fixCtx, work, checkSnapshot)
	return snap, errors.Join(context.Cause(fixCtx), err)
}

func (s *Service) fixFiles(ctx context.Context, work *workspace, checkSnapshot func(context.Context, *sql.DB) error) (snap FixedSnapshot, retErr error) {
	var check func(context.Context, *sql.DB) (bool, error)
	if s.captureCredentialCheck != nil {
		check = s.captureCredentialCheck()
	}
	snap.work = work
	dest := filepath.Join(work.root.Name(), "app.db")
	var err error
	snap.SnapshotAt, err = s.store.VacuumSnapshot(ctx, dest, func(size uint64) error {
		if size > maxDatabaseBytes {
			return ErrDatabaseLimit
		}
		return checkSpace(work.root, nil, spaceNeed{database: size, sqliteTemp: size})
	})
	if err != nil {
		return snap, err
	}
	info, err := work.root.Stat("app.db")
	if err != nil {
		return snap, err
	}
	snap.DatabaseBytes = info.Size()
	if snap.DatabaseBytes > maxDatabaseBytes {
		return snap, ErrDatabaseLimit
	}
	db, err := store.OpenReadOnly(dest)
	if err != nil {
		return snap, err
	}
	defer func() { retErr = errors.Join(retErr, db.Close()) }()
	if checkSnapshot != nil {
		if err := checkSnapshot(ctx, db); err != nil {
			return snap, err
		}
	}
	if check != nil {
		uncertain, err := check(ctx, db)
		if err != nil {
			return snap, err
		}
		if uncertain {
			return snap, ErrRotation
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&snap.SchemaVersion); err != nil {
		return snap, err
	}
	snap.managed, err = ReadManagedFiles(ctx, db)
	if err != nil {
		return snap, err
	}
	source, err := os.OpenRoot(s.dataDir)
	if err != nil {
		return snap, err
	}
	defer func() { retErr = errors.Join(retErr, source.Close()) }()
	snap.files, err = snap.managed.inspectSource(ctx, source)
	if err != nil {
		return snap, err
	}
	snap.ExcludedPublic = snap.files.excludedPublic
	if uint64(snap.DatabaseBytes)+snap.files.total > maxExpandedBytes {
		return snap, ErrExpandedLimit
	}
	return snap, snap.files.fix(ctx, source, work)
}

// PublicError 返回可向已认证管理员显示的快照错误。
func PublicError(err error) string {
	var space *spaceError
	if errors.As(err, &space) {
		return space.Error()
	}
	if errors.Is(err, config.ErrSiteIconTypeMismatch) {
		return fmt.Sprintf("%s。请在面板配置中替换站点图标或恢复默认图标后重试", config.ErrSiteIconTypeMismatch)
	}
	for _, known := range []error{ErrBusy, ErrStopped, ErrDrainTimeout, ErrFixTimeout, ErrDatabaseLimit, ErrExpandedLimit,
		ErrMode, ErrRotation, ErrInvalidMode, ErrArchiveLimit, ErrArchivePassword, errScheduleKey, errScheduleSnapshot} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "创建备份失败，请查看服务日志"
}
