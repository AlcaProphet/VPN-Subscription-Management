package restore

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/config"
	"vpn-sub/internal/oidc"
	"vpn-sub/internal/store"
)

const (
	windowTTL = 4 * time.Hour
	codeTTL   = 10 * time.Minute
	resultTTL = 30 * time.Minute
)

var (
	ErrWindowUnavailable = errors.New("当前目标无法开启恢复窗口")
	ErrWindowBusy        = errors.New("当前有恢复窗口或恢复操作，请等待完成或由部署者关闭")
	ErrWindowRecord      = errors.New("无法安全读取或保存恢复控制记录，请检查恢复私有目录")
	ErrOperationAuth     = errors.New("恢复授权无效或已过期")
	ErrOperationState    = errors.New("当前恢复状态不允许此操作")
	ErrOperationRate     = errors.New("恢复请求过于频繁，请稍后再试")
	ErrSwitchUnavailable = errors.New("恢复切换尚不可用")
)

// Window 串行协调部署者、Setup 初始写入和同一目标上的恢复状态。
type Window struct {
	mu      sync.Mutex
	store   *store.Store
	backups *backup.Service
	log     *slog.Logger
	dataDir string
	mode    string
	now     func() time.Time
	active  context.CancelFunc
	codes   attemptLimit
	uploads attemptLimit
	oidc    *oidc.Protocol
	ready   bool
}

func NewWindow(st *store.Store, archives *backup.Service, dataDir, mode string, logger *slog.Logger) *Window {
	return &Window{store: st, backups: archives, dataDir: dataDir, mode: mode, log: logger,
		oidc: oidc.NewProtocol(), now: func() time.Time { return time.Now().UTC() }, ready: st != nil}
}

// BindTarget 仅由进程生命周期在正式路由装配或卸载时使用。
func (s *Window) BindTarget(st *store.Store, archives *backup.Service) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store, s.backups, s.ready = st, archives, st != nil
}

// Status 只交给持有对应操作授权的浏览器。
type Status struct {
	ID            string                   `json:"operation_id"`
	State         string                   `json:"state"`
	UploadLimit   uint64                   `json:"upload_limit_bytes"`
	Addresses     *config.RestoreAddresses `json:"addresses,omitempty"`
	Error         string                   `json:"error,omitempty"`
	BusinessReady bool                     `json:"business_ready"`
	revision      string
}

// Grant 的值只经独立 Cookie 交付。
type Grant struct {
	Value string
	Until time.Time
}

type attemptLimit struct {
	perIP     map[string][]time.Time
	nextSweep time.Time
}

func (l *attemptLimit) allow(ip string, now time.Time, span time.Duration, count int) bool {
	cutoff := now.Add(-span)
	if l.perIP == nil {
		l.perIP = make(map[string][]time.Time)
	}
	if !now.Before(l.nextSweep) {
		for key, times := range l.perIP {
			if !times[len(times)-1].After(cutoff) {
				delete(l.perIP, key)
			}
		}
		l.nextSweep = now.Add(span)
	}
	times := l.perIP[ip]
	for len(times) > 0 && !times[0].After(cutoff) {
		times = times[1:]
	}
	if len(times) >= count {
		return false
	}
	l.perIP[ip] = append(times, now)
	return true
}

func (r windowRecord) open(now time.Time) bool {
	return r.ID != "" && r.Closed.IsZero() && now.Before(r.Until)
}

func (r windowRecord) credentialUntil() time.Time {
	if !r.Closed.IsZero() {
		return r.Closed.Add(resultTTL)
	}
	if r.Phase == switching {
		return r.Until.Add(resultTTL)
	}
	return r.Until
}

func (r windowRecord) permits(grant, audience string, now time.Time, write bool) bool {
	return r.Operation != "" && r.Audience == audience && now.Before(r.credentialUntil()) &&
		r.matches(r.Grant, r.Operation, grant) && (!write || r.open(now) && r.Phase != switching)
}

