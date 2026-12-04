package restore

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"time"

	"vpn-sub/internal/config"
	"vpn-sub/internal/oidc"
	"vpn-sub/internal/store"
	"vpn-sub/internal/user"
)

const (
	OIDCStatePrefix = "restore."
	oidcStateTTL    = 10 * time.Minute
	oidcProofTTL    = 5 * time.Minute
	oidcTimeout     = 25 * time.Second
)

var (
	ErrOIDCEntry = errors.New("请从 OIDC 回调对应的 HTTPS 站点入口重新授权同一恢复操作")
	ErrOIDCState = errors.New("候选登录已失效，请从恢复页面重新发起")
	ErrOIDCLogin = errors.New("候选登录验证失败，请使用原活跃管理员账号，检查 OIDC 设置后重试")
)

type oidcRevision struct {
	Revision string `json:"revision"`
	Config   string `json:"config_digest"`
}

func (r oidcRevision) valid() bool {
	return validID(r.Revision) && validDigest(r.Config)
}

type oidcAttempt struct {
	oidcRevision
	State    string    `json:"state_digest"`
	Browser  string    `json:"browser_digest,omitempty"`
	Verifier string    `json:"verifier,omitempty"`
	Nonce    string    `json:"nonce,omitempty"`
	Issuer   string    `json:"issuer_digest"`
	Until    time.Time `json:"until"`
}

func (a oidcAttempt) valid(until time.Time) bool {
	if !a.oidcRevision.valid() || !validDigest(a.State) || !validDigest(a.Issuer) ||
		a.Until.IsZero() || a.Until.After(until) {
		return false
	}
	if a.Browser == "" {
		return a.Verifier == "" && a.Nonce == ""
	}
	return validDigest(a.Browser) && len(a.Verifier) == 43 && len(a.Nonce) == 43
}

type oidcProof struct {
	oidcRevision
	Until time.Time `json:"until"`
}

type oidcCandidate struct {
	oidcRevision
	flow     oidc.RestoreFlow
	callback string
}

// OIDCStart 仅返回授权地址和对应浏览器的短期 Cookie。
type OIDCStart struct {
	AuthorizationURL string
	Browser          Grant
}

// StartOIDC 从指定候选读取协议配置，在网络请求后重新确认授权与候选修订。
func (s *Window) StartOIDC(ctx context.Context, grant, audience string) (OIDCStart, error) {
	ctx, cancel := context.WithTimeout(ctx, oidcTimeout)
	defer cancel()
	var candidate oidcCandidate
	err := s.oidcOperation(grant, audience, func(root *os.Root, r windowRecord, _ time.Time) error {
		var err error
		candidate, err = s.oidcCandidate(ctx, root, r)
		return err
	})
	if err != nil {
		return OIDCStart{}, err
	}
	rec, err := oidc.NewAuthorizationState()
	if err != nil {
		return OIDCStart{}, err
	}
	browser, err := newSecret()
	if err != nil {
		return OIDCStart{}, err
	}
	rec.State = OIDCStatePrefix + rec.State
	rec.RedirectURI = candidate.callback
	authURL, issuer, err := s.oidc.StartRestore(ctx, candidate.flow, rec)
	if err != nil {
		return OIDCStart{}, ErrOIDCLogin
	}
	var until time.Time
	err = s.oidcOperation(grant, audience, func(root *os.Root, r windowRecord, _ time.Time) error {
		current, err := s.oidcCandidate(ctx, root, r)
		if err != nil {
			return err
		}
		if candidate.oidcRevision != current.oidcRevision {
			return ErrOIDCState
		}
		now := s.now()
		if !r.open(now) {
			return ErrOperationAuth
		}
		until = minTime(now.Add(oidcStateTTL), r.Until)
		r.Proof, r.Failure = nil, ""
		r.OIDC = &oidcAttempt{oidcRevision: candidate.oidcRevision, State: r.digest("oidc-state", rec.State),
			Browser: r.digest("oidc-browser", browser), Verifier: rec.CodeVerifier, Nonce: rec.Nonce, Issuer: issuer, Until: until}
		return writeWindow(root, r)
	})
	if err != nil {
		return OIDCStart{}, err
	}
	return OIDCStart{AuthorizationURL: authURL, Browser: Grant{Value: browser, Until: until}}, nil
}

func (s *Window) oidcOperation(grant, audience string, fn func(*os.Root, windowRecord, time.Time) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeOperation(grant, audience, fn)
}

// CompleteOIDC 原子领取浏览器流程。网络请求结束后，仅同一代的在途验证可保存证明。
// 返回 nil 表示结果已记录，可跳回有独立授权的 Setup 页面查询。
func (s *Window) CompleteOIDC(ctx context.Context, audience, browser, state, responseIssuer, code string) error {
	if s.mode != "prod" || len(browser) != 43 || !strings.HasPrefix(state, OIDCStatePrefix) || len(state) != len(OIDCStatePrefix)+43 {
		return ErrOIDCState
	}
	ctx, cancel := context.WithTimeout(ctx, oidcTimeout)
	defer cancel()
	attempt, candidate, err := s.claimOIDC(ctx, audience, browser, state)
	if err != nil {
		return err
	}
	var subject string
	if code != "" {
		rec := oidc.StateRecord{CodeVerifier: attempt.Verifier, Nonce: attempt.Nonce, RedirectURI: candidate.callback}
		subject, err = s.oidc.ExchangeRestore(ctx, candidate.flow, rec, attempt.Issuer, responseIssuer, code)
		if err != nil {
			subject = ""
		}
	}
	return s.finishOIDC(ctx, audience, attempt, subject)
}

