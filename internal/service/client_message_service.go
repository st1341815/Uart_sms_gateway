package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// ClientSendRateLimitPerMinute 单个客户端设备每分钟最多发送条数。
//
// 手机号维度由 checkPhoneSendLimit 兜底（防止骚扰同一个号码），
// 这一层防的是另一件事：一台手机把整张卡的话费刷光。
const ClientSendRateLimitPerMinute = 20

// 客户端读会话时的分页边界。
// 上限 200 是为了阻止「limit=100000 把整库消息一次拉走」——
// 手机上渲染不了那么多，只会把内存打满。
const (
	DefaultClientMessagePageSize = 50
	MaxClientMessagePageSize     = 200
)

// ClientMessageService 安卓客户端的发短信能力。
//
// 与 OpenAPIService 是「同一条发送链路、不同的入口」：
// 串口写入、模板渲染、手机号限流全部复用，区别只在
//   - 审计维度：APISendLog.ClientDeviceID 而不是 KeyID；
//   - 每分钟限流维度：按客户端设备，而不是按 AccessKey。
type ClientMessageService struct {
	logger        *zap.Logger
	db            *gorm.DB
	deviceManager *DeviceManager
	templates     *TemplateService
	textMessages  *TextMessageService

	// 按客户端设备的每分钟计数（内存滑动窗口，重启即重置；日维度由数据库兜底）
	mu            sync.Mutex
	deviceWindows map[string][]time.Time
}

func NewClientMessageService(
	logger *zap.Logger,
	db *gorm.DB,
	dm *DeviceManager,
	tpl *TemplateService,
	tms *TextMessageService,
) *ClientMessageService {
	return &ClientMessageService{
		logger:        logger,
		db:            db,
		deviceManager: dm,
		templates:     tpl,
		textMessages:  tms,
		deviceWindows: make(map[string][]time.Time),
	}
}

// ClientSendRequest 客户端发送请求。
type ClientSendRequest struct {
	Phone    string            `json:"phone"`
	Device   string            `json:"deviceId"` // 可选：从哪张卡发
	Template string            `json:"template"`
	Params   map[string]string `json:"params"`
	Content  string            `json:"content"`
}

// ClientSendResult 发送结果。内容与手机号都已脱敏。
type ClientSendResult struct {
	MessageID string `json:"messageId"`
	Phone     string `json:"phone"`
	DeviceID  string `json:"deviceId"`
	Template  string `json:"template,omitempty"`
	Rendered  string `json:"rendered,omitempty"`
	Status    string `json:"status"`
}

// SendDeviceOption 客户端选卡用的设备选项（不含 ICCID/IMSI 等敏感标识）。
type SendDeviceOption struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
	Operator  string `json:"operator"`
	Signal    int    `json:"signal"`
}

// ListSendDevices 列出可用于发送的短信卡。
func (s *ClientMessageService) ListSendDevices() []SendDeviceOption {
	statuses := s.deviceManager.GetAllStatus()
	out := make([]SendDeviceOption, 0, len(statuses))
	for _, st := range statuses {
		out = append(out, SendDeviceOption{
			ID:        st.ID,
			Name:      st.Name,
			Connected: st.Connected,
			Operator:  st.Operator,
			Signal:    st.Signal,
		})
	}
	return out
}

// ---- 只读：会话与消息 ----
//
// ⚠️ 当前的可见性假设是「单用户」：任何已注册客户端都能看到服务端所有短信卡的
// 全部会话。这个项目是自托管的个人系统，一台手机就是一个使用者，所以没有
// owner 维度。将来若要支持多人，必须在 text_messages 上引入归属字段
// 并在这一层做过滤——只靠 client_devices.username 过滤是不够的，
// 因为 username 现在只是标签，不是权限边界。

