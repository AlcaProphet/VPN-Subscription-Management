package restore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

var errNoControl = errors.New("恢复控制目录尚未创建")

// Switcher 由进程生命周期独占调用。窗口继续独立提供只读进度。
type Switcher struct {
	window *Window
	inject switchStep
}

func NewSwitcher(window *Window) *Switcher { return &Switcher{window: window} }

type RecoveryResult struct {
	Pending   bool
	Committed bool
	revision  string
}

// Switch 只在旧代 HTTP 和后台作业排空后调用，接管并关闭传入的数据库。
func (s *Switcher) Switch(ctx context.Context, old *store.Store) error {
	emptyErr := s.window.checkEmpty(ctx)
	var checkpointErr error
	if emptyErr == nil {
		checkpointErr = s.step("original/checkpoint", func() error { return old.Checkpoint(ctx) })
	}
	closeErr := s.step("original/close", old.Close)
	if err := errors.Join(emptyErr, checkpointErr, closeErr); err != nil {
		return err
	}
	return s.withRoots(func(data, control *os.Root) error {
		if err := ensureNoSidecars(data, prodDB); err != nil {
			return err
		}
		r, err := readWindow(control)
		if err != nil || r.Phase != switching {
			return errors.Join(ErrSwitchUnresolved, err)
		}
		return s.prepareAndMove(ctx, data, control, r)
	})
}

func (s *Switcher) withRoots(fn func(data, control *os.Root) error) (retErr error) {
	control, err := openControl(s.window.dataDir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return errNoControl
	}
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, control.Close()) }()
	data, err := os.OpenRoot(s.window.dataDir)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, data.Close()) }()
	return fn(data, control)
}

func (s *Switcher) prepareAndMove(ctx context.Context, data, control *os.Root, r windowRecord) error {
	if _, err := control.Lstat(journalName); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(ErrSwitchUnresolved, err)
	}
	if err := emptyHolding(control); err != nil {
		return err
	}
	if err := control.Mkdir(holdingName, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := checkSwitchDirectories(control); err != nil {
		return err
	}
	j, err := s.prepare(ctx, data, r)
	if err != nil {
		return err
	}
	if err := s.writeJournal(control, j, "prepare"); err != nil {
		return err
	}
	for i, item := range switchItems {
		owner := j.Owners[i]
		moves := [...]struct {
			from, to string
			id       uint64
		}{
			{item.live, path.Join(holdingPath, item.live), owner.Original},
			{path.Join(stagingPath, item.staged), item.live, owner.Incoming},
		}
		for _, move := range moves {
			if err := ctx.Err(); err != nil {
				return err
			}
			label := fmt.Sprintf("move/%d", j.Moves+1)
			if move.id != 0 {
				if err := s.move(data, move.from, move.to, item, move.id, label); err != nil {
					return err
				}
			}
			j.Moves++
			if err := s.writeJournal(control, j, label+"/journal"); err != nil {
				return err
			}
		}
	}
	if err := s.step("candidate/readiness", func() error { return s.verifyIncoming(ctx, data, j) }); err != nil {
		return err
	}
	j.Phase = journalCommitted
	return s.writeJournal(control, j, "commit")
}

func (s *Switcher) prepare(ctx context.Context, data *os.Root, r windowRecord) (_ switchJournal, retErr error) {
	stage, err := backup.OpenPrivateDirectory(filepath.Join(data.Name(), filepath.FromSlash(stagingPath)))
	if err != nil {
		return switchJournal{}, err
	}
	defer func() { retErr = errors.Join(retErr, stage.Close()) }()
	if err := ensureNoSidecars(stage, "app.db"); err != nil {
		return switchJournal{}, err
	}
	j := switchJournal{Format: 1, Operation: r.Operation, Phase: journalPrepared, Owners: make([]generationOwners, len(switchItems))}
	if err := s.step("candidate/checkpoint_and_close", func() error {
		// 候选的写连接使用 DELETE 日志，且每次准备或调整后已关闭；只读复查无待合并旁路。
		return store.ReadCandidateSQLite(ctx, filepath.Join(stage.Name(), "app.db"), func(ctx context.Context, st *store.Store) error {
			var err error
			j.Revision, err = config.NewService(st, s.window.log).Get(ctx, config.KeyRestoreAuthRevision)
			return err
		})
	}); err != nil {
		return switchJournal{}, err
	}
	if err := ensureNoSidecars(stage, "app.db"); err != nil {
		return switchJournal{}, err
	}
	for i, item := range switchItems {
		old, err := entryOwner(data, item.live, item.directory)
		incoming, incomingErr := entryOwner(data, path.Join(stagingPath, item.staged), item.directory)
		if err := errors.Join(err, incomingErr); err != nil {
			return switchJournal{}, err
		}
		j.Owners[i] = generationOwners{Original: old, Incoming: incoming}
		if old != 0 {
			if err := s.step("original/sync/"+item.live, func() error { return syncPath(data, item.live) }); err != nil {
				return switchJournal{}, err
			}
		}
	}
	if !j.valid() || j.Revision != r.SwitchRevision {
		return switchJournal{}, ErrSwitchUnresolved
	}
	if err := syncTree(ctx, stage, s.step); err != nil {
		return switchJournal{}, err
	}
	for _, dir := range []string{holdingPath, path.Dir(stagingPath), controlPath, ".restore", "."} {
		if err := s.step("prepare/sync/"+dir, func() error { return syncPath(data, dir) }); err != nil {
			return switchJournal{}, err
		}
	}
	return j, nil
}

