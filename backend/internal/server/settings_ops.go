package server

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"vpn-sub/internal/dataclear"
)

// SettingsOpsHandler 运维端点处理器（结构体 Handler + 依赖注入）
type SettingsOpsHandler struct {
	clearSvc *dataclear.Service
}

// RegisterSettingsOpsRoutes 注册运维端点；面板端点叠加会话 + 管理员双中间件
func RegisterSettingsOpsRoutes(engine *gin.Engine, h *SettingsOpsHandler, sessionMW, adminMW gin.HandlerFunc) {
	g := engine.Group("/api/admin/settings", sessionMW, adminMW)
	g.POST("/clear_all", h.clearAll) // body: { confirm_word: "RESET" }
}

// clearAll 一键清空所有数据（确认词 RESET + 二次确认）
func (h *SettingsOpsHandler) clearAll(c *gin.Context) {
	var req struct {
		ConfirmWord string `json:"confirm_word" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, "参数校验失败")
		return
	}
	if err := h.clearSvc.ClearAll(c.Request.Context(), req.ConfirmWord); err != nil {
		if errors.Is(err, dataclear.ErrClearLifecycle) {
			FailSanitized(c, http.StatusServiceUnavailable, "邮件发送暂停失败，未执行清空，请稍后重试", err)
			return
		}
		Fail(c, http.StatusBadRequest, err.Error()) // 确认词不正确等
		return
	}
	OK(c, gin.H{"message": "系统已清空，私有备份和索引已保留，即将进入首次配置"})
}
