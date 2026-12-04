package restore

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/google/uuid"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/pool"
	"vpn-sub/internal/store"
)

type CandidateState string

const (
	CandidateNeedsAddress  CandidateState = "needs_address"
	CandidateNeedsOIDC     CandidateState = "needs_oidc"
	CandidateReadyToCommit CandidateState = "ready_to_commit"
)

// CandidateStatus 用于受保护的恢复控制面。认证证明须绑定当前修订。
type CandidateStatus struct {
	State        CandidateState
	AuthRevision string
	Addresses    config.RestoreAddresses
}

// PreparedCandidate 代表独占的、已经预检和准备的工作区。调用方负责串行化候选操作与关闭。
type PreparedCandidate struct {
	archive         *backup.Candidate
	auth            candidateAuthentication
	archiveCallback string
}

// Root 返回私有候选工作区，供后续步骤验证和交接。
func (p *PreparedCandidate) Root() *os.Root { return p.archive.Root() }

// Close 撤销本次候选的工作区。
func (p *PreparedCandidate) Close() error { return p.archive.Close() }

// Prepare 接管已通过归档校验的工作区，完成预检和一次性候选写入。
// 无法安全准备时撤销本次工作区。可修正的地址保留候选供重试。
func Prepare(ctx context.Context, archive *backup.Candidate) (_ *PreparedCandidate, _ CandidateStatus, retErr error) {
	paths, err := validate(ctx, archive)
	if err != nil {
		return nil, CandidateStatus{}, err
	}
	p := &PreparedCandidate{archive: archive, auth: paths}
	defer func() {
		if retErr != nil && p.Close() != nil {
			retErr = errors.Join(retErr, backup.ErrCandidateStorage)
		}
	}()
	var status CandidateStatus
	err = p.edit(ctx, func(ctx context.Context, st *store.Store, cfg *config.Service) error {
		files, err := backup.ReadManagedFiles(ctx, st.DB())
		if err != nil {
			return domainError("版本或公开资源引用", 0)
		}
		if err := st.TxImmediate(ctx, func(tx *sql.Tx) error {
			p.archiveCallback, err = cfg.GetTx(ctx, tx, config.KeyCallbackURL)
			if err != nil {
				return err
			}
			status.Addresses, err = cfg.GetRestoreAddressesTx(ctx, tx, paths.oidcReady)
			if err != nil && !errors.Is(err, config.ErrRestoreAddresses) {
				return err
			}
			status.State = p.readyState()
			if err != nil {
				status.State = CandidateNeedsAddress
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM password_reset_tokens;
				DELETE FROM oidc_states; DELETE FROM oidc_login_tickets;`); err != nil {
				return err
			}
			if err := cfg.RenewSessionGenerationTx(ctx, tx); err != nil {
				return err
			}
			if err := backup.RenewScheduleGenerationTx(ctx, tx, cfg); err != nil {
				return err
			}
			if err := pool.FinishInterruptedRestoreTasksTx(ctx, tx); err != nil {
				return err
			}
			if err := cfg.SetTx(ctx, tx, config.KeyRecoveryTakeover, config.RecoveryPendingTakeover); err != nil {
				return err
			}
			status.AuthRevision, err = renewAuthRevision(ctx, tx, cfg)
			return err
		}); err != nil {
			return err
		}
		if err := files.RestoreCurrentLinks(ctx, p.Root()); err != nil {
			return domainError("当前版本指针", 0)
		}
		return nil
	})
	if err != nil {
		return nil, CandidateStatus{}, err
	}
	return p, status, nil
}

// AdjustAddresses 验证后原子保存地址与新认证修订。失败时保留已准备的候选供重试。
func (p *PreparedCandidate) AdjustAddresses(ctx context.Context, change config.RestoreAddressChange) (CandidateStatus, error) {
	status := CandidateStatus{State: p.readyState()}
	err := p.edit(ctx, func(ctx context.Context, st *store.Store, cfg *config.Service) error {
		return st.TxImmediate(ctx, func(tx *sql.Tx) error {
			var err error
			status.Addresses, err = cfg.UpdateRestoreAddressesTx(ctx, tx, change, p.archiveCallback, p.auth.oidcReady)
			if err != nil {
				return err
			}
			status.AuthRevision, err = renewAuthRevision(ctx, tx, cfg)
			return err
		})
	})
	if err != nil {
		return CandidateStatus{}, err
	}
	return status, nil
}

func (p *PreparedCandidate) readyState() CandidateState {
	if p.auth.Local {
		return CandidateReadyToCommit
	}
	return CandidateNeedsOIDC
}

func (p *PreparedCandidate) edit(ctx context.Context, update func(context.Context, *store.Store, *config.Service) error) error {
	root := p.Root()
	info, err := root.Lstat("app.db")
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return store.ErrCandidateSQLite
	}
	if err := p.archive.ReserveSQLiteWrite(info.Size()); err != nil {
		return err
	}
	logger := slog.New(slog.DiscardHandler)
	return store.UpdateCandidateSQLite(ctx, filepath.Join(root.Name(), "app.db"), func(ctx context.Context, st *store.Store) error {
		err := update(ctx, st, config.NewService(st, logger))
		if err == nil || errors.Is(err, ErrDomain) || errors.Is(err, config.ErrRestoreAddresses) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return backup.ErrCandidateStorage
	})
}

func renewAuthRevision(ctx context.Context, tx *sql.Tx, cfg *config.Service) (string, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	revision := id.String()
	return revision, cfg.SetTx(ctx, tx, config.KeyRestoreAuthRevision, revision)
}
