package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/auth"
	"vpn-sub/internal/backup"
	"vpn-sub/internal/log"
	"vpn-sub/internal/proxytrust"
	"vpn-sub/internal/setup"
)

const (
	backupsPath        = "/api/admin/settings/backups"
	backupDownloadName = "__Secure-vpn_backup_download"
	backupTicketTTL    = 60 * time.Second
	backupDownloadTime = 3 * time.Hour
)

type backupHandler struct {
	jobs    *backup.Jobs
	trust   *proxytrust.Policy
	tickets downloadTickets
}

type downloadTicket struct {
	session  string
	audience string
	expires  time.Time
}

type downloadTickets struct {
	mu      sync.Mutex
	entries map[[32]byte]downloadTicket
}

func (t *downloadTickets) issue(audience, session string, now time.Time) (string, time.Time, error) {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", time.Time{}, err
	}
	digest := sha256.Sum256(nonce[:])
	expires := now.Add(backupTicketTTL)
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, entry := range t.entries {
		if !now.Before(entry.expires) {
			delete(t.entries, id)
		}
	}
	t.entries[digest] = downloadTicket{session: session, audience: audience, expires: expires}
	return base64.RawURLEncoding.EncodeToString(nonce[:]), expires, nil
}

func (t *downloadTickets) consume(value, audience string, now time.Time) string {
	if len(value) != base64.RawURLEncoding.EncodedLen(32) {
		return ""
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil {
		return ""
	}
	id := sha256.Sum256(raw)
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[id]
	if !ok {
		return ""
	}
	if !now.Before(entry.expires) {
		delete(t.entries, id)
		return ""
	}
	if entry.audience != audience {
		return ""
	}
	delete(t.entries, id)
	return entry.session
}

func isBackupsPath(value string) bool {
	return value == backupsPath || strings.HasPrefix(value, backupsPath+"/")
}

func registerBackup(engine *gin.Engine, jobs *backup.Jobs, schedule *backup.ScheduleService, sessions *auth.Service, trust *proxytrust.Policy, mode string) {
	h := &backupHandler{jobs: jobs, trust: trust, tickets: downloadTickets{entries: make(map[[32]byte]downloadTicket)}}
	checkMode := func(c *gin.Context) {
		if mode != "prod" {
			backupFail(c, backup.ErrMode)
			c.Abort()
			return
		}
		c.Next()
	}
	g := engine.Group(backupsPath, sessions.SessionMiddleware(), auth.AdminMiddleware(), checkMode)
	g.POST("/jobs", h.submit)
	g.GET("/jobs", h.history(false))
	g.GET("/jobs/:id", h.job)
	g.GET("/artifacts", h.history(true))
	g.DELETE("/artifacts/:id", h.delete)
	g.POST("/artifacts/:id/download-ticket", h.issueTicket)
	registerBackupSchedule(g, schedule)
	engine.GET(backupsPath+"/artifacts/:id/download", sessions.SessionMiddlewareFrom(h.takeTicket), auth.AdminMiddleware(), checkMode, h.download)
}

func (h *backupHandler) submit(c *gin.Context) {
	var req struct {
		Mode     backup.Mode     `json:"mode"`
		Envelope backup.Envelope `json:"envelope"`
		Password string          `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			Fail(c, http.StatusRequestEntityTooLarge, "请求体过大")
		} else {
			Fail(c, http.StatusBadRequest, "备份请求参数无效")
		}
		return
	}
	if req.Mode == "" {
		req.Mode = backup.Online
	}
	if req.Envelope == "" {
		req.Envelope = backup.AgeV1
	}
	if req.Envelope == backup.AgeV1 {
		if err := auth.ValidatePassword(req.Password); err != nil {
			Fail(c, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		req.Password = ""
	}
	job, err := h.jobs.Submit(backup.JobRequest{Mode: req.Mode, Envelope: req.Envelope, Password: req.Password})
	if err != nil {
		backupFail(c, err)
		return
	}
	c.JSON(http.StatusAccepted, Response{Code: 0, Data: job})
}

func (h *backupHandler) history(artifacts bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		history, err := h.jobs.History(c.Request.Context())
		if err != nil {
			backupFail(c, err)
			return
		}
		data := gin.H{"list": history.Jobs, "total": len(history.Jobs)}
		if artifacts {
			data["list"], data["total"] = history.Artifacts, len(history.Artifacts)
		}
		if history.Diagnostic != "" {
			data["diagnostic"] = history.Diagnostic
		}
		if !history.LastPublishedAt.IsZero() {
			data["last_published_at"] = history.LastPublishedAt
		}
		OK(c, data)
	}
}

func (h *backupHandler) job(c *gin.Context) {
	job, err := h.jobs.Job(c.Request.Context(), c.Param("id"))
	if err != nil {
		backupFail(c, err)
		return
	}
	OK(c, job)
}

func (h *backupHandler) delete(c *gin.Context) {
	if err := h.jobs.Delete(c.Request.Context(), c.Param("id")); err != nil {
		backupFail(c, err)
		return
	}
	OK(c, nil)
}

// downloadBinding 将票据限定到浏览器实际 HTTPS 入口（含可信代理前缀）及附件路径。
func (h *backupHandler) downloadBinding(c *gin.Context) (string, string, bool) {
	r := c.Request
	trusted := h.trust != nil && h.trust.Trusted(r.RemoteAddr)
	origin, err := url.Parse(setup.DeriveFrontendURL(r, trusted))
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" {
		return "", "", false
	}
	origin.Host = strings.ToLower(origin.Host)
	if origin.Port() == "443" {
		origin.Host = strings.TrimSuffix(origin.Host, ":443")
	}
	base := origin.String()
	switch values := r.Header.Values("Origin"); {
	case len(values) > 1, len(values) == 1 && values[0] != base:
		return "", "", false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return "", "", false
	}
	prefix, valid := forwardedAppPrefix(r, h.trust)
	if !valid {
		return "", "", false
	}
	path := prefix + backupsPath + "/artifacts/" + c.Param("id") + "/download"
	return base + path, path, true
}

func (h *backupHandler) issueTicket(c *gin.Context) {
	audience, path, ok := h.downloadBinding(c)
	if !ok {
		Fail(c, http.StatusForbidden, "下载交接须使用同源 HTTPS 入口")
		return
	}
	if err := h.jobs.Downloadable(c.Request.Context(), c.Param("id")); err != nil {
		backupFail(c, err)
		return
	}
	session := strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
	value, expires, err := h.tickets.issue(audience, session, time.Now())
	if err != nil {
		backupFail(c, err)
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{Name: backupDownloadName, Value: value, Path: path,
		Expires: expires, MaxAge: int(backupTicketTTL.Seconds()), Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	OK(c, gin.H{"download_url": path, "expires_at": expires})
}

func (h *backupHandler) takeTicket(c *gin.Context) string {
	audience, path, ok := h.downloadBinding(c)
	cookies := c.Request.CookiesNamed(backupDownloadName)
	if !ok || len(cookies) != 1 {
		return ""
	}
	session := h.tickets.consume(cookies[0].Value, audience, time.Now())
	if session != "" {
		http.SetCookie(c.Writer, &http.Cookie{Name: backupDownloadName, Path: path, MaxAge: -1,
			Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	}
	return session
}

func (h *backupHandler) download(c *gin.Context) {
	a, f, release, err := h.jobs.OpenDownload(c.Request.Context(), c.Param("id"))
	if err != nil {
		backupFail(c, err)
		return
	}
	lg := log.FromContext(c.Request.Context())
	defer func() {
		if err := release(); err != nil {
			lg.Warn("关闭备份下载失败", "artifact_id", a.ID, "err", err)
		}
	}()
	if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(backupDownloadTime)); err != nil {
		// 不支持独立期限的 writer 继续受服务端原传输期限限制。
	}
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", `attachment; filename="`+a.FileName+`"`)
	c.Header("Content-Length", strconv.FormatInt(a.Size, 10))
	c.Status(http.StatusOK)
	if _, err := io.CopyN(c.Writer, f, a.Size); err != nil {
		lg.Debug("备份下载传输中断", "artifact_id", a.ID, "err", err)
	}
}

func backupFail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, backup.ErrJobMissing):
		Fail(c, http.StatusNotFound, backup.ErrJobMissing.Error())
	case errors.Is(err, backup.ErrArtifactMissing):
		Fail(c, http.StatusNotFound, backup.ErrArtifactMissing.Error())
	case errors.Is(err, backup.ErrBusy), errors.Is(err, backup.ErrDownloadActive):
		Fail(c, http.StatusConflict, err.Error())
	case errors.Is(err, backup.ErrMode):
		Fail(c, http.StatusForbidden, backup.ErrMode.Error())
	case errors.Is(err, backup.ErrInvalidMode), errors.Is(err, backup.ErrArchiveInvalid), errors.Is(err, backup.ErrArchivePassword):
		Fail(c, http.StatusBadRequest, err.Error())
	case errors.Is(err, backup.ErrInsufficientSpace):
		FailSanitized(c, http.StatusServiceUnavailable, backup.PublicError(err), err)
	case errors.Is(err, backup.ErrArtifactStorage), errors.Is(err, backup.ErrStopped):
		FailSanitized(c, http.StatusServiceUnavailable, backup.ErrArtifactStorage.Error(), err)
	default:
		FailSanitized(c, http.StatusInternalServerError, "备份操作失败，请查看服务日志", err)
	}
}
