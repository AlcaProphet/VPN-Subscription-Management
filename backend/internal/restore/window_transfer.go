package restore

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/store"
)

type stagedAuthentication struct {
	Local          bool   `json:"local,omitempty"`
	OIDC           bool   `json:"oidc,omitempty"`
	BackupCallback string `json:"backup_callback,omitempty"`
}

func (s *Window) Status(ctx context.Context, grant, audience string) (result Status, retErr error) {
	if s.mode != "prod" || len(grant) != 43 {
		return Status{}, ErrOperationAuth
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.withRecord(func(root *os.Root, r windowRecord, now time.Time) error {
		if !r.permits(grant, audience, now, false) {
			if root == nil {
				return ErrOperationAuth
			}
			previous, err := scanTerminalResults(root, now, func(record windowRecord) bool {
				// 新窗口保存失败时，当前记录仍是该窗口唯一的授权事实。
				return record.ID != r.ID && record.permits(grant, audience, now, false)
			})
			if err != nil || previous.ID == "" {
				return ErrOperationAuth
			}
			r = previous
		}
		result = Status{ID: r.Operation, State: string(r.Phase), Error: r.Failure, BusinessReady: s.ready}
		if r.Phase == prepared && s.ready {
			var err error
			result, err = s.preparedStatus(ctx, root, r)
			if err != nil {
				return err
			}
			result.BusinessReady = true
		}
		if s.ready && r.open(now) && r.Phase != switching {
			limit, err := s.backups.UploadLimit(root)
			if err != nil {
				result.Error = safeTransferError(err)
			}
			result.UploadLimit = limit
		}
		return nil
	})
	return result, err
}

// Upload 独占接收与校验槽。阻塞传输期间允许读取状态、关闭或取消。
func (s *Window) Upload(ctx context.Context, grant, audience, ip string, size int64, password string,
	openBody func(context.Context) (io.Reader, func()),
) (retErr error) {
	op, uploadCtx, limit, stage, err := s.beginUpload(ctx, grant, audience, ip, size)
	if err != nil {
		return err
	}
	ctx = uploadCtx
	var facts stagedAuthentication
	defer func() {
		retErr = errors.Join(retErr, stage.Close())
		retErr = errors.Join(retErr, s.finishUpload(op, facts, retErr))
	}()
	body, stop := openBody(ctx)
	defer stop()
	archive, err := s.backups.ReceiveArchive(ctx, stage, body, password, limit, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.withRecord(func(root *os.Root, r windowRecord, now time.Time) error {
			if r.Operation != op || r.Phase != receiving || ctx.Err() != nil {
				return ErrOperationState
			}
			r.Phase = validating
			return writeWindow(root, r)
		})
	})
	if err != nil {
		return err
	}
	p, _, err := Prepare(ctx, archive)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, p.Close()) }()
	facts = stagedAuthentication{Local: p.auth.Local, OIDC: p.auth.oidcReady, BackupCallback: p.archiveCallback}
	if value := strings.TrimSpace(facts.BackupCallback); value != "" {
		safe, err := config.ResolveOidcCallbackURL(value, "")
		if err != nil || len(safe) > 4096 {
			facts.BackupCallback = "invalid"
		} else {
			facts.BackupCallback = safe
		}
	}
	if err := syncCandidate(ctx, p.Root()); err != nil {
		return errors.Join(backup.ErrCandidateStorage, err)
	}
	return errors.Join(ctx.Err(), syncDirectory(stage))
}

func (s *Window) beginUpload(ctx context.Context, grant, audience, ip string, size int64) (
	op string, uploadCtx context.Context, limit uint64, stage *os.Root, retErr error,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.writeOperation(grant, audience, func(root *os.Root, r windowRecord, now time.Time) error {
		if s.active != nil || r.Phase != authorized && r.Phase != prepared {
			return ErrOperationState
		}
		if !s.uploads.allow(ip, now, 5*time.Minute, 3) {
			return ErrOperationRate
		}
		available, err := s.backups.UploadLimit(root)
		if err != nil {
			return err
		}
		if size > int64(available) {
			return backup.ErrArchiveLimit
		}
		if err := s.checkEmpty(ctx); err != nil {
			return err
		}
		r.Phase, r.Failure, r.Candidate = receiving, "", stagedAuthentication{}
		r.OIDC, r.Proof = nil, nil
		if err := writeWindow(root, r); err != nil {
			return err
		}
		if err := root.RemoveAll(transferName); err != nil {
			return err
		}
		if err := root.Mkdir(transferName, 0o700); err != nil {
			return err
		}
		stage, err = root.OpenRoot(transferName)
		if err != nil {
			return err
		}
		op, limit = r.Operation, available
		uploadCtx, s.active = context.WithTimeout(ctx, r.Until.Sub(now))
		return nil
	})
	if err != nil && stage != nil {
		s.active()
		s.active = nil
		return "", nil, 0, nil, errors.Join(err, stage.Close())
	}
	return op, uploadCtx, limit, stage, err
}

func (s *Window) finishUpload(op string, facts stagedAuthentication, uploadErr error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		s.active()
		s.active = nil
	}()
	return s.withRecord(func(root *os.Root, r windowRecord, now time.Time) error {
		if r.Operation != op {
			return ErrOperationState
		}
		if !r.open(now) {
			return errors.Join(ErrOperationState, root.RemoveAll(transferName))
		}
		if uploadErr != nil {
			r.Phase, r.Failure = authorized, safeTransferError(uploadErr)
			return errors.Join(root.RemoveAll(transferName), writeWindow(root, r))
		}
		r.Phase, r.Candidate = prepared, facts
		return writeWindow(root, r)
	})
}