func ensureNoSidecars(root *os.Root, name string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := root.Lstat(name + suffix); !errors.Is(err, fs.ErrNotExist) {
			return errors.Join(fmt.Errorf("SQLite 旁路文件尚在或无法核对: %s", name+suffix), err)
		}
	}
	return nil
}

func (s *Switcher) verifyIncoming(ctx context.Context, data *os.Root, j switchJournal) error {
	if err := ensureNoSidecars(data, prodDB); err != nil {
		return err
	}
	if err := s.verifyPlacement(data, j, true, false); err != nil {
		return err
	}
	return store.ReadCandidateSQLite(ctx, filepath.Join(data.Name(), prodDB), func(ctx context.Context, st *store.Store) error {
		var integrity string
		if err := st.DB().QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity); err != nil || integrity != "ok" {
			return errors.Join(store.ErrCandidateSQLite, err)
		}
		cfg := config.NewService(st, s.window.log)
		if err := verifyBusiness(ctx, st, cfg, j.Revision); err != nil {
			return err
		}
		files, err := backup.ReadManagedFiles(ctx, st.DB())
		if err != nil {
			return err
		}
		return files.VerifyInstalled(ctx, data)
	})
}

func (r RecoveryResult) VerifyReload(ctx context.Context, st *store.Store, cfg *config.Service) error {
	if r.Pending {
		var integrity string
		if err := st.DB().QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&integrity); err != nil || integrity != "ok" {
			return errors.Join(ErrSwitchUnresolved, err)
		}
	}
	if !r.Committed {
		return nil
	}
	return verifyBusiness(ctx, st, cfg, r.revision)
}

func verifyBusiness(ctx context.Context, st *store.Store, cfg *config.Service, expected string) error {
	var admins int
	if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE role = 'admin' AND status = 'active'").Scan(&admins); err != nil || admins == 0 {
		return errors.Join(ErrNoAdmin, err)
	}
	configured, err := cfg.GetBoolStrict(ctx, config.KeyConfigured, false)
	if err != nil || !configured {
		return errors.Join(ErrUnconfigured, err)
	}
	state, err := cfg.Get(ctx, config.KeyRecoveryTakeover)
	if err != nil || state != config.RecoveryPendingTakeover {
		return errors.Join(ErrSwitchUnresolved, err)
	}
	key, err := cfg.GetSessionSigningKey(ctx)
	if err != nil || len(key) == 0 {
		return errors.Join(ErrSwitchUnresolved, err)
	}
	return st.TxImmediate(ctx, func(tx *sql.Tx) error {
		revision, err := readAuthRevision(ctx, tx, cfg)
		if err != nil || revision != expected {
			return errors.Join(ErrSwitchUnresolved, err)
		}
		return nil
	})
}

type positions struct{ live, staged, held uint64 }

func locateItem(data *os.Root, item switchItem) (positions, error) {
	live, liveErr := entryOwner(data, item.live, item.directory)
	staged, stagedErr := entryOwner(data, path.Join(stagingPath, item.staged), item.directory)
	held, heldErr := entryOwner(data, path.Join(holdingPath, item.live), item.directory)
	return positions{live, staged, held}, errors.Join(liveErr, stagedErr, heldErr)
}

func (s *Switcher) verifyPlacement(data *os.Root, j switchJournal, committed, cleaning bool) error {
	for i, item := range switchItems {
		at, err := locateItem(data, item)
		if err != nil {
			return err
		}
		owner := j.Owners[i]
		want := positions{live: owner.Original, staged: owner.Incoming}
		if committed {
			want = positions{live: owner.Incoming, held: owner.Original}
			if cleaning && at.held == 0 {
				want.held = 0
			}
		} else if cleaning && at.staged == 0 {
			want.staged = 0
		}
		if at != want {
			return fmt.Errorf("%w: %s", ErrSwitchUnresolved, item.live)
		}
	}
	return nil
}

