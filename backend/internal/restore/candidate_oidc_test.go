package restore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vpn-sub/internal/config"
	"vpn-sub/internal/oidc"
	"vpn-sub/internal/store"
	"vpn-sub/migrations"
)

func TestRestoreOIDCProofLifecycle(t *testing.T) {
	ctx := t.Context()
	w, grant, now := newOIDCWindowFixture(t)
	checkState := func(w *Window, state CandidateState) Status {
		t.Helper()
		got, err := w.Status(ctx, grant.Value, testAudience)
		must(t, err)
		if got.State != string(state) {
			t.Fatalf("候选状态 %q，预期 %q: %+v", got.State, state, got)
		}
		return got
	}
	checkState(w, CandidateNeedsOIDC)
	if err := w.CheckCommit(ctx, grant.Value, testAudience); !errors.Is(err, ErrOperationState) {
		t.Fatalf("无证明可提交: %v", err)
	}
	root, err := openControl(w.dataDir, false)
	must(t, err)
	r, err := readWindow(root)
	must(t, err)
	p, err := openPrepared(root, r)
	must(t, err)
	db := filepath.Join(p.Root().Name(), "app.db")
	must(t, p.Close())
	must(t, root.Close())
	before, err := os.ReadFile(db)
	must(t, err)

	for _, subject := range []string{"ordinary", "disabled-admin", "pending-admin", "unbound"} {
		state, browser := seedRestoreAttempt(t, w, grant)
		attempt, _, err := w.claimOIDC(ctx, testAudience, browser, state)
		must(t, err)
		must(t, w.finishOIDC(ctx, testAudience, attempt, subject))
		if got := checkState(w, CandidateNeedsOIDC); got.Error != ErrOIDCLogin.Error() {
			t.Fatalf("%q 缺失安全提示: %+v", subject, got)
		}
	}
	state, browser := seedRestoreAttempt(t, w, grant)
	w = reopenTestWindow(w)
	if _, _, err := w.claimOIDC(ctx, "https://other.example.org", browser, state); !errors.Is(err, ErrOIDCState) {
		t.Fatalf("跨入口领取 state: %v", err)
	}
	if _, _, err := w.claimOIDC(ctx, testAudience, strings.Repeat("a", 43), state); !errors.Is(err, ErrOIDCState) {
		t.Fatalf("跨浏览器领取 state: %v", err)
	}
	attempt, _, err := w.claimOIDC(ctx, testAudience, browser, state)
	must(t, err)
	if _, _, err := w.claimOIDC(ctx, testAudience, browser, state); !errors.Is(err, ErrOIDCState) {
		t.Fatalf("重复领取 state: %v", err)
	}
	must(t, w.finishOIDC(ctx, testAudience, attempt, "synthetic-bound-admin"))
	w = reopenTestWindow(w)
	checkState(w, CandidateReadyToCommit)
	after, err := os.ReadFile(db)
	must(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("候选验证改动了候选数据库")
	}
	if err := w.CheckCommit(ctx, grant.Value, testAudience); !errors.Is(err, ErrSwitchUnavailable) {
		t.Fatalf("未接入切换时应保留已验证状态: %v", err)
	}
	checkState(w, CandidateReadyToCommit)
	*now = now.Add(oidcProofTTL)
	checkState(w, CandidateNeedsOIDC)

	completeTestProof(t, w, grant)
	must(t, w.Adjust(ctx, grant.Value, testAudience, config.RestoreAddressChange{FrontendURL: "https://restore.example.org:443/vpn"}))
	checkState(w, CandidateNeedsOIDC)

	completeTestProof(t, w, grant)
	must(t, store.UpdateCandidateSQLite(ctx, db, func(ctx context.Context, st *store.Store) error {
		return config.NewService(st, w.log).Set(ctx, config.KeyOidcFlowEpoch, "replacement-epoch")
	}))
	checkState(w, CandidateNeedsOIDC)

	state, browser = seedRestoreAttempt(t, w, grant)
	*now = now.Add(oidcStateTTL)
	if _, _, err := w.claimOIDC(ctx, testAudience, browser, state); !errors.Is(err, ErrOIDCState) {
		t.Fatalf("过期 state 仍可领取: %v", err)
	}

	completeTestProof(t, w, grant)
	must(t, w.acceptCommit(ctx, grant.Value, testAudience, writeWindow))
	got, err := w.Status(ctx, grant.Value, testAudience)
	must(t, err)
	if got.State != string(switching) {
		t.Fatalf("受理后状态: %+v", got)
	}
	if err := w.acceptCommit(ctx, grant.Value, testAudience, func(*os.Root, windowRecord) error {
		t.Fatal("重复提交进入持久切换")
		return nil
	}); !errors.Is(err, ErrOperationAuth) {
		t.Fatalf("重复提交: %v", err)
	}
}

