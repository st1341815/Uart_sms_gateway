package handler

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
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
	cursors   *service.ConversationCursorService
	templates *service.TemplateService
	events    *service.EventHub
	accounts  *service.AccountService
}

func NewClientAPIHandler(
	logger *zap.Logger,
	devices *service.ClientDeviceService,
	messages *service.ClientMessageService,
	cursors *service.ConversationCursorService,
	events *service.EventHub,
	templates *service.TemplateService,
	accounts *service.AccountService,
) *ClientAPIHandler {
	return &ClientAPIHandler{
		logger:    logger,
		devices:   devices,
		messages:  messages,
		cursors:   cursors,
		events:    events,
		templates: templates,
		accounts:  accounts,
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

// ClientLoginRequest 客户端账号登录请求体。
type ClientLoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Login POST /client/v1/login
//
// 两层闸门里的第二层。必须同时理解清楚它和注册（Register）的分工：
//
//	Register → 「这台手机被允许接入」（注册码换设备身份，一次）
//	Login    → 「现在用这台手机的人是谁」（账号密码换 token，7 天后过期）
//
// 为什么登录也要求设备签名：不给签名的话这个接口就是公网上的一个裸爆破入口，
// 谁都能拿 admin 的密码来试。挂在签名后面，攻击者先得搞到一枚一次性注册码
// 和一台合法设备，成本高了两个数量级。
//
// 为什么校验设备归属：dev.Username 是注册码生成者的账号。若允许任意账号登录
// 任何设备，设备归属就失去意义（A 的手机登录 B 的账号发短信，审计全乱）。
// 老数据 dev.Username 为空时放行——那是本功能上线前注册的设备。
func (h *ClientAPIHandler) Login(c echo.Context) error {
	dev := middleware.GetClientDevice(c)
	if dev == nil {
		return c.JSON(http.StatusUnauthorized, apiResponse{
			Success: false, Code: "MISSING_AUTH", Message: "未认证：登录接口同样要求设备签名",
		})
	}

	var req ClientLoginRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apiResponse{
			Success: false, Code: "INVALID_JSON", Message: "请求体不是合法 JSON",
		})
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		return c.JSON(http.StatusBadRequest, apiResponse{
			Success: false, Code: "MISSING_FIELDS", Message: "用户名和密码不能为空",
		})
	}

	if dev.Username != "" && dev.Username != req.Username {
		h.logger.Warn("客户端登录被拒：账号与设备归属不一致",
			zap.String("device", dev.ID),
			zap.String("device_owner", dev.Username),
			zap.String("login_as", req.Username),
			zap.String("ip", c.RealIP()))
		return c.JSON(http.StatusForbidden, apiResponse{
			Success: false, Code: "DEVICE_OWNER_MISMATCH",
			Message: "该设备属于账号 " + dev.Username + "，不能用其他账号登录",
		})
	}

	resp, err := h.accounts.Login(c.Request().Context(), req.Username, req.Password, c.RealIP())
	if err != nil {
		// 被限流要能和「密码错」区分开：429 + Retry-After，让客户端提示「稍后再试」
		// 而不是「密码错了」——这两种提示会让人做出完全不同的动作（改密码 vs 等）。
		var throttled *service.ThrottledError
		if errors.As(err, &throttled) {
			retry := int(throttled.RetryAfter.Seconds())
			if retry < 1 {
				retry = 1
			}
			c.Response().Header().Set("Retry-After", strconv.Itoa(retry))
			return c.JSON(http.StatusTooManyRequests, apiResponse{
				Success: false, Code: "TOO_MANY_ATTEMPTS", Message: throttled.Error(),
			})
		}
		return c.JSON(http.StatusUnauthorized, apiResponse{
			Success: false, Code: "INVALID_CREDENTIALS", Message: "用户名或密码错误",
		})
	}

	h.logger.Info("客户端登录成功",
		zap.String("device", dev.ID),
		zap.String("username", req.Username),
		zap.String("ip", c.RealIP()))

	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "登录成功",
		Data: map[string]any{
			"token":     resp.Token,
			"username":  resp.User.Username,
			"expiresAt": resp.ExpiresAt,
		},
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

// markReadRequest 标记已读的请求体。
//
// deviceId 与 GET 一样可省略（= 多卡场景下由客户端显式指定）。
// messageId 省略表示「读到最新一条」——这是 App 打开会话时最常用的形态。
type markReadRequest struct {
	DeviceID  string `json:"deviceId"`
	MessageID string `json:"messageId"`
}

// MarkConversationRead POST /client/v1/conversations/:peer/read
//
// 位点只前进不回退，因此可以安全重试：重复请求不会把已读变回未读。
// 返回的 unreadCount 是标记**之后**的真实未读数——如果标记的同时又进了
// 新短信，它会大于 0，客户端据此决定角标要不要继续亮。
func (h *ClientAPIHandler) MarkConversationRead(c echo.Context) error {
	var req markReadRequest
	// 允许空 body（直接 POST 就是「读到最新」），但**非法 JSON 不能静默当空 body**：
	// 那样 messageId 会被悄悄丢掉，客户端以为「标到这条」实际标到最新——查不出来的错。
	if err := c.Bind(&req); err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, echo.ErrUnsupportedMediaType) {
			return c.JSON(http.StatusBadRequest, apiResponse{
				Success: false, Code: "INVALID_JSON", Message: "请求体不是合法 JSON"})
		}
		req = markReadRequest{}
	}

	dev := middleware.GetClientDevice(c)
	updatedBy := ""
	if dev != nil {
		updatedBy = dev.ID
	}

	res, err := h.cursors.MarkRead(c.Request().Context(),
		req.DeviceID, c.Param("peer"), req.MessageID, updatedBy)
	if err != nil {
		e := service.AsAPIError(err)
		return c.JSON(e.HTTPStatus, apiResponse{Success: false, Code: e.Code, Message: e.Message})
	}
	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "ok", Data: res,
	})
}

