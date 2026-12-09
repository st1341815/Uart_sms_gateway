package service

import (
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"go.uber.org/zap"
)

// 客户端推送事件类型。
const (
	// EventTypeMessage 新短信入库。Data 为 clientMessageEvent。
	EventTypeMessage = "message"
	// EventTypeReset 客户端落下的太多，让客户端走 REST 全量同步。
	// 收到后应当丢弃本地缓存重新拉 /conversations。
	EventTypeReset = "reset"
)

// ClientEvent 推给客户端的单条事件。
//
// ID 就是 TextMessage.ID：SSE 的 id 字段与重连时的 Last-Event-ID 用的都是它，
// 因此「事件 id」与「业务主键」同源，不需要额外的游标表。
type ClientEvent struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	Data any    `json:"data,omitempty"`
}

// clientMessageEvent 新短信事件的载荷。
//
// 特意带上 Peer：客户端收到后要把它塞进哪个会话，取决于「卡 + 对方号码」，
// 让服务端算好再发，客户端就不用重复实现  incoming→from / outgoing→to 这套规则
// （两边规则一旦漂移，消息就会落到错误的会话里）。
type clientMessageEvent struct {
	Message models.TextMessage `json:"message"`
	Peer    string             `json:"peer"`
	Device  string             `json:"deviceId"`
}

// eventSubscriber 一个已连接的客户端。
type eventSubscriber struct {
	ch chan ClientEvent

	// dropped 表示「曾经因为缓冲区满而丢过事件」。
	// 只丢不推是危险的：客户端会静默缺一条短信，界面上看不出来。
	// 所以丢过之后，下一次成功写出时补一个 reset，让客户端全量重拉。
	dropped atomic.Bool

	closeOnce sync.Once
	closed    chan struct{}
}

// EventHub 客户端事件的进程内广播中心。
//
// 单实例部署，不做跨进程分发：这个项目是自托管的单进程服务，
// 引入 Redis/MQ 只会让「一条短信来了要通知谁」变成分布式问题。
type EventHub struct {
	logger *zap.Logger

	mu   sync.RWMutex
	subs map[*eventSubscriber]struct{}
}

// eventBufferPerClient 每个客户端的缓冲深度。
//
// 32 是权衡：够吸收一次突发（例如开机后补发一批积压短信），
// 又不至于让一台卡死的手机在服务端占太多内存。
const eventBufferPerClient = 32

func NewEventHub(logger *zap.Logger) *EventHub {
	return &EventHub{
		logger: logger,
		subs:   make(map[*eventSubscriber]struct{}),
	}
}

// Subscribe 注册一个订阅者，返回值 unsubscribe 必须调用（通常 defer）。
func (h *EventHub) Subscribe() (*eventSubscriber, func()) {
	sub := &eventSubscriber{
		ch:     make(chan ClientEvent, eventBufferPerClient),
		closed: make(chan struct{}),
	}
	h.mu.Lock()
	h.subs[sub] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, sub)
			h.mu.Unlock()
			sub.closeOnce.Do(func() { close(sub.closed) })
		})
	}
	return sub, unsubscribe
}

// Publish 广播一条事件。
//
// **绝不阻塞**：短信入库的主路径会调到这里，任何一台慢手机都不允许拖住
// 收短信。缓冲满就丢，并给那个订阅者打上 dropped 标记。
func (h *EventHub) Publish(ev ClientEvent) {
	if h == nil {
		return
	}

	h.mu.RLock()
	subs := make([]*eventSubscriber, 0, len(h.subs))
	for s := range h.subs {
		subs = append(subs, s)
	}
	h.mu.RUnlock()

	for _, s := range subs {
		select {
		case s.ch <- ev:
		case <-s.closed:
			// 已退订，跳过
		default:
			s.dropped.Store(true)
			h.logger.Warn("客户端推送缓冲已满，丢弃事件",
				zap.String("type", ev.Type), zap.String("id", ev.ID))
		}
	}
}

// NewMessageEvent 构造一条新短信事件。
//
// peer 在这里算好而不是让客户端算：两边规则一旦漂移，消息就会落到错误的会话里。
func NewMessageEvent(msg models.TextMessage) ClientEvent {
	return ClientEvent{
		Type: EventTypeMessage,
		ID:   msg.ID,
		Data: clientMessageEvent{
			Message: msg,
			Peer:    messagePeer(&msg),
			Device:  msg.DeviceID,
		},
	}
}

// PublishMessage 推送一条新短信。实现了 TextMessagePublisher。
func (h *EventHub) PublishMessage(msg models.TextMessage) {
	if h == nil {
		return
	}
	h.Publish(NewMessageEvent(msg))
}

// SubscriberCount 当前在线订阅数（仅用于日志/自检）。
func (h *EventHub) SubscriberCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}

// TakeDropped 读取并清除丢弃标记。
func (s *eventSubscriber) TakeDropped() bool {
	return s.dropped.Swap(false)
}

// Events 事件通道（只读消费）。
func (s *eventSubscriber) Events() <-chan ClientEvent { return s.ch }

// Closed 退订信号。
func (s *eventSubscriber) Closed() <-chan struct{} { return s.closed }

// messagePeer 取一条消息的「对方号码」。
//
// 这是全系统唯一的一处定义：conversationAggregateSQL 里的 CASE 表达式、
// ConversationCursorService 的 msgPeerOf、这里的推送载荷都指向它。
// 三处若各写一份，早晚会漂移成「推送落到 A 会话、点进去在 B 会话」。
func messagePeer(msg *models.TextMessage) string {
	if msg.Type == models.MessageTypeIncoming {
		return msg.From
	}
	return msg.To
}

// SSEMessage 把事件编码成 SSE 帧。
//
// 格式严格按规范：`event:` / `id:` / `data:` 三种字段，data 可多行，帧以空行结束。
// 只允许写 UTF-8，换行会被拆进 data 的多行里（客户端会自动拼回）。
func (ev ClientEvent) SSEMessage() ([]byte, error) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, len(payload)+64)
	if ev.ID != "" {
		buf = append(buf, "id: "...)
		buf = append(buf, ev.ID...)
		buf = append(buf, '\n')
	}
	buf = append(buf, "event: "...)
	buf = append(buf, ev.Type...)
	buf = append(buf, '\n')
	buf = append(buf, "data: "...)
	buf = append(buf, payload...)
	buf = append(buf, '\n', '\n')
	return buf, nil
}
