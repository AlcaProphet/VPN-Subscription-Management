package providertraffic

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// rotationCommitTimeout 是已收到的新 Refresh Token 的独立本地提交上限。
// 该提交不绑定手动请求的取消信号，避免浏览器取消后丢失已轮换的凭据。
const rotationCommitTimeout = 5 * time.Second

// cachedAccessToken 保存单个 V.PS 账号当前凭据修订对应的 Access Token。
type cachedAccessToken struct {
	revision  string
	token     string
	expiresAt time.Time
}

type accountSession struct {
	gate              chan struct{}
	users             int
	retired           bool
	token             cachedAccessToken
	uncertainRevision string
}

// accountSessionFor 为账号的当前及等候链保留同一个续期锁，调用方持有 mu。
func (c *Collector) accountSessionFor(id string) *accountSession {
	session := c.accounts[id]
	if session == nil {
		session = &accountSession{gate: make(chan struct{}, 1)}
		c.accounts[id] = session
	}
	return session
}

// syncAccountSessions 在持有 mu 时按账号的存续和凭据修订更新缓存。
func (c *Collector) syncAccountSessions(settings Settings) {
	for id, session := range c.accounts {
		revision, exists := settings.accountRevisions[id]
		session.retired = !exists
		if session.token.revision != revision {
			session.token = cachedAccessToken{}
		}
		if session.uncertainRevision != revision {
			session.uncertainRevision = ""
		}
		if !exists && session.users == 0 {
			delete(c.accounts, id)
		}
	}
}

// accountAccess 先等账号续期锁，再等待平台槽。轮换落库期间释放出站槽。
func (c *Collector) accountAccess(ctx context.Context, binding ProviderBinding, adapter *collectorProvider, check func() error) (string, func(), error) {
	c.mu.Lock()
	session := c.accountSessionFor(binding.AccountID)
	session.users++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		session.users--
		if session.retired && session.users == 0 {
			delete(c.accounts, binding.AccountID)
		}
		c.mu.Unlock()
	}()

	select {
	case session.gate <- struct{}{}:
		defer func() { <-session.gate }()
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}

	// 等资源槽后再检查 Access Token 的到期时间，槽位直接交给资源请求。
	if c.validToken(session, binding.accountRevision) != "" {
		release, err := adapter.reserve(ctx)
		if err != nil {
			return "", nil, err
		}
		if err := check(); err != nil {
			release()
			return "", nil, err
		}
		if access := c.validToken(session, binding.accountRevision); access != "" {
			return access, release, nil
		}
		release()
	}
	refresh, err := c.svc.loadAccountCredential(ctx, binding.AccountID, binding.accountRevision)
	if err != nil {
		return "", nil, err
	}
	release, err := adapter.reserve(ctx)
	if err != nil {
		return "", nil, err
	}
	finish, err := c.svc.store.Admission().Rotation(ctx)
	if err != nil {
		release()
		return "", nil, err
	}
	defer finish()
	if err := check(); err != nil {
		release()
		return "", nil, err
	}
	pair, err := adapter.refresh(ctx, refresh)
	release()
	if err != nil {
		var failure *UpstreamError
		if !errors.As(err, &failure) || failure.rotationUncertain {
			c.setUncertainRotation(session, binding.accountRevision)
		}
		return "", nil, err
	}
	commitCtx, cancel := rotationCommitContext(ctx)
	defer cancel()
	updated, err := c.svc.updateAccountCredential(commitCtx, binding.AccountID, binding.accountRevision, pair.Refresh)
	if err != nil {
		c.setUncertainRotation(session, binding.accountRevision)
		c.log.Warn("服务器流量续期结果未能入库", "provider", binding.Provider, "err", err)
		return "", nil, &UpstreamError{Category: collectionRotationUnsaved}
	}
	if !updated {
		return "", nil, ErrDiscarded
	}
	c.setUncertainRotation(session, "")
	// 新 Refresh Token 提交后，采集链再单独复核主机资格以查询资源。
	c.cacheToken(binding.AccountID, binding.accountRevision, pair.Token)
	return pair.Token, nil, nil
}

func (c *Collector) setUncertainRotation(session *accountSession, revision string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	session.uncertainRevision = revision
}

// CaptureSnapshotCredentialCheck 在续期排空后、复制 SQLite 之前固定待确认记录。
// 同时换证且已进入副本的新修订不受旧轮换失败影响。
func (c *Collector) CaptureSnapshotCredentialCheck() func(context.Context, *sql.DB) (bool, error) {
	c.mu.Lock()
	uncertain := make(map[string]string)
	for id, session := range c.accounts {
		if session.uncertainRevision != "" {
			uncertain[id] = session.uncertainRevision
		}
	}
	c.mu.Unlock()
	return func(ctx context.Context, db *sql.DB) (bool, error) {
		for id, revision := range uncertain {
			var exists bool
			err := db.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM provider_traffic_accounts WHERE id = ? AND credential_revision = ?
			)`, id, revision).Scan(&exists)
			if err != nil || exists {
				return exists, err
			}
		}
		return false, nil
	}
}

func (c *Collector) validToken(session *accountSession, revision string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached := session.token; cached.revision == revision && c.now().Before(cached.expiresAt) {
		return cached.token
	}
	return ""
}

func (c *Collector) cacheToken(id, revision, token string) {
	expiresAt, ok := accessTokenExpiry(token)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accountSessionFor(id).token = cachedAccessToken{revision: revision, token: token, expiresAt: expiresAt}
}

func (c *Collector) clearToken(id, revision, token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if session := c.accounts[id]; session != nil && session.token.revision == revision && session.token.token == token {
		session.token = cachedAccessToken{}
	}
}

// rotationCommitContext 为已解析的续期结果保留独立、最长 5 秒的提交机会。
// WithoutCancel 同时解除调用方取消、服务停止与请求截止时间的绑定，只保留上下文值。
func rotationCommitContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), rotationCommitTimeout)
}

// accessTokenExpiry 只解析 JWT 载荷中的数值 exp，不校验签名、不记录 Token。
// 无法取得有效到期时间时返回 false，调用方只在本轮使用该 Access Token。
func accessTokenExpiry(tokenString string) (time.Time, bool) {
	parts := strings.Split(tokenString, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp json.RawMessage `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, false
	}
	seconds, ok := parseFiniteNumber(claims.Exp)
	if !ok || seconds <= 0 || seconds > 1e12 {
		return time.Time{}, false
	}
	whole := int64(seconds)
	nanos := int64((seconds - float64(whole)) * float64(time.Second))
	return time.Unix(whole, nanos), true
}
