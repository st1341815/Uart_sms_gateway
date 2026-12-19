package service

import (
	"context"
	"testing"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
)

// 会话消息接口要能区分「未读 / 已读」：Unread 由会话已读位点算出来，
// 位点推进（标记已读）之后同一批消息必须变成已读。
func TestGetConversationMessages_MarksUnreadByCursor(t *testing.T) {
	cursors, tms, _ := newCursorSvc(t)
	ctx := context.Background()

	seedTMS(t, tms, []models.TextMessage{
		{ID: "a1", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 1000, Content: "第一条"},
		{ID: "a2", To: "13800138000", Type: models.MessageTypeOutgoing,
			Status: models.MessageStatusSent, DeviceID: "sms1", CreatedAt: 2000, Content: "回一条"},
		{ID: "a3", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 3000, Content: "第二条"},
	})

	unreadOfMsgs := func() map[string]bool {
		t.Helper()
		msgs, err := tms.GetConversationMessages(ctx, "13800138000", "sms1")
		if err != nil {
			t.Fatalf("查会话消息失败: %v", err)
		}
		out := make(map[string]bool, len(msgs))
		for _, m := range msgs {
			out[m.ID] = m.Unread
		}
		return out
	}

	// 位点为空 = 全部 incoming 未读；outgoing 永远不算未读
	got := unreadOfMsgs()
	if !got["a1"] || !got["a3"] {
		t.Fatalf("标记已读前两条 incoming 都应为未读，实际 %v", got)
	}
	if got["a2"] {
		t.Fatalf("outgoing 不应被标未读，实际 %v", got)
	}

	// 标记已读到最新一条 → 同一批消息全部变已读
	if _, err := cursors.MarkRead(ctx, "sms1", "13800138000", "", "test"); err != nil {
		t.Fatalf("标记已读失败: %v", err)
	}
	got = unreadOfMsgs()
	if got["a1"] || got["a3"] {
		t.Fatalf("标记已读后 incoming 应全部为已读，实际 %v", got)
	}

	// 标记之后又来了新短信 → 只有新那条未读
	seedTMS(t, tms, []models.TextMessage{
		{ID: "a4", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 4000, Content: "新消息"},
	})
	got = unreadOfMsgs()
	if got["a1"] || got["a3"] || !got["a4"] {
		t.Fatalf("只应有 a4 未读，实际 %v", got)
	}
}

// deviceID 为空时返回的是「所有卡与对方的会话」，每条消息必须用它自己的
// device_id 去取位点——两张卡的位点独立，共用一条会把另一张卡判错。
func TestGetConversationMessages_UnreadPerDeviceWhenDeviceOmitted(t *testing.T) {
	cursors, tms, _ := newCursorSvc(t)
	ctx := context.Background()

	seedTMS(t, tms, []models.TextMessage{
		{ID: "b1", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 1000, Content: "卡1"},
		{ID: "b2", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms2", CreatedAt: 2000, Content: "卡2"},
	})

	// 只把 sms1 的会话标成已读
	if _, err := cursors.MarkRead(ctx, "sms1", "13800138000", "", "test"); err != nil {
		t.Fatalf("标记已读失败: %v", err)
	}

	msgs, err := tms.GetConversationMessages(ctx, "13800138000", "")
	if err != nil {
		t.Fatalf("查会话消息失败: %v", err)
	}
	got := make(map[string]bool, len(msgs))
	for _, m := range msgs {
		got[m.ID] = m.Unread
	}
	if got["b1"] {
		t.Fatalf("sms1 的 b1 已标记已读，不应为未读，实际 %v", got)
	}
	if !got["b2"] {
		t.Fatalf("sms2 的 b2 未标记，应仍为未读，实际 %v", got)
	}
}