// MarkAllConversationsRead POST /client/v1/conversations/read-all
//
// 整个卡（或全部卡）一键已读。做成一次批量 UPSERT 而不是逐会话标记：
// 上百个会话逐条往返太慢，且中途有新短信插入会漏标。
func (h *ClientAPIHandler) MarkAllConversationsRead(c echo.Context) error {
	var req markReadRequest
	// 同上：空 body 合法，非法 JSON 报错。
	if err := c.Bind(&req); err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, echo.ErrUnsupportedMediaType) {
			return c.JSON(http.StatusBadRequest, apiResponse{
				Success: false, Code: "INVALID_JSON", Message: "请求体不是合法 JSON"})
		}
		req = markReadRequest{}
	}

	dev := middleware.GetClientDevice(c)
	updatedBy := ""
	if dev != nil {
		updatedBy = dev.ID
	}

	n, err := h.cursors.MarkAllRead(c.Request().Context(), req.DeviceID, updatedBy)
	if err != nil {
		e := service.AsAPIError(err)
		return c.JSON(e.HTTPStatus, apiResponse{Success: false, Code: e.Code, Message: e.Message})
	}
	return c.JSON(http.StatusOK, apiResponse{
		Success: true, Code: "OK", Message: "ok",
		Data: map[string]any{"updated": n},
	})
}

// SSE 连接参数。
const (
	// sseHeartbeatInterval 心跳间隔。
	//
	// 反代（nginx / Lucky / Caddy）默认 60 秒无数据就断连接，25 秒留出余量。
	// 心跳用注释帧（以 ':' 开头），SSE 规范规定客户端必须忽略它——
	// 发一个空事件或 ping 事件会让老客户端把它当成未知类型去处理。
	sseHeartbeatInterval = 25 * time.Second
	// sseWriteTimeout 单帧写超时：对端半开（拔网线、进程被杀但 TCP 未 RST）时，
	// Write 会永久阻塞。没有超时的话，那个 goroutine 连同它的订阅会一直挂着。
	sseWriteTimeout = 15 * time.Second
)