func (s *Window) claimOIDC(ctx context.Context, audience, browser, state string) (oidcAttempt, oidcCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var attempt oidcAttempt
	var candidate oidcCandidate
	err := s.withRecord(func(root *os.Root, r windowRecord, now time.Time) error {
		if !r.open(now) || r.Phase != prepared || r.Audience != audience || r.OIDC == nil ||
			!now.Before(r.OIDC.Until) || !r.matches(r.OIDC.State, "oidc-state", state) ||
			!r.matches(r.OIDC.Browser, "oidc-browser", browser) {
			return ErrOIDCState
		}
		var err error
		candidate, err = s.oidcCandidate(ctx, root, r)
		if err != nil {
			return err
		}
		if r.OIDC.oidcRevision != candidate.oidcRevision || !s.now().Before(r.OIDC.Until) {
			return ErrOIDCState
		}
		attempt = *r.OIDC
		r.OIDC.Browser, r.OIDC.Nonce, r.OIDC.Verifier = "", "", ""
		return writeWindow(root, r)
	})
	return attempt, candidate, err
}

func (s *Window) finishOIDC(ctx context.Context, audience string, attempt oidcAttempt, subject string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withRecord(func(root *os.Root, r windowRecord, now time.Time) error {
		if !r.open(now) || r.Phase != prepared || r.Audience != audience || r.OIDC == nil ||
			r.OIDC.State != attempt.State || r.OIDC.Browser != "" || !now.Before(r.OIDC.Until) {
			return ErrOIDCState
		}
		matched := false
		if subject != "" {
			err := s.readPrepared(ctx, root, r, func(ctx context.Context, st *store.Store, tx *sql.Tx, cfg *config.Service) error {
				current, err := readOIDCCandidate(ctx, tx, cfg, r)
				if err != nil {
					return err
				}
				if current.oidcRevision != attempt.oidcRevision {
					return ErrOIDCState
				}
				matched, err = oidc.IsRestoreAdminTx(ctx, tx, user.NewService(st, cfg, s.log), subject)
				return err
			})
			if err != nil {
				return err
			}
		}
		now = s.now()
		if !now.Before(attempt.Until) {
			return ErrOIDCState
		}
		r.OIDC = nil
		r.Failure = ErrOIDCLogin.Error()
		if matched {
			r.Failure = ""
			r.Proof = &oidcProof{oidcRevision: attempt.oidcRevision, Until: minTime(now.Add(oidcProofTTL), r.Until)}
		}
		return writeWindow(root, r)
	})
}

func (s *Window) oidcCandidate(ctx context.Context, root *os.Root, r windowRecord) (oidcCandidate, error) {
	if r.Phase != prepared || r.Candidate.Local || !r.Candidate.OIDC {
		return oidcCandidate{}, ErrOperationState
	}
	var candidate oidcCandidate
	err := s.readPrepared(ctx, root, r, func(ctx context.Context, _ *store.Store, tx *sql.Tx, cfg *config.Service) error {
		var err error
		candidate, err = readOIDCCandidate(ctx, tx, cfg, r)
		return err
	})
	return candidate, err
}

func readOIDCCandidate(ctx context.Context, tx *sql.Tx, cfg *config.Service, r windowRecord) (oidcCandidate, error) {
	addresses, err := cfg.GetRestoreAddressesTx(ctx, tx, true)
	if err != nil {
		return oidcCandidate{}, err
	}
	if base := oidcAudience(addresses.LoginBaseURL); base == "" || base != r.Audience {
		return oidcCandidate{}, ErrOIDCEntry
	}
	revision, err := readAuthRevision(ctx, tx, cfg)
	if err != nil {
		return oidcCandidate{}, err
	}
	flow, err := oidc.ReadRestoreFlowTx(ctx, tx, cfg)
	if err != nil {
		return oidcCandidate{}, ErrOIDCLogin
	}
	local, err := cfg.GetTx(ctx, tx, config.KeyAllowLocalLogin)
	if err != nil {
		return oidcCandidate{}, err
	}
	digest := r.digest("oidc-config", strings.Join([]string{flow.Fingerprint, addresses.FrontendURL, addresses.CallbackURL, local}, "\x00"))
	return oidcCandidate{oidcRevision: oidcRevision{Revision: revision, Config: digest}, flow: flow, callback: addresses.CallbackURL}, nil
}

func oidcAudience(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return ""
	}
	u.Host = strings.ToLower(u.Host)
	if u.Port() == "443" {
		u.Host = strings.TrimSuffix(u.Host, ":443")
	}
	return u.String()
}