// ListConversations 客户端会话列表。
//
// deviceID 非空时只返回该卡的会话：同一号码可能同时与两张卡有往来
// （国内卡 + 境外卡），混在一起会把两条独立的通信线搅成一条。
func (s *ClientMessageService) ListConversations(ctx context.Context, deviceID string) ([]*Conversation, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID != "" {
		if _, ok := s.deviceManager.GetDevice(deviceID); !ok {
			return nil, NewAPIError(http.StatusNotFound, "DEVICE_NOT_FOUND",
				"短信卡不存在: "+deviceID)
		}
	}

	all, err := s.textMessages.GetConversations(ctx)
	if err != nil {
		return nil, err
	}
	if deviceID == "" {
		return all, nil
	}
	out := make([]*Conversation, 0, len(all))
	for _, conv := range all {
		if conv.DeviceID == deviceID {
			out = append(out, conv)
		}
	}
	return out, nil
}

// ListMessages 客户端某个会话的消息。
//
// limit 取「最近 N 条」而不是「最早 N 条」：手机端打开会话要的是最新几条，
// 往上翻再要更多。返回顺序仍是时间正序（旧→新），前端可直接渲染。
func (s *ClientMessageService) ListMessages(
	ctx context.Context, peer, deviceID string, limit int,
) ([]models.TextMessage, error) {
	peer = strings.TrimSpace(peer)
	if peer == "" {
		return nil, NewAPIError(http.StatusBadRequest, "MISSING_PEER", "必须指定对方号码")
	}
	if deviceID = strings.TrimSpace(deviceID); deviceID != "" {
		if _, ok := s.deviceManager.GetDevice(deviceID); !ok {
			return nil, NewAPIError(http.StatusNotFound, "DEVICE_NOT_FOUND",
				"短信卡不存在: "+deviceID)
		}
	}

	if limit <= 0 {
		limit = DefaultClientMessagePageSize
	}
	if limit > MaxClientMessagePageSize {
		limit = MaxClientMessagePageSize
	}

	all, err := s.textMessages.GetConversationMessages(ctx, peer, deviceID)
	if err != nil {
		return nil, err
	}
	if len(all) > limit {
		// 截尾而不是截头：要最新的 N 条
		all = all[len(all)-limit:]
	}
	return all, nil
}
func (s *ClientMessageService) Send(
	ctx context.Context,
	dev *models.ClientDevice,
	req ClientSendRequest,
	clientIP string,
) (*ClientSendResult, error) {
	// 1. 收件号码（不限定手机号：SP 长号 / 运营商服务号 / 固话 / 境外号都要能发）
	phone := normalizePhone(req.Phone)
	if phone == "" {
		return nil, s.reject(ctx, dev, req, clientIP,
			NewAPIError(400, "INVALID_PHONE", "收件号码不能为空"))
	}
	if !recipientRe.MatchString(phone) {
		return nil, s.reject(ctx, dev, req, clientIP,
			NewAPIError(400, "INVALID_PHONE", "收件号码格式非法（5-25 位数字，可带 + 国际前缀）"))
	}

	// 2. 内容（模板优先，与 /openapi 保持一致）
	var content, templateCode string
	if strings.TrimSpace(req.Template) != "" {
		tpl, err := s.templates.GetByCode(ctx, req.Template)
		if err != nil {
			return nil, s.reject(ctx, dev, req, clientIP,
				NewAPIError(400, "TEMPLATE_NOT_FOUND", err.Error()))
		}
		rendered, err := RenderTemplate(tpl.Content, req.Params)
		if err != nil {
			return nil, s.reject(ctx, dev, req, clientIP,
				NewAPIError(400, "TEMPLATE_PARAM_MISSING", err.Error()))
		}
		content = rendered
		templateCode = tpl.Code
	} else if strings.TrimSpace(req.Content) != "" {
		content = strings.TrimSpace(req.Content)
	} else {
		return nil, s.reject(ctx, dev, req, clientIP,
			NewAPIError(400, "EMPTY_CONTENT", "必须提供 template（+params）或 content"))
	}

	if n := len([]rune(content)); n > 500 {
		return nil, s.reject(ctx, dev, req, clientIP,
			NewAPIError(400, "CONTENT_TOO_LONG", fmt.Sprintf("短信内容过长（%d 字，最多 500 字）", n)))
	}

	// 3. 选卡
	deviceID, err := s.resolveSendDevice(req.Device)
	if err != nil {
		return nil, s.reject(ctx, dev, req, clientIP, err)
	}

	// 4. 限流：先手机号（跨通道共享），再按客户端设备
	if err := checkPhoneSendLimit(ctx, s.db, s.logger, phone); err != nil {
		return nil, s.reject(ctx, dev, req, clientIP, err)
	}
	if err := s.checkDeviceLimit(dev.ID); err != nil {
		return nil, s.reject(ctx, dev, req, clientIP, err)
	}

	// 5. 提交串口
	msgID, err := s.deviceManager.SendSMS(deviceID, phone, content)
	if err != nil {
		s.record(ctx, dev, deviceID, phone, templateCode, "", "", clientIP, "failed", err.Error())
		s.logger.Warn("客户端发送失败",
			zap.String("client_device_id", dev.ID),
			zap.String("device_id", deviceID),
			zap.String("phone", maskPhone(phone)),
			zap.Error(err))
		switch {
		case isRateLimitErr(err):
			return nil, NewAPIError(429, "SEND_RATE_LIMITED", err.Error())
		case isDeviceOfflineErr(err):
			return nil, NewAPIError(503, "DEVICE_OFFLINE", "发送设备当前不可用，请稍后重试")
		default:
			return nil, NewAPIError(500, "SEND_FAILED", "短信提交失败: "+err.Error())
		}
	}

	// 6. 审计
	s.record(ctx, dev, deviceID, phone, templateCode, content, msgID, clientIP, "accepted", "")

	s.logger.Info("客户端发送短信",
		zap.String("client_device_id", dev.ID),
		zap.String("username", dev.Username),
		zap.String("device_id", deviceID),
		zap.String("phone", maskPhone(phone)),
		zap.String("template", templateCode),
		zap.String("message_id", msgID))

	return &ClientSendResult{
		MessageID: msgID,
		Phone:     maskPhone(phone),
		DeviceID:  deviceID,
		Template:  templateCode,
		Rendered:  maskContent(content),
		Status:    "accepted",
	}, nil
}

