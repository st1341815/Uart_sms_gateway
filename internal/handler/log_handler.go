package handler

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// LogHandler 系统日志查看接口（只读）。
//
// 为什么挂在受 JWT 保护的路由组里，而不是独立端口对外：日志里有手机号、
// 内网 IP、设备 ID、模板内容，属于运维敏感面，和「备份恢复」同级——
// 它不该比备份更容易访问。
type LogHandler struct {
	logger *zap.Logger
	logs   *service.LogService
}

// NewLogHandler 创建日志 Handler
func NewLogHandler(logger *zap.Logger, logs *service.LogService) *LogHandler {
	return &LogHandler{logger: logger, logs: logs}
}

// List 查询日志
// GET /api/logs?level=WARN,ERROR&keyword=串口&limit=200
//
// level 用逗号分隔多选；keyword 匹配整行原始文本（大小写不敏感）。
// 结果最新的在前——排查时先看的是「刚才那次失败」。
func (h *LogHandler) List(c echo.Context) error {
	query := service.LogQuery{
		Keyword: strings.TrimSpace(c.QueryParam("keyword")),
	}
	if raw := c.QueryParam("level"); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if p := strings.ToUpper(strings.TrimSpace(part)); p != "" {
				query.Levels = append(query.Levels, p)
			}
		}
	}
	if raw := c.QueryParam("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			query.Limit = n
		}
	}

	result, err := h.logs.Query(query)
	if err != nil {
		// 读日志失败要连原因一起返回：打不开文件时（权限/路径配错）
		// 只说「查询失败」等于让人再 ssh 上去猜一遍。
		h.logger.Warn("读取日志文件失败", zap.Error(err), zap.String("path", h.logs.Path()))
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "读取日志文件失败：" + err.Error(),
		})
	}
	return c.JSON(http.StatusOK, result)
}

// Download 下载原始日志文件
// GET /api/logs/download
//
// 直接发原文件而不是把屏幕上这些行拼成文本：出问题时要发给别人看的
// 往往正是那些「解析失败、没显示出来」的行。
func (h *LogHandler) Download(c echo.Context) error {
	info := h.logs.Info()
	if !info.Exists {
		return c.JSON(http.StatusNotFound, map[string]string{
			"error": "日志文件不存在：" + info.Path,
		})
	}
	name := "sms.log"
	if idx := strings.LastIndex(info.Path, "/"); idx >= 0 && idx+1 < len(info.Path) {
		name = info.Path[idx+1:]
	}
	return c.Attachment(info.Path, name)
}
