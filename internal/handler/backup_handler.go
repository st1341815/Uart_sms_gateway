package handler

import (
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/dushixiang/uart_sms_forwarder/internal/middleware"
	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// BackupHandler 备份与恢复 API
//
// 与单设备版（forwarder）共用同一套备份格式（meta.json 里的 app 标识同为
// uart_sms_forwarder），因此两个版本的备份包可以互相恢复：
//   - forwarder 备份 → gateway 恢复：只恢复 3 张共有表，凭据/Key/模板保持当前值
//   - gateway 备份 → forwarder 恢复：同上，多出的 4 张表被忽略
type BackupHandler struct {
	logger   *zap.Logger
	service  *service.BackupService
	account  *service.AccountService
	property *service.PropertyService
}

func NewBackupHandler(
	logger *zap.Logger,
	backupService *service.BackupService,
	accountService *service.AccountService,
	propertyService *service.PropertyService,
) *BackupHandler {
	return &BackupHandler{
		logger:   logger,
		service:  backupService,
		account:  accountService,
		property: propertyService,
	}
}

// Export 导出备份包
// GET /api/backup/export?includeConfig=true&note=xxx
func (h *BackupHandler) Export(c echo.Context) error {
	includeConfig := c.QueryParam("includeConfig") != "false"
	note := c.QueryParam("note")

	result, err := h.service.Export(c.Request().Context(), includeConfig, note)
	if err != nil {
		h.logger.Error("导出备份失败", zap.Error(err))
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "导出备份失败：" + err.Error(),
		})
	}

	c.Response().Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, result.FileName))
	c.Response().Header().Set("Content-Length", strconv.Itoa(len(result.Data)))
	return c.Blob(http.StatusOK, "application/zip", result.Data)
}

// Inspect 预检备份包（不修改数据）
// POST /api/backup/inspect
func (h *BackupHandler) Inspect(c echo.Context) error {
	h.limitBody(c)
	zipPath, cleanup, err := h.receiveUpload(c)
	if err != nil {
		return h.badRequest(c, err)
	}
	defer cleanup()

	inspect, err := h.service.Inspect(c.Request().Context(), zipPath)
	if err != nil {
		h.logger.Warn("备份预检失败", zap.Error(err))
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}

	return c.JSON(http.StatusOK, inspect)
}

// Restore 从备份包恢复
// POST /api/backup/restore
func (h *BackupHandler) Restore(c echo.Context) error {
	username := middleware.GetUsername(c)
	// 先限制请求体，再解析表单，避免超大文件撑爆内存
	h.limitBody(c)

	if err := h.verifyPassword(c, username); err != nil {
		return c.JSON(http.StatusForbidden, map[string]string{"error": err.Error()})
	}

	zipPath, cleanup, err := h.receiveUpload(c)
	if err != nil {
		return h.badRequest(c, err)
	}
	defer cleanup()

	options := service.RestoreOptions{
		RestoreDatabase: c.FormValue("restoreDatabase") != "false",
		RestoreConfig:   c.FormValue("restoreConfig") == "true",
	}

	result, err := h.service.Restore(c.Request().Context(), zipPath, options)
	if err != nil {
		h.logger.Error("恢复备份失败", zap.String("user", username), zap.Error(err))
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}

	// 恢复后清空配置缓存，避免继续读到旧的通知渠道/SIM 通知开关
	if options.RestoreDatabase && h.property != nil {
		h.property.InvalidateCache()
	}

	h.logger.Info("用户从备份恢复数据",
		zap.String("user", username),
		zap.Bool("database", options.RestoreDatabase),
		zap.Bool("config", options.RestoreConfig),
		zap.String("preRestoreBackup", result.PreRestoreBackup),
	)

	return c.JSON(http.StatusOK, result)
}

// History 列出服务器上的自动备份
// GET /api/backup/history
func (h *BackupHandler) History(c echo.Context) error {
	items, err := h.service.ListHistory()
	if err != nil {
		h.logger.Error("读取备份列表失败", zap.Error(err))
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "读取备份列表失败"})
	}
	return c.JSON(http.StatusOK, map[string]any{
		"items":     items,
		"directory": h.service.BackupDir(),
	})
}

// DownloadHistory 下载服务器上的某个自动备份
// GET /api/backup/history/:name
func (h *BackupHandler) DownloadHistory(c echo.Context) error {
	name := c.Param("name")
	path, err := h.service.HistoryPath(name)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}

	c.Response().Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	return c.File(path)
}

// verifyPassword 恢复操作要求二次输入当前账号密码
func (h *BackupHandler) verifyPassword(c echo.Context, username string) error {
	if h.account == nil || !h.account.GetAuthConfig().PasswordEnabled {
		return nil
	}
	if username == "" {
		return errors.New("无法识别当前登录用户，请重新登录后再试")
	}
	password := c.FormValue("password")
	if password == "" {
		return errors.New("请输入当前账号密码以确认恢复操作")
	}
	if err := h.account.ValidateCredentials(c.Request().Context(), username, password); err != nil {
		return errors.New("密码错误，恢复操作已取消")
	}
	return nil
}

// limitBody 限制上传请求体大小
func (h *BackupHandler) limitBody(c echo.Context) {
	request := c.Request()
	if request.Body != nil {
		request.Body = http.MaxBytesReader(c.Response(), request.Body, service.MaxBackupUploadSize+(10<<20))
	}
}

// receiveUpload 把上传的备份文件保存到临时文件，返回路径与清理函数
func (h *BackupHandler) receiveUpload(c echo.Context) (string, func(), error) {
	fileHeader, err := c.FormFile("file")
	if err != nil {
		// 不区分 ErrMissingFile 与其它错误：echo v4 在表单被 BodyLimit 截断、
		// multipart 解析失败时给出的错误各不相同，对用户来说都是「文件没传上来」。
		return "", func() {}, errors.New("未收到上传的备份文件，请选择本系统导出的 .zip 备份包后重试")
	}
	if fileHeader.Size <= 0 {
		return "", func() {}, errors.New("上传的备份文件为空")
	}
	if fileHeader.Size > service.MaxBackupUploadSize {
		return "", func() {}, errors.New("备份文件超过 512MB 限制")
	}

	source, err := fileHeader.Open()
	if err != nil {
		return "", func() {}, errors.New("读取上传文件失败")
	}
	defer source.Close()

	tmpFile, err := os.CreateTemp("", "uart-sms-upload-*.zip")
	if err != nil {
		return "", func() {}, errors.New("创建临时文件失败")
	}
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpFile.Name())
	}

	if err := copyUpload(tmpFile, source); err != nil {
		cleanup()
		return "", func() {}, err
	}
	if err := tmpFile.Close(); err != nil {
		cleanup()
		return "", func() {}, errors.New("保存上传文件失败")
	}

	return tmpFile.Name(), cleanup, nil
}

func copyUpload(target *os.File, source multipart.File) error {
	if _, err := io.Copy(target, io.LimitReader(source, service.MaxBackupUploadSize+1)); err != nil {
		return errors.New("保存上传文件失败")
	}
	return nil
}

func (h *BackupHandler) badRequest(c echo.Context, err error) error {
	message := strings.TrimSpace(err.Error())
	if message == "" {
		message = "无效的请求"
	}
	return c.JSON(http.StatusBadRequest, map[string]string{"error": message})
}