// resolveSendDevice 决定这次从哪张卡发。
//
// 规则：显式指定 > 只有一张卡 > 唯一一张在线卡 > 报错。
// 刻意不做「多卡时随便挑一张在线卡」：话费是分卡充的，
// 自动选卡出错的表现是「短信发出去了，但扣的是另一张卡的钱」——静默事故。
func (s *ClientMessageService) resolveSendDevice(requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested != "" {
		if _, ok := s.deviceManager.GetDevice(requested); !ok {
			return "", NewAPIError(400, "DEVICE_NOT_FOUND", "指定的发送设备不存在: "+requested)
		}
		return requested, nil
	}

	all := s.deviceManager.GetAllDeviceIDs()
	switch len(all) {
	case 0:
		return "", NewAPIError(503, "NO_DEVICE", "服务端没有配置任何发送设备")
	case 1:
		return all[0], nil
	}

	online := s.deviceManager.ConnectedDeviceIDs()
	switch len(online) {
	case 0:
		return "", NewAPIError(503, "DEVICE_OFFLINE", "所有发送设备当前离线")
	case 1:
		return online[0], nil
	default:
		return "", NewAPIError(400, "DEVICE_AMBIGUOUS",
			"服务端有多张在线设备，请在 deviceId 中指定用哪一张")
	}
}