func (s *Window) Adjust(ctx context.Context, grant, audience string, change config.RestoreAddressChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeOperation(grant, audience, func(root *os.Root, r windowRecord, now time.Time) (retErr error) {
		if r.Phase != prepared {
			return ErrOperationState
		}
		p, err := openPrepared(root, r)
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, p.Close()) }()
		if _, err := p.AdjustAddresses(ctx, change); err != nil {
			return err
		}
		r.OIDC, r.Proof, r.Failure = nil, nil, ""
		return writeWindow(root, r)
	})
}

func openPrepared(root *os.Root, r windowRecord) (_ *PreparedCandidate, retErr error) {
	stage, err := backup.OpenPrivateDirectory(filepath.Join(root.Name(), transferName))
	if err != nil {
		return nil, backup.ErrCandidateStorage
	}
	defer func() { retErr = errors.Join(retErr, stage.Close()) }()
	archive, err := backup.OpenStagedCandidate(stage)
	if err != nil {
		return nil, err
	}
	return &PreparedCandidate{archive: archive, archiveCallback: r.Candidate.BackupCallback,
		auth: candidateAuthentication{Authentication: Authentication{Local: r.Candidate.Local}, oidcReady: r.Candidate.OIDC}}, nil
}

func (s *Window) readPrepared(ctx context.Context, root *os.Root, r windowRecord,
	read func(context.Context, *store.Store, *sql.Tx, *config.Service) error,
) (retErr error) {
	p, err := openPrepared(root, r)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, p.Close()) }()
	return store.ReadCandidateSQLite(ctx, filepath.Join(p.Root().Name(), "app.db"), func(ctx context.Context, st *store.Store) error {
		cfg := config.NewService(st, s.log)
		return st.TxImmediate(ctx, func(tx *sql.Tx) error {
			return read(ctx, st, tx, cfg)
		})
	})
}

func readAuthRevision(ctx context.Context, tx *sql.Tx, cfg *config.Service) (string, error) {
	revision, err := cfg.GetTx(ctx, tx, config.KeyRestoreAuthRevision)
	if err != nil || !validID(revision) {
		return "", backup.ErrCandidateStorage
	}
	return revision, nil
}

func (s *Window) preparedStatus(ctx context.Context, root *os.Root, r windowRecord) (Status, error) {
	result := Status{ID: r.Operation, State: string(CandidateNeedsOIDC), Error: r.Failure}
	err := s.readPrepared(ctx, root, r, func(ctx context.Context, _ *store.Store, tx *sql.Tx, cfg *config.Service) error {
		revision, err := readAuthRevision(ctx, tx, cfg)
		if err != nil {
			return err
		}
		result.revision = revision
		addresses, err := cfg.GetRestoreAddressesTx(ctx, tx, r.Candidate.OIDC)
		result.Addresses = &addresses
		if errors.Is(err, config.ErrRestoreAddresses) || err == nil && !r.Candidate.Local && oidcAudience(addresses.LoginBaseURL) == "" {
			result.State = string(CandidateNeedsAddress)
			return nil
		}
		if err != nil {
			return err
		}
		if r.Candidate.Local {
			result.State = string(CandidateReadyToCommit)
		} else if r.Proof != nil {
			current, err := readOIDCCandidate(ctx, tx, cfg, r)
			if errors.Is(err, ErrOIDCLogin) || errors.Is(err, ErrOIDCEntry) {
				return nil
			}
			if err != nil {
				return err
			}
			if current.oidcRevision == r.Proof.oidcRevision {
				result.State = string(CandidateReadyToCommit)
			}
		}
		return nil
	})
	return result, err
}

func syncCandidate(ctx context.Context, root *os.Root) error {
	return syncTree(ctx, root, func(_ string, action func() error) error { return action() })
}

func syncTree(ctx context.Context, root *os.Root, run switchStep) error {
	var directories []string
	if err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			directories = append(directories, name)
			return nil
		}
		if !entry.Type().IsRegular() {
			return backup.ErrCandidateStorage
		}
		return run("candidate/file_sync/"+name, func() error { return syncPath(root, name) })
	}); err != nil {
		return err
	}
	for i := len(directories) - 1; i >= 0; i-- {
		name := directories[i]
		if err := run("candidate/directory_sync/"+name, func() error { return syncPath(root, name) }); err != nil {
			return err
		}
	}
	return nil
}

func safeTransferError(err error) string {
	for _, known := range []error{backup.ErrArchiveInvalid, backup.ErrArchiveLimit, backup.ErrArchiveLegacy, backup.ErrArchiveVersion,
		backup.ErrDatabaseLimit, backup.ErrExpandedLimit, backup.ErrCandidateStorage, backup.ErrMode,
		store.ErrCandidateSQLite, store.ErrCandidateSchema, store.ErrCandidateVersion, store.ErrCandidateLegacy,
		store.ErrCandidateNewer, store.ErrCandidateReference, store.ErrCandidateMigration, config.ErrMockModeRestricted,
		ErrNoAdmin, ErrUnconfigured, backup.ErrUploadTimeout} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	if errors.Is(err, ErrDomain) {
		var domain interface {
			error
			Unwrap() error
		}
		if errors.As(err, &domain) && domain.Unwrap() == ErrDomain {
			return domain.Error()
		}
		return ErrDomain.Error()
	}
	if msg := backup.PublicError(err); msg != "创建备份失败，请查看服务日志" {
		return msg
	}
	return "恢复文件处理未完成，请检查恢复工作区后重试"
}

// UploadErrorMessage 返回恢复传输可公开的错误。只使用业务错误合同。
func UploadErrorMessage(err error) string { return safeTransferError(err) }