func TestRestoreOIDCReauthorizationDuringCallback(t *testing.T) {
	ctx := t.Context()
	w, grant, _ := newOIDCWindowFixture(t)
	state, browser := seedRestoreAttempt(t, w, grant)
	attempt, _, err := w.claimOIDC(ctx, testAudience, browser, state)
	must(t, err)
	code, err := w.command(ctx, "reauthorize")
	must(t, err)
	grant, err = w.Authorize(ctx, code, testAudience, "operator")
	must(t, err)
	if err := w.finishOIDC(ctx, testAudience, attempt, "synthetic-bound-admin"); !errors.Is(err, ErrOIDCState) {
		t.Fatalf("撤销旧授权后仍接受在途回调: %v", err)
	}
	completeTestProof(t, w, grant)
}

func newOIDCWindowFixture(t *testing.T) (*Window, Grant, *time.Time) {
	t.Helper()
	ctx := t.Context()
	source, cfg, dir := newRestoreSource(t, migrations.FS)
	must(t, cfg.Set(ctx, config.KeyFrontendURL, testAudience))
	setOIDCOnlyFixture(t, source, cfg, "")
	execFixture(t, source, `INSERT INTO users(username, oidc_subject, role, user_source, status) VALUES
		('ordinary', 'ordinary', 'user', 'oidc', 'active'),
		('disabled', 'disabled-admin', 'admin', 'oidc', 'disabled'),
		('pending', 'pending-admin', 'admin', 'oidc', 'pending')`)
	payload := prepareRetryArchiveBytes(t, source, dir)
	w, _ := newWindowTarget(t, t.TempDir())
	now := time.Now().UTC()
	w.now = func() time.Time { return now }
	code, err := w.command(ctx, "open")
	must(t, err)
	grant, err := w.Authorize(ctx, code, testAudience, "operator")
	must(t, err)
	must(t, w.Upload(ctx, grant.Value, testAudience, "operator", int64(len(payload)), "",
		func(context.Context) (io.Reader, func()) { return bytes.NewReader(payload), func() {} }))
	return w, grant, &now
}

func seedRestoreAttempt(t *testing.T, w *Window, grant Grant) (string, string) {
	t.Helper()
	ctx := t.Context()
	rec, err := oidc.NewAuthorizationState()
	must(t, err)
	state := OIDCStatePrefix + rec.State
	browser, err := newSecret()
	must(t, err)
	must(t, w.oidcOperation(grant.Value, testAudience, func(root *os.Root, r windowRecord, now time.Time) error {
		candidate, err := w.oidcCandidate(ctx, root, r)
		if err != nil {
			return err
		}
		r.Proof = nil
		r.OIDC = &oidcAttempt{oidcRevision: candidate.oidcRevision, State: r.digest("oidc-state", state),
			Browser: r.digest("oidc-browser", browser), Nonce: rec.Nonce, Verifier: rec.CodeVerifier,
			Issuer: r.digest("test-issuer", ""), Until: now.Add(oidcStateTTL)}
		return writeWindow(root, r)
	}))
	return state, browser
}

func completeTestProof(t *testing.T, w *Window, grant Grant) {
	t.Helper()
	state, browser := seedRestoreAttempt(t, w, grant)
	attempt, _, err := w.claimOIDC(t.Context(), testAudience, browser, state)
	must(t, err)
	must(t, w.finishOIDC(t.Context(), testAudience, attempt, "synthetic-bound-admin"))
}