// checkDeviceLimit 按客户端设备限流：每分钟条数。
func (s *ClientMessageService) checkDeviceLimit(clientDeviceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-time.Minute)

	times := s.deviceWindows[clientDeviceID]
	kept := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}

	if len(kept) >= ClientSendRateLimitPerMinute {
		s.deviceWindows[clientDeviceID] = kept
		return NewAPIError(429, "CLIENT_RATE_LIMIT",
			fmt.Sprintf("本机每分钟最多发送 %d 条，请稍后重试", ClientSendRateLimitPerMinute))
	}

	s.deviceWindows[clientDeviceID] = append(kept, now)
	return nil
}

// record 写一条审计日志。
func (s *ClientMessageService) record(
	ctx context.Context, dev *models.ClientDevice,
	deviceID, phone, tpl, content, msgID, ip, status, reason string,
) {
	insertSendLog(ctx, s.db, s.logger, &models.APISendLog{
		ID:             uuid.NewString(),
		ClientDeviceID: dev.ID,
		DeviceID:       deviceID,
		Phone:          phone,
		TemplateID:     tpl,
		Content:        content,
		Status:         status,
		Reason:         reason,
		MessageID:      msgID,
		ClientIP:       ip,
		CreatedAt:      time.Now().UnixMilli(),
	})
}

// reject 记录被拒绝的请求并原样返回错误。
// 这些失败都发生在选卡之前，所以审计日志里的 DeviceID 留空。
func (s *ClientMessageService) reject(
	ctx context.Context, dev *models.ClientDevice,
	req ClientSendRequest, ip string, err error,
) error {
	s.record(ctx, dev, "", normalizePhone(req.Phone), req.Template, "", "", ip, "rejected", err.Error())
	s.logger.Warn("客户端发送被拒绝",
		zap.String("client_device_id", dev.ID),
		zap.String("username", dev.Username),
		zap.String("phone", maskPhone(normalizePhone(req.Phone))),
		zap.String("ip", ip),
		zap.Error(err))
	return err
}

// MaxReplayEvents 断线重连时最多补发的事件条数。
//
// 超过这个数量就不再补：手机断网一整天可能有上千条短信，逐条补发既慢又占内存，
// 不如直接告诉客户端「你落后太多，走 REST 全量同步」。
const MaxReplayEvents = 200

// MessagesSince 取「比指定消息更晚」的消息，用于 SSE 断线补齐。
//
// 判定用 (created_at, id) 复合比较：event id 是 message id，不是时间戳，
// 而同一毫秒可能落多条——只比时间会把同毫秒的兄弟消息全部重发或全部漏发。
// 返回 truncated 表示「还有更多」，此时调用方应放弃逐条补发、直接要求全量同步。
func (s *ClientMessageService) MessagesSince(
	ctx context.Context, lastEventID string, limit int,
) (msgs []models.TextMessage, truncated bool, err error) {
	if limit <= 0 || limit > MaxReplayEvents {
		limit = MaxReplayEvents
	}

	var anchor models.TextMessage
	if err := s.db.WithContext(ctx).Where("id = ?", lastEventID).Take(&anchor).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// 消息已被删除（管理端可以删会话）：无法定位断点，让客户端重拉。
			return nil, false, NewAPIError(http.StatusNotFound, "LAST_EVENT_UNKNOWN",
				"断点消息不存在（可能已被删除），请全量同步")
		}
		return nil, false, fmt.Errorf("查询断点消息失败: %w", err)
	}

	// 多取一条用于判断是否还有更多
	var rows []models.TextMessage
	err = s.db.WithContext(ctx).
		Where("created_at > ? OR (created_at = ? AND id > ?)",
			anchor.CreatedAt, anchor.CreatedAt, anchor.ID).
		Order("created_at ASC, id ASC").
		Limit(limit + 1).
		Find(&rows).Error
	if err != nil {
		return nil, false, fmt.Errorf("查询断点后消息失败: %w", err)
	}
	if len(rows) > limit {
		return rows[:limit], true, nil
	}
	return rows, false, nil
}
