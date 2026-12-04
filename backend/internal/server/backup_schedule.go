package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/backup"
)

func registerBackupSchedule(group *gin.RouterGroup, schedule *backup.ScheduleService) {
	status := func(c *gin.Context) {
		value, err := schedule.Status(c.Request.Context())
		if err != nil {
			backupFail(c, err)
			return
		}
		OK(c, value)
	}
	group.GET("/schedule", status)
	group.PUT("/schedule", func(c *gin.Context) {
		var req struct {
			backup.ScheduleUpdate
			Enabled *bool `json:"enabled"`
		}
		if !bindSchedule(c, &req) {
			return
		}
		if req.Enabled == nil {
			Fail(c, http.StatusBadRequest, "请指定是否启用定时备份")
			return
		}
		req.ScheduleUpdate.Enabled = *req.Enabled
		if err := schedule.Save(c.Request.Context(), req.ScheduleUpdate); err != nil {
			switch {
			case errors.Is(err, backup.ErrScheduleInput):
				Fail(c, http.StatusBadRequest, err.Error())
			case errors.Is(err, backup.ErrScheduleUnconfigured):
				Fail(c, http.StatusConflict, backup.ErrScheduleUnconfigured.Error())
			default:
				backupFail(c, err)
			}
			return
		}
		status(c)
	})
	group.POST("/schedule/preview", func(c *gin.Context) {
		var req struct {
			Cron     string `json:"cron"`
			Timezone string `json:"timezone"`
		}
		if !bindSchedule(c, &req) {
			return
		}
		times, err := schedule.Preview(req.Cron, req.Timezone)
		if err != nil {
			Fail(c, http.StatusBadRequest, err.Error())
			return
		}
		OK(c, gin.H{"times": times})
	})
}

func bindSchedule(c *gin.Context, req any) bool {
	if err := c.ShouldBindJSON(req); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			Fail(c, http.StatusRequestEntityTooLarge, "请求体过大")
		} else {
			Fail(c, http.StatusBadRequest, "定时备份请求参数无效")
		}
		return false
	}
	return true
}
