package handler

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/dushixiang/uart_sms_forwarder/internal/middleware"
	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// BackupScheduleHandler 定时备份与远端存储 API
type BackupScheduleHandler struct {
	logger  *zap.Logger
	service *service.BackupScheduleService
	account *service.AccountService
}

func NewBackupScheduleHandler(
	logger *zap.Logger,
	scheduleService *service.BackupScheduleService,
	accountService *service.AccountService,
) *BackupScheduleHandler {
	return &BackupScheduleHandler{
		logger:  logger,
		service: scheduleService,
		account: accountService,
	}
}

// GetSchedule 读取定时备份配置
// GET /api/backup/schedule
func (h *BackupScheduleHandler) GetSchedule(c echo.Context) error {
	cfg, err := h.service.ViewConfig(c.Request().Context())
	if err != nil {
		h.logger.Error("读取定时备份配置失败", zap.Error(err))
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "读取定时备份配置失败"})
	}
	return c.JSON(http.StatusOK, cfg)
}

// SaveSchedule 保存定时备份配置
// PUT /api/backup/schedule
func (h *BackupScheduleHandler) SaveSchedule(c echo.Context) error {
	var cfg service.BackupScheduleConfig
	if err := c.Bind(&cfg); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "请求内容无法解析"})
	}
	if err := h.service.SaveConfig(c.Request().Context(), &cfg); err != nil {
		h.logger.Warn("保存定时备份配置失败", zap.Error(err))
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	view, err := h.service.ViewConfig(c.Request().Context())
	if err != nil {
		return c.JSON(http.StatusOK, map[string]any{"message": "已保存"})
	}
	return c.JSON(http.StatusOK, map[string]any{"message": "已保存", "config": view})
}

// RunNow 立即执行一次备份（手动触发）
// POST /api/backup/schedule/run
func (h *BackupScheduleHandler) RunNow(c echo.Context) error {
	username := middleware.GetUsername(c)
	record, err := h.service.RunOnce(c.Request().Context(), "manual")
	if err != nil {
		h.logger.Warn("手动备份失败", zap.String("user", username), zap.Error(err))
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	h.logger.Info("用户手动触发备份",
		zap.String("user", username),
		zap.String("file", record.FileName),
		zap.Bool("success", record.Success),
		zap.Int("targets", len(record.Targets)))
	return c.JSON(http.StatusOK, record)
}

// TestTarget 测试存储目标连通性
// POST /api/backup/target/test
func (h *BackupScheduleHandler) TestTarget(c echo.Context) error {
	var target service.BackupTarget
	if err := c.Bind(&target); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "请求内容无法解析"})
	}
	if err := h.service.TestTarget(c.Request().Context(), target); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]string{"message": "连接成功"})
}

// ListRemote 列出某个目标上的备份
// GET /api/backup/remote?targetId=xxx
func (h *BackupScheduleHandler) ListRemote(c echo.Context) error {
	targetID := c.QueryParam("targetId")
	if targetID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "缺少 targetId"})
	}
	objects, err := h.service.ListRemote(c.Request().Context(), targetID)
	if err != nil {
		h.logger.Warn("列出远端备份失败", zap.String("targetId", targetID), zap.Error(err))
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]any{"items": objects})
}

// DownloadRemote 下载远端的一个备份
// GET /api/backup/remote/download?targetId=xxx&name=yyy.zip
func (h *BackupScheduleHandler) DownloadRemote(c echo.Context) error {
	targetID := c.QueryParam("targetId")
	name := c.QueryParam("name")
	data, err := h.service.DownloadRemote(c.Request().Context(), targetID, name)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	c.Response().Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	c.Response().Header().Set("Content-Length", strconv.Itoa(len(data)))
	return c.Blob(http.StatusOK, "application/zip", data)
}

// DeleteRemote 删除远端的一个备份
// DELETE /api/backup/remote?targetId=xxx&name=yyy.zip
func (h *BackupScheduleHandler) DeleteRemote(c echo.Context) error {
	targetID := c.QueryParam("targetId")
	name := c.QueryParam("name")
	if err := h.service.DeleteRemote(c.Request().Context(), targetID, name); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]string{"message": "已删除"})
}

type remoteRestoreRequest struct {
	TargetID        string `json:"targetId"`
	Name            string `json:"name"`
	Password        string `json:"password"`
	RestoreDatabase *bool  `json:"restoreDatabase"`
	RestoreConfig   bool   `json:"restoreConfig"`
}

// RestoreRemote 直接从远端备份恢复
// POST /api/backup/remote/restore
func (h *BackupScheduleHandler) RestoreRemote(c echo.Context) error {
	username := middleware.GetUsername(c)

	var payload remoteRestoreRequest
	if err := c.Bind(&payload); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "请求内容无法解析"})
	}
	if strings.TrimSpace(payload.TargetID) == "" || strings.TrimSpace(payload.Name) == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "缺少存储目标或备份文件名"})
	}
	if err := h.verifyPassword(c, username, payload.Password); err != nil {
		return c.JSON(http.StatusForbidden, map[string]string{"error": err.Error()})
	}

	restoreDatabase := true
	if payload.RestoreDatabase != nil {
		restoreDatabase = *payload.RestoreDatabase
	}

	result, err := h.service.RestoreFromRemote(c.Request().Context(), payload.TargetID, payload.Name, service.RestoreOptions{
		RestoreDatabase: restoreDatabase,
		RestoreConfig:   payload.RestoreConfig,
	})
	if err != nil {
		h.logger.Error("从远端备份恢复失败",
			zap.String("user", username),
			zap.String("name", payload.Name),
			zap.Error(err))
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}

	h.logger.Info("用户从远端备份恢复数据",
		zap.String("user", username),
		zap.String("name", payload.Name),
		zap.Bool("database", restoreDatabase),
		zap.Bool("config", payload.RestoreConfig))

	return c.JSON(http.StatusOK, result)
}

// ListRuns 执行历史
// GET /api/backup/runs
func (h *BackupScheduleHandler) ListRuns(c echo.Context) error {
	records, err := h.service.ListRuns(c.Request().Context())
	if err != nil {
		h.logger.Error("读取备份执行历史失败", zap.Error(err))
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "读取执行历史失败"})
	}
	return c.JSON(http.StatusOK, map[string]any{"items": records})
}

// verifyPassword 破坏性操作要求二次输入当前账号密码
func (h *BackupScheduleHandler) verifyPassword(c echo.Context, username, password string) error {
	if h.account == nil || !h.account.GetAuthConfig().PasswordEnabled {
		return nil
	}
	if username == "" {
		return errors.New("无法识别当前登录用户，请重新登录后再试")
	}
	if password == "" {
		return errors.New("请输入当前账号密码以确认恢复操作")
	}
	if err := h.account.ValidateCredentials(c.Request().Context(), username, password); err != nil {
		return errors.New("密码错误，恢复操作已取消")
	}
	return nil
}
