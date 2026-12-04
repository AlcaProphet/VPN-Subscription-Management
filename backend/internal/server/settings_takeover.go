package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/backup"
	"vpn-sub/internal/restore"
	"vpn-sub/internal/store"
)

func registerTakeover(engine *gin.Engine, takeover *restore.Takeover, backups *backup.Service, schedule *backup.ScheduleService, sessionMW, adminMW gin.HandlerFunc) {
	path := engine.Group("/api/admin/settings/recovery/takeover", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Next()
	}, sessionMW, adminMW)
	path.GET("", func(c *gin.Context) {
		status, err := takeover.Status(c.Request.Context())
		if err != nil {
			FailSanitized(c, http.StatusInternalServerError, "读取接管状态失败", err)
			return
		}
		plan, err := schedule.Settings(c.Request.Context())
		if err != nil {
			FailSanitized(c, http.StatusInternalServerError, "读取定时备份计划失败", err)
			return
		}
		OK(c, struct {
			restore.TakeoverStatus
			Directory backup.ArchiveDirectoryStatus `json:"backup_directory"`
			Schedule  backup.ScheduleSettings       `json:"backup_schedule"`
		}{TakeoverStatus: status, Directory: backups.ArchiveDirectory(""), Schedule: plan})
	})
	path.POST("", func(c *gin.Context) {
		var req struct {
			Confirm bool `json:"confirm"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || !req.Confirm {
			Fail(c, http.StatusBadRequest, "请确认旧站已停用相关任务或已下线")
			return
		}
		if err := takeover.Activate(c.Request.Context()); err != nil {
			FailSanitized(c, http.StatusInternalServerError, "后台任务接管失败", err)
			return
		}
		OK(c, gin.H{"state": store.RecoveryActive})
	})
}

func failTakeover(c *gin.Context, err error) bool {
	if !errors.Is(err, store.ErrTakeoverPending) {
		return false
	}
	takeoverConflict(c, gin.H{})
	return true
}

func takeoverConflict(c *gin.Context, data gin.H) {
	data["state"] = store.RecoveryPendingTakeover
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusConflict, Response{
		Code: http.StatusConflict, Message: store.ErrTakeoverPending.Error(),
		Data: data,
	})
}
