package handler

import (
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/dushixiang/uart_sms_forwarder/internal/middleware"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"github.com/dushixiang/uart_sms_forwarder/internal/service"

	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// TextMessageHandler 短信API处理器
type TextMessageHandler struct {
	logger  *zap.Logger
	service *service.TextMessageService
	repo    *repo.TextMessageRepo
	// cursors 会话已读位点服务。管理端（网页）标记已读走它：
	// 未读数的唯一真相是位点，不推进位点，顶栏未读就永远不会消。
	cursors *service.ConversationCursorService
}

// NewTextMessageHandler 创建短信Handler实例
func NewTextMessageHandler(
	logger *zap.Logger,
	service *service.TextMessageService,
	repo *repo.TextMessageRepo,
	cursors *service.ConversationCursorService,
) *TextMessageHandler {
	return &TextMessageHandler{
		logger:  logger,
		service: service,
		repo:    repo,
		cursors: cursors,
	}
}

// Delete 删除单条短信
// DELETE /api/messages/:id
func (h *TextMessageHandler) Delete(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
	}

	if err := h.service.Delete(c.Request().Context(), id); err != nil {
		h.logger.Error("删除短信失败", zap.Error(err), zap.String("id", id))
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "删除失败",
		})
	}

	return c.JSON(http.StatusOK, map[string]string{
		"message": "删除成功",
	})
}

// Clear 清空所有短信
// DELETE /api/messages
func (h *TextMessageHandler) Clear(c echo.Context) error {
	if err := h.service.Clear(c.Request().Context()); err != nil {
		h.logger.Error("清空短信失败", zap.Error(err))
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "清空失败",
		})
	}

	return c.JSON(http.StatusOK, map[string]string{
		"message": "清空成功",
	})
}

// GetStats 获取统计信息
// GET /api/messages/stats
func (h *TextMessageHandler) GetStats(c echo.Context) error {
	stats, err := h.service.GetStats(c.Request().Context())
	if err != nil {
		h.logger.Error("获取统计信息失败", zap.Error(err))
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "获取统计信息失败",
		})
	}

	return c.JSON(http.StatusOK, stats)
}

// GetConversations 获取会话列表
// GET /api/messages/conversations
func (h *TextMessageHandler) GetConversations(c echo.Context) error {
	conversations, err := h.service.GetConversations(c.Request().Context())
	if err != nil {
		h.logger.Error("获取会话列表失败", zap.Error(err))
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "获取会话列表失败",
		})
	}

	return c.JSON(http.StatusOK, conversations)
}

// GetConversationMessages 获取指定会话的所有消息
// GET /api/messages/conversations/:peer/messages
func (h *TextMessageHandler) GetConversationMessages(c echo.Context) error {
	peer := c.Param("peer")
	if peer == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "peer 参数不能为空",
		})
	}

	// 手动 URL 解码以处理特殊字符（如 + 号）
	decodedPeer, err := url.QueryUnescape(peer)
	if err != nil {
		h.logger.Error("URL 解码失败", zap.Error(err), zap.String("peer", peer))
		// 如果解码失败，使用原始值
		decodedPeer = peer
	}

	h.logger.Debug("获取会话消息",
		zap.String("peer_raw", peer),
		zap.String("peer_decoded", decodedPeer))

	// device_id 可选：带上是「这张卡与对方的会话」，不带是「所有卡与对方的会话」
	deviceID := c.QueryParam("device_id")

	messages, err := h.service.GetConversationMessages(c.Request().Context(), decodedPeer, deviceID)
	if err != nil {
		h.logger.Error("获取会话消息失败", zap.Error(err), zap.String("peer", decodedPeer), zap.String("device_id", deviceID))
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "获取会话消息失败",
		})
	}

	return c.JSON(http.StatusOK, messages)
}

