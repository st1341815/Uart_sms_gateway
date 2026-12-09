package handler

import (
	"net/http"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/middleware"
	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// ClientAPIHandler 安卓客户端专用接口（独立端口 /client/v1）。
//
// 只有注册这一个入口是免认证的，其余全部经过 ClientAuth 中间件验签。
type ClientAPIHandler struct {
	logger  *zap.Logger
	devices *service.ClientDeviceService
}

func NewClientAPIHandler(logger *zap.Logger, devices *service.ClientDeviceService) *ClientAPIHandler {
	return &ClientAPIHandler{logger: logger, devices: devices}
}

// Register POST /client/v1/register
//
// 免认证入口：凭管理员发的注册码换取设备身份。不需要、也不下发任何密钥
// ——客户端的私钥在 Keystore 里生成后从未离开过设备。
func (h *ClientAPIHandler) Register(c echo.Context) error {
	var req service.RegisterRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apiResponse{
			Success: false, Code: "INVALID_JSON", Message: "请求体不是合法 JSON",
		})
	}
	req.ClientIP = c.RealIP()

	result, err := h.devices.Register(c.Request().Context(), req)
	if err != nil {
		e := service.AsAPIError(err)
		h.logger.Warn("客户端注册失败",
			zap.String("ip", req.ClientIP),
			zap.String("code", e.Code),
			zap.Error(err))
		return c.JSON(e.HTTPStatus, apiResponse{
			Success: false, Code: e.Code, Message: e.Message,
		})
	}

	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "注册成功", Data: result,
	})
}

// Me GET /client/v1/me
//
// 客户端自检用：能拿到这个响应就说明「注册码 → 密钥 → 签名」整条链路是通的。
// 安卓端第一条联调请求建议就打这里。
func (h *ClientAPIHandler) Me(c echo.Context) error {
	dev := middleware.GetClientDevice(c)
	if dev == nil {
		return c.JSON(http.StatusUnauthorized, apiResponse{
			Success: false, Code: "MISSING_AUTH", Message: "未认证",
		})
	}
	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "ok",
		Data: map[string]any{
			"deviceId":   dev.ID,
			"username":   dev.Username,
			"model":      dev.Model,
			"osVersion":  dev.OSVersion,
			"appVersion": dev.AppVersion,
			"status":     dev.Status,
			"createdAt":  dev.CreatedAt,
			"lastSeenAt": dev.LastSeenAt,
			"serverTime": time.Now().UnixMilli(), // 手机时钟偏差自查
		},
	})
}
