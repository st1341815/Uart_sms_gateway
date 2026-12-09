package handler

import (
	"net/http"
	"strconv"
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
	logger    *zap.Logger
	devices   *service.ClientDeviceService
	messages  *service.ClientMessageService
	templates *service.TemplateService
}

func NewClientAPIHandler(
	logger *zap.Logger,
	devices *service.ClientDeviceService,
	messages *service.ClientMessageService,
	templates *service.TemplateService,
) *ClientAPIHandler {
	return &ClientAPIHandler{
		logger:    logger,
		devices:   devices,
		messages:  messages,
		templates: templates,
	}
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

// SendSMS POST /client/v1/messages
//
// 真正用得上设备身份的接口。deviceId 可省略：只有一张卡时自动用它，
// 多张在线卡时强制客户端显式指定——自动挑卡在双卡场景会变成「话费充到了另一张卡上」。
func (h *ClientAPIHandler) SendSMS(c echo.Context) error {
	dev := middleware.GetClientDevice(c)
	if dev == nil {
		return c.JSON(http.StatusUnauthorized, apiResponse{
			Success: false, Code: "MISSING_AUTH", Message: "未认证",
		})
	}

	var req service.ClientSendRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apiResponse{
			Success: false, Code: "INVALID_JSON", Message: "请求体不是合法 JSON",
		})
	}

	result, err := h.messages.Send(c.Request().Context(), dev, req, c.RealIP())
	if err != nil {
		e := service.AsAPIError(err)
		return c.JSON(e.HTTPStatus, apiResponse{
			Success: false, Code: e.Code, Message: e.Message,
		})
	}
	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "已受理", Data: result,
	})
}

// ListSendDevices GET /client/v1/devices
//
// 客户端选卡用。只暴露「能不能发」相关的字段，不含 ICCID/IMSI 这类敏感标识。
func (h *ClientAPIHandler) ListSendDevices(c echo.Context) error {
	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "ok", Data: h.messages.ListSendDevices(),
	})
}

// ListTemplates GET /client/v1/templates
// 只返回启用中的模板，且不带内部 ID——模板是服务端配置，客户端只需要能选。
func (h *ClientAPIHandler) ListTemplates(c echo.Context) error {
	list, err := h.templates.List(c.Request().Context())
	if err != nil {
		return c.JSON(http.StatusInternalServerError, apiResponse{
			Success: false, Code: "INTERNAL_ERROR", Message: "查询模板失败",
		})
	}
	out := make([]map[string]any, 0, len(list))
	for _, t := range list {
		if !t.Enabled {
			continue
		}
		out = append(out, map[string]any{
			"code":    t.Code,
			"name":    t.Name,
			"content": t.Content,
			"params":  service.ExtractVars(t.Content),
		})
	}
	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "ok", Data: out,
	})
}

// ListConversations GET /client/v1/conversations
//
// 会话按「短信卡 + 对方号码」分组。deviceId 可省略（= 看全部卡），
// 手机上通常只看当前选中的那张。
func (h *ClientAPIHandler) ListConversations(c echo.Context) error {
	list, err := h.messages.ListConversations(c.Request().Context(), c.QueryParam("deviceId"))
	if err != nil {
		e := service.AsAPIError(err)
		return c.JSON(e.HTTPStatus, apiResponse{Success: false, Code: e.Code, Message: e.Message})
	}
	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "ok",
		Data: map[string]any{"conversations": list, "total": len(list)},
	})
}

// ListConversationMessages GET /client/v1/conversations/:peer/messages
//
// limit 默认 50、上限 200，取的是**最近** N 条（不是最早 N 条）。
func (h *ClientAPIHandler) ListConversationMessages(c echo.Context) error {
	limit := service.DefaultClientMessagePageSize
	if v := c.QueryParam("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	msgs, err := h.messages.ListMessages(
		c.Request().Context(), c.Param("peer"), c.QueryParam("deviceId"), limit)
	if err != nil {
		e := service.AsAPIError(err)
		return c.JSON(e.HTTPStatus, apiResponse{Success: false, Code: e.Code, Message: e.Message})
	}
	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "ok",
		Data: map[string]any{"messages": msgs, "total": len(msgs)},
	})
}