// DeleteConversation 删除整个会话（与某个联系人的所有消息）
// DELETE /api/messages/conversations/:peer
func (h *TextMessageHandler) DeleteConversation(c echo.Context) error {
	peer := c.Param("peer")
	if peer == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "peer 参数不能为空",
		})
	}

	// 手动 URL 解码以处理特殊字符（如 + 号）
	decodedPeer, err := url.QueryUnescape(peer)
	if err != nil {
		h.logger.Error("URL 解码失败", zap.Error(err), zap.String("peer", peer))
		// 如果解码失败，使用原始值
		decodedPeer = peer
	}

	// device_id 可选：带上是「只删这张卡的会话」，不带是「删所有卡与对方的会话」
	deviceID := c.QueryParam("device_id")

	h.logger.Debug("删除会话",
		zap.String("peer_raw", peer),
		zap.String("peer_decoded", decodedPeer),
		zap.String("device_id", deviceID))

	if err := h.service.DeleteConversation(c.Request().Context(), decodedPeer, deviceID); err != nil {
		h.logger.Error("删除会话失败", zap.Error(err), zap.String("peer", decodedPeer), zap.String("device_id", deviceID))
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "删除会话失败",
		})
	}

	return c.JSON(http.StatusOK, map[string]string{
		"message": "删除成功",
	})
}
// markReadBody 管理端标记已读的请求体。
//
// 字段用 snake_case：/api 下的接口一律 snake_case（device_id / message_id），
// 与客户端接口（/client/v1 的 deviceId / messageId）刻意不同，别混。
// device_id 省略 = 历史数据那条空设备会话；message_id 省略 = 读到最新一条。
type markReadBody struct {
	DeviceID  string `json:"device_id"`
	MessageID string `json:"message_id"`
}

// MarkConversationRead 把一个会话标记为已读
// POST /api/messages/conversations/:peer/read
//
// 网页端「打开会话即已读」和「手动标记已读」都走这里。位点只前进不回退
// （见 ConversationCursorService），因此重复请求安全、可重试。
// 返回标记之后的真实未读数：标记的同时恰好又来新短信时它仍大于 0。
func (h *TextMessageHandler) MarkConversationRead(c echo.Context) error {
	peer := c.Param("peer")
	if peer == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "peer 参数不能为空",
		})
	}

	// 与其它接口一致：手动 URL 解码，兼容号码里的 + 号
	decodedPeer, err := url.QueryUnescape(peer)
	if err != nil {
		decodedPeer = peer
	}

	var req markReadBody
	// 空 body 合法（= 读到最新一条）；非法 JSON 必须报错，
	// 否则 message_id 会被悄悄丢掉，调用方以为「标到这条」实际标到最新。
	if err := c.Bind(&req); err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, echo.ErrUnsupportedMediaType) {
			return c.JSON(http.StatusBadRequest, map[string]string{
				"error": "请求体不是合法 JSON",
			})
		}
		req = markReadBody{}
	}

	res, err := h.cursors.MarkRead(
		c.Request().Context(), req.DeviceID, decodedPeer, req.MessageID,
		"web:"+middleware.GetUsername(c))
	if err != nil {
		apiErr := service.AsAPIError(err)
		h.logger.Warn("标记会话已读失败",
			zap.Error(err), zap.String("peer", decodedPeer), zap.String("device_id", req.DeviceID))
		return c.JSON(apiErr.HTTPStatus, map[string]string{
			"error": apiErr.Message,
		})
	}

	return c.JSON(http.StatusOK, res)
}

// MarkAllRead 把全部会话（或指定卡的全部会话）标记为已读
// POST /api/messages/conversations/read-all
//
// 一次批量 UPSERT，不是逐会话循环标记：会话上百时后者是上百次往返，
// 中途还有新短信插入会漏标。
func (h *TextMessageHandler) MarkAllRead(c echo.Context) error {
	var req markReadBody
	if err := c.Bind(&req); err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, echo.ErrUnsupportedMediaType) {
			return c.JSON(http.StatusBadRequest, map[string]string{
				"error": "请求体不是合法 JSON",
			})
		}
		req = markReadBody{}
	}

	n, err := h.cursors.MarkAllRead(
		c.Request().Context(), req.DeviceID, "web:"+middleware.GetUsername(c))
	if err != nil {
		apiErr := service.AsAPIError(err)
		h.logger.Warn("全部标记已读失败", zap.Error(err), zap.String("device_id", req.DeviceID))
		return c.JSON(apiErr.HTTPStatus, map[string]string{
			"error": apiErr.Message,
		})
	}

	return c.JSON(http.StatusOK, map[string]any{"updated": n})
}