func (s *Window) readAndRefresh(root *os.Root, now time.Time) (windowRecord, error) {
	r, err := readWindow(root)
	if err != nil || r.ID == "" || !s.ready {
		return r, err
	}
	if r.Phase != switching && r.Closed.IsZero() && !now.Before(r.Until) {
		if err := s.finish(root, &r, expired, r.Until); err != nil {
			return r, err
		}
	}
	changed := false
	if r.OIDC != nil && !now.Before(r.OIDC.Until) {
		r.OIDC = nil
		changed = true
	}
	if r.Proof != nil && !now.Before(r.Proof.Until) {
		r.Proof = nil
		changed = true
	}
	if r.Code != "" && !now.Before(r.CodeUntil) {
		r.Code, r.CodeUntil = "", time.Time{}
		changed = true
	}
	if !r.Closed.IsZero() {
		if !now.Before(r.credentialUntil()) && r.Grant != "" {
			r.Grant, r.Audience = "", ""
			changed = true
		}
	}
	if r.Closed.IsZero() && (r.Phase == receiving || r.Phase == validating) && s.active == nil {
		// 接收中的请求属于退出的进程。保留同一授权供重新上传。
		if err := root.RemoveAll(transferName); err != nil {
			return r, err
		}
		r.Phase, r.Failure = authorized, "传输或校验已中断，请重新上传"
		changed = true
	}
	if changed {
		if err := writeWindow(root, r); err != nil {
			return r, err
		}
	}
	if !r.Closed.IsZero() && s.active == nil {
		return r, root.RemoveAll(transferName)
	}
	return r, nil
}

func (s *Window) finish(root *os.Root, r *windowRecord, next phase, at time.Time) error {
	r.Closed, r.Code, r.CodeUntil = at, "", time.Time{}
	if r.Operation != "" {
		r.Phase, r.Candidate = next, stagedAuthentication{}
		r.OIDC, r.Proof = nil, nil
	}
	if err := writeWindow(root, *r); err != nil {
		return err
	}
	if s.active != nil {
		s.active()
		return nil
	}
	return root.RemoveAll(transferName)
}

// BeginInitialization 锁住正常初始化请求，包括依赖其状态的认证检查和提交。
// 恢复状态损坏时保留现场，避免开通其他初始化路径。
func (s *Window) BeginInitialization() (func(), error) {
	s.mu.Lock()
	var blocked bool
	err := s.withRecord(func(_ *os.Root, r windowRecord, now time.Time) error {
		blocked = r.open(now) || r.Phase == switching
		return nil
	})
	if err != nil || blocked {
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return nil, ErrWindowBusy
	}
	return s.mu.Unlock, nil
}

func (s *Window) Available() bool {
	if s.mode != "prod" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var available bool
	err := s.withRecord(func(_ *os.Root, r windowRecord, now time.Time) error {
		available = r.open(now) || r.Phase == switching
		return nil
	})
	return err == nil && available
}

func (s *Window) withRecord(fn func(*os.Root, windowRecord, time.Time) error) (retErr error) {
	now := s.now()
	root, err := openControl(s.dataDir, false)
	if errors.Is(err, os.ErrNotExist) {
		return fn(nil, windowRecord{}, now)
	}
	if err != nil {
		return errors.Join(ErrWindowRecord, err)
	}
	defer func() { retErr = errors.Join(retErr, root.Close()) }()
	r, err := s.readAndRefresh(root, now)
	if err != nil {
		return errors.Join(ErrWindowRecord, err)
	}
	return fn(root, r, now)
}

