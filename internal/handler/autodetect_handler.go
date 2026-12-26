package handler

import (
	"net/http"

	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// AutoDetectHandler 串口自动发现的状态与手动触发接口
//
// 为什么要有这个 Handler：自动发现是后台静默进行的（模组热插拔后自己接回去），
// 用户在界面上最想知道的是「现在它看到几个口 / 哪张卡待认领 / 上次认领是什么时候」。
// 没有这两个接口，一来自动发现坏了没人知道，二来排查时又要 ssh 进宿主机。
type AutoDetectHandler struct {
	logger        *zap.Logger
	deviceManager *service.DeviceManager
}

// NewAutoDetectHandler 创建 Handler
func NewAutoDetectHandler(logger *zap.Logger, dm *service.DeviceManager) *AutoDetectHandler {
	return &AutoDetectHandler{logger: logger, deviceManager: dm}
}

// Get 返回自动发现状态
//
// GET /api/serial/autodetect
func (h *AutoDetectHandler) Get(c echo.Context) error {
	ad := h.deviceManager.AutoDetect()
	if ad == nil {
		return c.JSON(http.StatusOK, map[string]any{
			"enabled": false,
			"message": "自动发现未启用（App.Serial.AutoDetect.Enabled = false）",
		})
	}
	return c.JSON(http.StatusOK, ad.State())
}

// Scan 手动触发一次巡检（只读 + 可能打开空闲串口做探测）
//
// POST /api/serial/autodetect/scan
func (h *AutoDetectHandler) Scan(c echo.Context) error {
	ad := h.deviceManager.AutoDetect()
	if ad == nil {
		return c.JSON(http.StatusOK, map[string]any{
			"success": false,
			"message": "自动发现未启用（App.Serial.AutoDetect.Enabled = false）",
		})
	}

	claims := ad.ScanOnce()
	state := ad.State()
	return c.JSON(http.StatusOK, map[string]any{
		"success": true,
		"claims":  claims,
		"state":   state,
	})
}