// Events GET /client/v1/events
//
// 客户端实时通道。**只做下行**，所以用 SSE 而不是 WebSocket：
// 我们没有服务端需要客户端回答的场景，WS 的握手升级、掩码分帧、心跳清理
// 全要自己写，而 SSE 的断线续传（Last-Event-ID）是协议白送的。
//
// 能力边界（必须在文档里说死，否则半年后会被当成 bug）：
// **SSE 解决不了 Android 后台通知。** Doze 和厂商后台清理会掐掉息屏后的
// 长连接，服务端无法阻止。这里的定位是「App 在前台时实时」；
// 后台靠回到前台先拉一次 /conversations（未读数已在 SQL 里算好）。
// 真要做后台通知必须接 FCM / 厂商推送通道，那是 App 侧的事。
func (h *ClientAPIHandler) Events(c echo.Context) error {
	w := c.Response()

	hdr := w.Header()
	hdr.Set("Content-Type", "text/event-stream; charset=utf-8")
	hdr.Set("Cache-Control", "no-cache, no-transform")
	hdr.Set("Connection", "keep-alive")
	// nginx 系（含飞牛上的 Lucky）会缓冲整个响应，表现为「推送要等一分钟才到」。
	// 这个头它们认得；同时文档里要求反代配 proxy_buffering off。
	hdr.Set("X-Accel-Buffering", "no")

	w.WriteHeader(http.StatusOK)
	w.Flush()

	reqCtx := c.Request().Context()
	writeFrame := func(b []byte) error {
		// Echo 的 Response 不直接暴露 SetWriteDeadline；ResponseController 会
		// 顺着 Unwrap 链找底层 writer，找不到就返回 ErrNotSupported —— 此时
		// 退化成「没有写超时」，仍比不设强（至少 flush 生效）。
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		if _, err := w.Write(b); err != nil {
			return err
		}
		w.Flush() // Echo 的 Flush 不返回错误，写失败会在下一次 Write 暴露
		return nil
	}
	writeEvent := func(ev service.ClientEvent) error {
		b, err := ev.SSEMessage()
		if err != nil {
			return err
		}
		return writeFrame(b)
	}

	sub, unsubscribe := h.events.Subscribe()
	defer unsubscribe()

	// 1) 断线补齐：客户端带着 Last-Event-ID 重连时，把它错过的事件补上。
	//    补不上（断点消息被删、或落后太多）就发 reset 让客户端全量同步——
	//    宁可多拉一次，也不能让客户端以为自己是最新的。
	if lastID := strings.TrimSpace(c.Request().Header.Get("Last-Event-ID")); lastID != "" {
		msgs, truncated, err := h.messages.MessagesSince(reqCtx, lastID, service.MaxReplayEvents)
		if err != nil || truncated {
			if err != nil {
				h.logger.Info("SSE 断点不可用，要求客户端全量同步",
					zap.String("last_event_id", lastID), zap.Error(err))
			}
			if writeEvent(service.ClientEvent{Type: service.EventTypeReset}) != nil {
				return nil
			}
		} else {
			for i := range msgs {
				if writeEvent(service.NewMessageEvent(msgs[i])) != nil {
					return nil
				}
			}
		}
	}

	// 2) 实时推送
	ticker := time.NewTicker(sseHeartbeatInterval)
	defer ticker.Stop()

	h.logger.Debug("客户端 SSE 已连接", zap.Int("subscribers", h.events.SubscriberCount()))

	for {
		select {
		case <-reqCtx.Done():
			return nil
		case <-sub.Closed():
			return nil
		case ev := <-sub.Events():
			if writeEvent(ev) != nil {
				return nil
			}
		case <-ticker.C:
			// 心跳：注释帧，客户端按规范忽略
			if writeFrame([]byte(": keep-alive\n\n")) != nil {
				return nil
			}
			// 丢过事件就在这里补一次 reset。
			// 丢弃而不告诉客户端是最坏的情况：它会静默缺一条短信，界面看不出来。
			if sub.TakeDropped() {
				if writeEvent(service.ClientEvent{Type: service.EventTypeReset}) != nil {
					return nil
				}
			}
		}
	}
}