func (s *Window) command(ctx context.Context, action string) (code string, retErr error) {
	if s.mode != "prod" {
		return "", ErrWindowUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready {
		return "", ErrWindowUnavailable
	}
	err := s.withRecord(func(root *os.Root, r windowRecord, now time.Time) (retErr error) {
		if r.Phase == switching {
			return ErrWindowBusy
		}
		switch action {
		case "open":
			if r.open(now) || s.active != nil {
				return ErrWindowBusy
			}
			if err := s.checkEmpty(ctx); err != nil {
				return err
			}
			id, err := uuid.NewRandom()
			if err != nil {
				return err
			}
			if err := saveTerminalResult(root, r, now); err != nil {
				return errors.Join(ErrWindowRecord, err)
			}
			r = windowRecord{Format: 1, ID: id.String(), Until: now.Add(windowTTL)}
			if root == nil {
				root, err = openControl(s.dataDir, true)
				if err != nil {
					return err
				}
				defer func() { retErr = errors.Join(retErr, root.Close()) }()
			}
		case "issue":
			if !r.open(now) || r.Operation != "" {
				return ErrOperationState
			}
		case "reauthorize":
			if r.Operation == "" || !now.Before(r.credentialUntil()) {
				return ErrOperationState
			}
			r.Grant, r.Audience = "", ""
			r.OIDC, r.Proof = nil, nil
		case "close":
			if !r.open(now) {
				return ErrOperationState
			}
			return s.finish(root, &r, canceled, now)
		default:
			return ErrOperationState
		}
		var err error
		code, err = newSecret()
		if err != nil {
			return err
		}
		r.Code, r.CodeUntil = r.digest("code", code), minTime(now.Add(codeTTL), r.credentialUntil())
		return writeWindow(root, r)
	})
	if err != nil {
		return "", err
	}
	return code, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func newSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Authorize 原子核销操作码和分配授权，单个窗口只分配一个操作 ID。
func (s *Window) Authorize(ctx context.Context, code, audience, ip string) (Grant, error) {
	if s.mode != "prod" {
		return Grant{}, ErrOperationAuth
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready {
		return Grant{}, ErrOperationState
	}
	if !s.codes.allow(ip, s.now(), time.Minute, 5) {
		return Grant{}, ErrOperationRate
	}
	var grant Grant
	err := s.withRecord(func(root *os.Root, r windowRecord, now time.Time) error {
		if audience == "" || !now.Before(r.CodeUntil) || !r.matches(r.Code, "code", code) {
			return ErrOperationAuth
		}
		if r.Operation == "" {
			if err := s.checkEmpty(ctx); err != nil {
				return err
			}
			id, err := uuid.NewRandom()
			if err != nil {
				return err
			}
			r.Operation, r.Phase = id.String(), authorized
		}
		value, err := newSecret()
		if err != nil {
			return err
		}
		grant = Grant{Value: value, Until: r.Until.Add(resultTTL)}
		if !r.Closed.IsZero() {
			grant.Until = r.credentialUntil()
		}
		r.Code, r.CodeUntil = "", time.Time{}
		r.Audience, r.Grant = audience, r.digest(r.Operation, grant.Value)
		return writeWindow(root, r)
	})
	if err != nil {
		return Grant{}, err
	}
	return grant, nil
}

func (s *Window) writeOperation(grant, audience string, fn func(*os.Root, windowRecord, time.Time) error) error {
	if s.mode != "prod" || len(grant) != 43 {
		return ErrOperationAuth
	}
	if !s.ready {
		return ErrOperationState
	}
	return s.withRecord(func(root *os.Root, r windowRecord, now time.Time) error {
		if !r.permits(grant, audience, now, true) {
			return ErrOperationAuth
		}
		return fn(root, r, now)
	})
}

func (s *Window) Cancel(grant, audience string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeOperation(grant, audience, func(root *os.Root, r windowRecord, now time.Time) error {
		return s.finish(root, &r, canceled, now)
	})
}

func (s *Window) CheckCommit(ctx context.Context, grant, audience string) error {
	return s.acceptCommit(ctx, grant, audience, func(_ *os.Root, _ windowRecord) error {
		return ErrSwitchUnavailable
	})
}

// Commit 持久受理后交给进程生命周期，HTTP 请求断流不取消已受理的操作。
func (s *Window) Commit(ctx context.Context, grant, audience string, wake func()) error {
	return s.acceptCommit(ctx, grant, audience, func(root *os.Root, r windowRecord) error {
		err := writeWindow(root, r)
		// 记录改名成功但同步失败时也要停止服务，由启动恢复流程判定落盘结果。
		s.ready = false
		wake()
		if err != nil {
			return errors.Join(ErrWindowRecord, err)
		}
		return nil
	})
}

// acceptCommit 在初始化锁内复核候选。受理方持久化 switching 与证明核销后的同一份记录。
func (s *Window) acceptCommit(ctx context.Context, grant, audience string, accept func(*os.Root, windowRecord) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeOperation(grant, audience, func(root *os.Root, r windowRecord, now time.Time) error {
		if r.Phase != prepared {
			return ErrOperationState
		}
		if err := s.checkEmpty(ctx); err != nil {
			return err
		}
		status, err := s.preparedStatus(ctx, root, r)
		if err != nil {
			return err
		}
		if status.State != string(CandidateReadyToCommit) {
			return ErrOperationState
		}
		acceptedAt := s.now()
		if !r.open(acceptedAt) || r.Proof != nil && !acceptedAt.Before(r.Proof.Until) {
			return ErrOperationState
		}
		r.Phase, r.OIDC, r.Proof = switching, nil, nil
		r.SwitchRevision = status.revision
		return accept(root, r)
	})
}
