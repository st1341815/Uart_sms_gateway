package service

import (
	"context"
	"fmt"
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

	// 按客户端设备的每分钟计数（内存滑动窗口，重启即重置；日维度由数据库兜底）
	mu            sync.Mutex
	deviceWindows map[string][]time.Time
}

func NewClientMessageService(
	logger *zap.Logger,
	db *gorm.DB,
	dm *DeviceManager,
	tpl *TemplateService,
) *ClientMessageService {
	return &ClientMessageService{
		logger:        logger,
		db:            db,
		deviceManager: dm,
		templates:     tpl,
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

// Send 执行发送：手机号校验 → 内容准备 → 选卡 → 双维度限流 → 提交串口 → 落库。
func (s *ClientMessageService) Send(
	ctx context.Context,
	dev *models.ClientDevice,
	req ClientSendRequest,
	clientIP string,
) (*ClientSendResult, error) {
	// 1. 手机号
	phone := normalizePhone(req.Phone)
	if phone == "" {
		return nil, s.reject(ctx, dev, req, clientIP,
			NewAPIError(400, "INVALID_PHONE", "手机号不能为空"))
	}
	if !phoneRe.MatchString(phone) {
		return nil, s.reject(ctx, dev, req, clientIP,
			NewAPIError(400, "INVALID_PHONE", "手机号格式非法（需为 11 位中国大陆手机号）"))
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