func (s *Switcher) revert(data *os.Root, j switchJournal) error {
	if err := ensureNoSidecars(data, prodDB); err != nil {
		return err
	}
	if err := ensureNoSidecars(data, path.Join(stagingPath, "app.db")); err != nil {
		return err
	}
	var found [len(switchItems)]positions
	for i, item := range switchItems {
		owner := j.Owners[i]
		at, err := locateItem(data, item)
		if err != nil {
			return err
		}
		// 每项只能处于原位、原项已保留、候选已安装这三个可验证位置之一。
		initial := positions{live: owner.Original, staged: owner.Incoming}
		saved := positions{staged: owner.Incoming, held: owner.Original}
		installed := positions{live: owner.Incoming, held: owner.Original}
		switch at {
		case initial, saved, installed:
			found[i] = at
		default:
			return fmt.Errorf("%w: %s", ErrSwitchUnresolved, item.live)
		}
	}
	for i := len(switchItems) - 1; i >= 0; i-- {
		item, owner, at := switchItems[i], j.Owners[i], found[i]
		installed := positions{live: owner.Incoming, held: owner.Original}
		label := "revert/" + item.live
		if at == installed && owner.Incoming != 0 {
			if err := s.move(data, item.live, path.Join(stagingPath, item.staged), item, owner.Incoming, label+"/candidate"); err != nil {
				return err
			}
		}
		if at.held != 0 {
			if err := s.move(data, path.Join(holdingPath, item.live), item.live, item, owner.Original, label+"/original"); err != nil {
				return err
			}
		}
	}
	if err := s.verifyPlacement(data, j, false, false); err != nil {
		return err
	}
	// 覆盖上次进程在改名后、目录同步前退出的情况。
	for _, dir := range []string{stagingPath, holdingPath, "."} {
		if err := s.step("revert/sync/"+dir, func() error { return syncPath(data, dir) }); err != nil {
			return err
		}
	}
	return nil
}

// Recover 在任何业务库打开、迁移及应急判断前运行。未知归属时等待部署者修复。
func (s *Switcher) Recover() (result RecoveryResult, retErr error) {
	err := s.withRoots(func(data, control *os.Root) error {
		j, err := readJournal(control)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		r, err := readWindow(control)
		if err != nil {
			return err
		}
		if j.Format == 0 && r.Phase != switching {
			return emptyHolding(control)
		}
		result.Pending = true
		if s.window.mode != "prod" {
			return ErrSwitchUnresolved
		}
		if err := checkSwitchDirectories(control); err != nil {
			return err
		}
		// 再次同步后才认可可见的提交标记，含前次目录同步返回错误的情形。
		if err := s.step("recover/directory_sync", func() error { return syncDirectory(control) }); err != nil {
			return err
		}
		if j.Format == 0 {
			if err := emptyHolding(control); err != nil {
				return err
			}
			return s.finishSwitch(control, r.Operation, rolledBack)
		}
		if r.Operation != j.Operation || r.Phase != switching &&
			!(r.Phase == succeeded && j.Phase == journalCommitted || r.Phase == rolledBack && j.Phase == journalReverted) {
			return ErrSwitchUnresolved
		}
		if r.Phase == switching && r.SwitchRevision != j.Revision {
			return ErrSwitchUnresolved
		}
		result.Committed = j.Phase == journalCommitted
		result.revision = j.Revision
		if j.Phase == journalPrepared {
			if err := s.revert(data, j); err != nil {
				return err
			}
			j.Phase = journalReverted
			if err := s.writeJournal(control, j, "reverted"); err != nil {
				return err
			}
		}
		if err := s.verifyPlacement(data, j, result.Committed, true); err != nil {
			return err
		}
		terminal := rolledBack
		if result.Committed {
			terminal = succeeded
		}
		return s.finishSwitch(control, r.Operation, terminal)
	})
	if errors.Is(err, errNoControl) {
		return result, nil
	}
	return result, err
}

func (s *Switcher) finishSwitch(control *os.Root, operation string, terminal phase) error {
	s.window.mu.Lock()
	r, err := readWindow(control)
	if err == nil && r.Operation != operation {
		err = ErrSwitchUnresolved
	}
	if err == nil && r.Phase == switching {
		r.Closed, r.Phase = s.window.now(), terminal
		r.Code, r.CodeUntil, r.SwitchRevision = "", time.Time{}, ""
		r.Candidate, r.OIDC, r.Proof = stagedAuthentication{}, nil, nil
		r.Failure = ""
		if terminal == rolledBack {
			r.Failure = "已保留原目标，请由部署者重新开窗并上传"
		}
		err = s.step("result/write", func() error { return writeWindow(control, r) })
	}
	s.window.mu.Unlock()
	if err != nil {
		return err
	}
	for _, name := range []string{holdingName, transferName, journalNext} {
		if err := s.step("cleanup/"+name, func() error { return control.RemoveAll(name) }); err != nil {
			return err
		}
	}
	return s.step("cleanup/directory_sync", func() error { return syncDirectory(control) })
}

// CompleteReload 只在正式服务装配成功后清除切换记录。
func (s *Switcher) CompleteReload() error {
	return s.withRoots(func(_ *os.Root, control *os.Root) error {
		if err := s.step("reload/remove_journal", func() error { return control.Remove(journalName) }); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return s.step("reload/directory_sync", func() error { return syncDirectory(control) })
	})
}
