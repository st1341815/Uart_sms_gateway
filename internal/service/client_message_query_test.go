package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"go.uber.org/zap"
)

// newQuerySvc 建一个能查会话的客户端服务（两张假卡 sms1/sms2）。
func newQuerySvc(t *testing.T) *ClientMessageService {
	t.Helper()
	svc := newClientMsgSvc(t, newTestDM())
	if err := svc.db.AutoMigrate(&models.TextMessage{}, &models.ConversationReadCursor{}); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	// 共享内存库，先清干净
	if err := svc.db.Where("1 = 1").Delete(&models.TextMessage{}).Error; err != nil {
		t.Fatalf("清理 text_messages 失败: %v", err)
	}
	if err := svc.db.Where("1 = 1").Delete(&models.ConversationReadCursor{}).Error; err != nil {
		t.Fatalf("清理 conversation_read_cursors 失败: %v", err)
	}
	return svc
}

func fmtID(i int) string { return fmt.Sprintf("%d", i) }

func seedMessages(t *testing.T, svc *ClientMessageService, msgs []models.TextMessage) {
	t.Helper()
	tms := NewTextMessageService(zap.NewNop(), repo.NewTextMessageRepo(svc.db))
	for i := range msgs {
		if err := tms.Save(context.Background(), &msgs[i]); err != nil {
			t.Fatalf("插入消息失败: %v", err)
		}
	}
}

// 两条通信线：13800138000 同时和 sms1 有往来，13900139000 只在 sms2 上。
func querySeed() []models.TextMessage {
	return []models.TextMessage{
		{ID: "m1", From: "13800138000", Content: "你好", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 1000},
		{ID: "m2", To: "13800138000", Content: "收到", Type: models.MessageTypeOutgoing,
			Status: models.MessageStatusSent, DeviceID: "sms1", CreatedAt: 2000},
		{ID: "m3", From: "13900139000", Content: "hi", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms2", CreatedAt: 3000},
	}
}

func TestClientListConversations_GroupByDeviceAndPeer(t *testing.T) {
	svc := newQuerySvc(t)
	seedMessages(t, svc, querySeed())
	ctx := context.Background()

	all, err := svc.ListConversations(ctx, "")
	if err != nil {
		t.Fatalf("查全部会话失败: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("应有 2 个会话（每张卡一个），实际 %d", len(all))
	}

	only1, err := svc.ListConversations(ctx, "sms1")
	if err != nil {
		t.Fatalf("按卡过滤失败: %v", err)
	}
	if len(only1) != 1 {
		t.Fatalf("sms1 应只有 1 个会话，实际 %d", len(only1))
	}
	if only1[0].Peer != "13800138000" {
		t.Fatalf("对方号码不对: %s", only1[0].Peer)
	}
	if only1[0].MessageCount != 2 {
		t.Fatalf("会话应有 2 条消息，实际 %d", only1[0].MessageCount)
	}
	// 最后一条应是最新的那条（收件而非发件）
	if only1[0].LastMessage.ID != "m2" {
		t.Fatalf("LastMessage 应为 m2，实际 %s", only1[0].LastMessage.ID)
	}
}

func TestClientListConversations_UnknownDevice(t *testing.T) {
	svc := newQuerySvc(t)
	_, err := svc.ListConversations(context.Background(), "sms404")
	assertAPICode(t, err, "DEVICE_NOT_FOUND")
}

func TestClientListMessages_ReturnsNewestTailInAscendingOrder(t *testing.T) {
	svc := newQuerySvc(t)
	ctx := context.Background()

	// 15 条，limit=10 应返回最后 10 条（m6..m15），且仍是时间正序
	msgs := make([]models.TextMessage, 0, 15)
	for i := 1; i <= 15; i++ {
		msgs = append(msgs, models.TextMessage{
			ID:        fmtID(i),
			From:      "13800138000",
			Content:   "第" + fmtID(i) + "条",
			Type:      models.MessageTypeIncoming,
			Status:    models.MessageStatusReceived,
			DeviceID:  "sms1",
			CreatedAt: int64(i) * 1000,
		})
	}
	seedMessages(t, svc, msgs)

	got, err := svc.ListMessages(ctx, "13800138000", "sms1", 10)
	if err != nil {
		t.Fatalf("查消息失败: %v", err)
	}
	if len(got) != 10 {
		t.Fatalf("应返回 10 条，实际 %d", len(got))
	}
	if got[0].CreatedAt != 6000 {
		t.Fatalf("应取最新 10 条（首条 m6），实际首条时间 %d", got[0].CreatedAt)
	}
	for i := 1; i < len(got); i++ {
		if got[i].CreatedAt < got[i-1].CreatedAt {
			t.Fatal("返回顺序应为时间正序")
		}
	}
}

func TestClientListMessages_EmptyPeerAndCap(t *testing.T) {
	svc := newQuerySvc(t)
	ctx := context.Background()

	_, err := svc.ListMessages(ctx, "   ", "sms1", 10)
	assertAPICode(t, err, "MISSING_PEER")

	// limit 超过上限时被夹到 MaxClientMessagePageSize，不报错
	msgs := make([]models.TextMessage, 0, MaxClientMessagePageSize+5)
	for i := 0; i < MaxClientMessagePageSize+5; i++ {
		msgs = append(msgs, models.TextMessage{
			ID:        "cap-" + fmtID(i),
			From:      "13700137000",
			Type:      models.MessageTypeIncoming,
			Status:    models.MessageStatusReceived,
			DeviceID:  "sms1",
			CreatedAt: int64(i + 1),
		})
	}
	seedMessages(t, svc, msgs)

	got, err := svc.ListMessages(ctx, "13700137000", "sms1", 99999)
	if err != nil {
		t.Fatalf("查消息失败: %v", err)
	}
	if len(got) != MaxClientMessagePageSize {
		t.Fatalf("应被夹到 %d 条，实际 %d", MaxClientMessagePageSize, len(got))
	}
}
