package service

import (
	"context"
	"testing"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"go.uber.org/zap"
)

func newTestHub() *EventHub { return NewEventHub(zap.NewNop()) }

func TestEventHub_PublishFanout(t *testing.T) {
	hub := newTestHub()
	sub1, un1 := hub.Subscribe()
	defer un1()
	sub2, un2 := hub.Subscribe()
	defer un2()

	if n := hub.SubscriberCount(); n != 2 {
		t.Fatalf("应有两个订阅者，实际 %d", n)
	}

	msg := models.TextMessage{ID: "m1", From: "13800138000", DeviceID: "sms1",
		Type: models.MessageTypeIncoming, CreatedAt: 1000}
	hub.PublishMessage(msg)

	for i, sub := range []*eventSubscriber{sub1, sub2} {
		select {
		case ev := <-sub.Events():
			if ev.Type != EventTypeMessage || ev.ID != "m1" {
				t.Fatalf("订阅者%d 收到的事件不对: %+v", i+1, ev)
			}
			data, ok := ev.Data.(clientMessageEvent)
			if !ok {
				t.Fatalf("订阅者%d 事件载荷类型不对", i+1)
			}
			// peer 必须是「对方号码」而不是自己：incoming 取 from
			if data.Peer != "13800138000" {
				t.Fatalf("订阅者%d peer 算错: %s", i+1, data.Peer)
			}
			if data.Device != "sms1" {
				t.Fatalf("订阅者%d deviceId 算错: %s", i+1, data.Device)
			}
		default:
			t.Fatalf("订阅者%d 没收到事件", i+1)
		}
	}
}

// 慢客户端必须被丢弃，且**不能**拖慢发布方。
// 这是硬要求：发布发生在短信入库主路径上。
func TestEventHub_DropsSlowSubscriberWithoutBlocking(t *testing.T) {
	hub := newTestHub()
	slow, unslow := hub.Subscribe()
	defer unslow()
	fast, unfast := hub.Subscribe()
	defer unfast()

	// 塞满两个订阅者的缓冲，slow 之后一直不读
	for i := 0; i < eventBufferPerClient; i++ {
		hub.Publish(ClientEvent{Type: EventTypeMessage, ID: "fill"})
	}

	done := make(chan struct{})
	go func() {
		// 再来一条：两个都满 → 丢弃；这一步必须立刻返回
		hub.Publish(ClientEvent{Type: EventTypeMessage, ID: "overflow"})
		close(done)
	}()
	<-done

	// 把 fast 抽干（验证它没被 slow 拖住，每条都完整拿到）
	for i := 0; i < eventBufferPerClient; i++ {
		ev := <-fast.Events()
		if ev.ID != "fill" {
			t.Fatalf("fast 第 %d 条事件不对: %s", i, ev.ID)
		}
	}

	if !slow.TakeDropped() {
		t.Fatal("slow 订阅者应被标记为已丢弃")
	}
	if slow.TakeDropped() {
		t.Fatal("TakeDropped 应清除标记，第二次应返回 false")
	}

	// fast 已经抽干，应该能正常收到新事件
	hub.Publish(ClientEvent{Type: EventTypeMessage, ID: "after"})
	select {
	case ev := <-fast.Events():
		if ev.ID != "after" {
			t.Fatalf("fast 收到的事件不对: %s", ev.ID)
		}
	default:
		t.Fatal("fast 应能收到事件")
	}
}

func TestEventHub_UnsubscribeStopsDelivery(t *testing.T) {
	hub := newTestHub()
	sub, unsub := hub.Subscribe()
	unsub()
	unsub() // 幂等

	if n := hub.SubscriberCount(); n != 0 {
		t.Fatalf("退订后应无订阅者，实际 %d", n)
	}
	select {
	case <-sub.Closed():
	default:
		t.Fatal("退订应关闭 Closed 通道")
	}

	hub.Publish(ClientEvent{Type: EventTypeMessage, ID: "x"})
	select {
	case ev := <-sub.Events():
		t.Fatalf("退订后不该再收到事件: %s", ev.ID)
	default:
	}
}

func TestEventHub_NilSafe(t *testing.T) {
	// 未接推送链路的服务（测试、单机工具）里 publisher 可能是 nil
	var hub *EventHub
	hub.PublishMessage(models.TextMessage{ID: "m"})
	hub.Publish(ClientEvent{Type: EventTypeReset})
}

// ---- 断线补齐 ----

func TestMessagesSince_CompositeCursorTiebreaksSameMillisecond(t *testing.T) {
	svc := newQuerySvc(t)
	tms := svc.textMessages
	ctx := context.Background()

	// 同一毫秒三条，只能按 id 定序
	seedTMS(t, tms, []models.TextMessage{
		{ID: "a", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 5000},
		{ID: "b", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 5000},
		{ID: "c", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 5000},
		{ID: "d", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 6000},
	})

	got, truncated, err := svc.MessagesSince(ctx, "b", 10)
	if err != nil {
		t.Fatalf("补齐查询失败: %v", err)
	}
	if truncated {
		t.Fatal("不该被判为截断")
	}
	if len(got) != 2 || got[0].ID != "c" || got[1].ID != "d" {
		ids := make([]string, len(got))
		for i := range got {
			ids[i] = got[i].ID
		}
		t.Fatalf("应补 c、d，实际 %v", ids)
	}
}

func TestMessagesSince_TruncatedWhenTooMany(t *testing.T) {
	svc := newQuerySvc(t)
	tms := svc.textMessages
	ctx := context.Background()

	msgs := make([]models.TextMessage, 0, 5)
	msgs = append(msgs, models.TextMessage{ID: "anchor", From: "13800138000",
		Type: models.MessageTypeIncoming, Status: models.MessageStatusReceived,
		DeviceID: "sms1", CreatedAt: 1})
	for i := 0; i < 5; i++ {
		msgs = append(msgs, models.TextMessage{ID: "x" + fmtID(i), From: "13800138000",
			Type: models.MessageTypeIncoming, Status: models.MessageStatusReceived,
			DeviceID: "sms1", CreatedAt: int64(10 + i)})
	}
	seedTMS(t, tms, msgs)

	_, truncated, err := svc.MessagesSince(ctx, "anchor", 3)
	if err != nil {
		t.Fatalf("补齐查询失败: %v", err)
	}
	if !truncated {
		t.Fatal("落后超过 limit 时应判为截断")
	}
}

func TestMessagesSince_UnknownAnchor(t *testing.T) {
	svc := newQuerySvc(t)
	_, _, err := svc.MessagesSince(context.Background(), "deleted-id", 10)
	assertAPICode(t, err, "LAST_EVENT_UNKNOWN")
}
