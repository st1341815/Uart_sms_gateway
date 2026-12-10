package handler

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/middleware"
	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// ClientAdminHandler 安卓客户端接入的管理端：注册码 + 设备台账。
type ClientAdminHandler struct {
	logger  *zap.Logger
	codes   *service.RegisterCodeService
	devices *service.ClientDeviceService
}

func NewClientAdminHandler(logger *zap.Logger, codes *service.RegisterCodeService, devices *service.ClientDeviceService) *ClientAdminHandler {
	return &ClientAdminHandler{logger: logger, codes: codes, devices: devices}
}

// ---------- 注册码 ----------

type createRegisterCodeRequest struct {
	// Username 留空则归属当前登录账号（单人使用时的常态）
	Username string `json:"username"`
	Note     string `json:"note"`
}

// CreateRegisterCode POST /api/clients/register-codes
func (h *ClientAdminHandler) CreateRegisterCode(c echo.Context) error {
	var req createRegisterCodeRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "请求参数错误"})
	}
	username := strings.TrimSpace(req.Username)
	if username == "" {
		username = middleware.GetUsername(c)
	}
	if username == "" {
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "未登录"})
	}

	rc, err := h.codes.Generate(c.Request().Context(), username, req.Note)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	return c.JSON(http.StatusCreated, map[string]any{
		"code":      rc,
		"validity":  service.RegisterCodeValidity.String(),
		"expiresAt": rc.ExpiresAt,
	})
}

// ListRegisterCodes GET /api/clients/register-codes
func (h *ClientAdminHandler) ListRegisterCodes(c echo.Context) error {
	limit := 50
	if v := c.QueryParam("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	// 默认只返回仍可用的码；include=all 才给完整台账（排查用）
	includeAll := c.QueryParam("include") == "all"
	list, err := h.codes.List(c.Request().Context(), limit, includeAll)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "查询失败"})
	}

	// 顺手把推导状态一起返回，前端不用自己算「过期/已用/可用」
	type item struct {
		models.RegisterCode
		Status string `json:"status"`
	}
	now := time.Now().UnixMilli()
	items := make([]item, 0, len(list))
	for _, rc := range list {
		items = append(items, item{RegisterCode: rc, Status: string(rc.Status(now))})
	}
	return c.JSON(http.StatusOK, map[string]any{"codes": items, "total": len(items)})
}

// RevokeRegisterCode DELETE /api/clients/register-codes/:code
func (h *ClientAdminHandler) RevokeRegisterCode(c echo.Context) error {
	code := c.Param("code")
	if err := h.codes.Revoke(c.Request().Context(), code); err != nil {
		// 服务层不区分「不存在」和「已使用」——对撤回操作来说两者都是 404 语义：
		// 现在没有可撤回的码。已使用的码保留为审计线索，不能删。
		return c.JSON(http.StatusNotFound, map[string]string{"error": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]string{"message": "已撤回"})
}

// ---------- 设备 ----------

// ListDevices GET /api/clients
func (h *ClientAdminHandler) ListDevices(c echo.Context) error {
	list, err := h.devices.List(c.Request().Context())
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "查询失败"})
	}
	return c.JSON(http.StatusOK, map[string]any{"devices": list, "total": len(list)})
}

// RevokeDevice POST /api/clients/:id/revoke
func (h *ClientAdminHandler) RevokeDevice(c echo.Context) error {
	id := c.Param("id")
	if err := h.devices.Revoke(c.Request().Context(), id); err != nil {
		e := service.AsAPIError(err)
		return c.JSON(e.HTTPStatus, map[string]string{"error": e.Message})
	}
	return c.JSON(http.StatusOK, map[string]string{"message": "已吊销"})
}

// DeleteDevice DELETE /api/clients/:id
// 物理删除，给「删掉测试机」用；要保留审计记录请用吊销。
func (h *ClientAdminHandler) DeleteDevice(c echo.Context) error {
	if err := h.devices.Delete(c.Request().Context(), c.Param("id")); err != nil {
		e := service.AsAPIError(err)
		return c.JSON(e.HTTPStatus, map[string]string{"error": e.Message})
	}
	return c.JSON(http.StatusOK, map[string]string{"message": "已删除"})
}
