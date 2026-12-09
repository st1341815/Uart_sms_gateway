package service

import (
	"context"
	"testing"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

func newCursorSvc(t *testing.T) (*ConversationCursorService, *TextMessageService, *gorm.DB) {
	t.Helper()
	svc := newQuerySvc(t)
	return NewConversationCursorService(zap.NewNop(), svc.db), svc.textMessages, svc.db
}

// seedTMS 直接往 TextMessageService 里灌消息（seedMessages 收的是 ClientMessageService）。
func seedTMS(t *testing.T, tms *TextMessageService, msgs []models.TextMessage) {
	t.Helper()
	for i := range msgs {
		if err := tms.Save(context.Background(), &msgs[i]); err != nil {
			t.Fatalf("插入消息失败: %v", err)
		}
	}
}

// unreadOf 走真实查询路径（GetConversations）取未读数，
// 而不是直接查位点表——要验的是「用户看到的值」，不是内部状态。
func unreadOf(t *testing.T, tms *TextMessageService, deviceID, peer string) int64 {
	t.Helper()
	list, err := tms.GetConversations(context.Background())
	if err != nil {
		t.Fatalf("查会话失败: %v", err)
	}
	for _, c := range list {
		if c.DeviceID == deviceID && c.Peer == peer {
			return c.UnreadCount
		}
	}
	t.Fatalf("找不到会话 device=%q peer=%q", deviceID, peer)
	return 0
}

func TestEnsureSeeded_MarksHistoryReadAndIsIdempotent(t *testing.T) {
	cursors, tms, _ := newCursorSvc(t)
	ctx := context.Background()

	seedTMS(t, tms, []models.TextMessage{
		{ID: "h1", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 1000},
		{ID: "h2", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 2000},
	})

	// seed 之前：位点为空 = 一切都没读过
	if got := unreadOf(t, tms, "sms1", "13800138000"); got != 2 {
		t.Fatalf("seed 前应有 2 条未读，实际 %d", got)
	}

	n, err := cursors.EnsureSeeded(ctx)
	if err != nil {
		t.Fatalf("seed 失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("应为 1 个会话建位点，实际 %d", n)
	}
	if got := unreadOf(t, tms, "sms1", "13800138000"); got != 0 {
		t.Fatalf("seed 后历史会话应为 0 未读，实际 %d", got)
	}

	// 重跑：主键已存在，INSERT OR IGNORE 跳过
	n2, err := cursors.EnsureSeeded(ctx)
	if err != nil {
		t.Fatalf("二次 seed 失败: %v", err)
	}
	if n2 != 0 {
		t.Fatalf("二次 seed 不应再插入，实际 %d", n2)
	}
}

func TestUnread_IncreasesOnNewIncomingOnly(t *testing.T) {
	cursors, tms, _ := newCursorSvc(t)
	ctx := context.Background()

	seedTMS(t, tms, querySeed())
	if _, err := cursors.EnsureSeeded(ctx); err != nil {
		t.Fatalf("seed 失败: %v", err)
	}

	// 新收到的短信 → 未读 +1
	if err := tms.Save(ctx, &models.TextMessage{
		ID: "new-in", From: "13800138000", Type: models.MessageTypeIncoming,
		Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 9000,
	}); err != nil {
		t.Fatalf("插入失败: %v", err)
	}
	if got := unreadOf(t, tms, "sms1", "13800138000"); got != 1 {
		t.Fatalf("应有 1 条未读，实际 %d", got)
	}

	// 自己发出去的不算未读
	if err := tms.Save(ctx, &models.TextMessage{
		ID: "new-out", To: "13800138000", Type: models.MessageTypeOutgoing,
		Status: models.MessageStatusSent, DeviceID: "sms1", CreatedAt: 9500,
	}); err != nil {
		t.Fatalf("插入失败: %v", err)
	}
	if got := unreadOf(t, tms, "sms1", "13800138000"); got != 1 {
		t.Fatalf("发件不应计入未读，实际 %d", got)
	}
}

func TestMarkRead_DefaultToLatestAndOnlyForward(t *testing.T) {
	cursors, tms, _ := newCursorSvc(t)
	ctx := context.Background()

	seedTMS(t, tms, []models.TextMessage{
		{ID: "r1", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 1000},
		{ID: "r2", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 2000},
	})

	// 不带 messageId = 读到最新一条
	res, err := cursors.MarkRead(ctx, "sms1", "13800138000", "", "dev_test")
	if err != nil {
		t.Fatalf("标记已读失败: %v", err)
	}
	if !res.Advanced {
		t.Fatal("首次标记应推进位点")
	}
	if res.UnreadCount != 0 {
		t.Fatalf("标记后应为 0 未读，实际 %d", res.UnreadCount)
	}

	// 重复标记：位点没变化，不应报错也不应回退
	res2, err := cursors.MarkRead(ctx, "sms1", "13800138000", "", "dev_test")
	if err != nil {
		t.Fatalf("重复标记失败: %v", err)
	}
	if res2.Advanced {
		t.Fatal("位点未变化时不应标记为推进")
	}

	// 回退到更早的消息：守卫必须拦住，否则看过的消息会重新变未读
	res3, err := cursors.MarkRead(ctx, "sms1", "13800138000", "r1", "dev_test")
	if err != nil {
		t.Fatalf("回退标记失败: %v", err)
	}
	if res3.Advanced {
		t.Fatal("位点不允许回退")
	}
	if got := unreadOf(t, tms, "sms1", "13800138000"); got != 0 {
		t.Fatalf("回退后仍应为 0 未读，实际 %d", got)
	}
}

func TestMarkRead_SameMillisecondUsesIDAsTiebreaker(t *testing.T) {
	cursors, tms, db := newCursorSvc(t)
	ctx := context.Background()

	// 同一毫秒落两条收件（补发重试 / 串口批量回执的真实形态）
	seedTMS(t, tms, []models.TextMessage{
		{ID: "s-a", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 5000},
		{ID: "s-b", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 5000},
	})

	// 位点只到 s-a：同毫秒里字典序更大的 s-b 必须仍算未读。
	// 只比 created_at 的实现会在这里错误地报 0 未读。
	if err := db.Create(&models.ConversationReadCursor{
		DeviceID: "sms1", Peer: "13800138000", LastReadAt: 5000, LastReadID: "s-a",
	}).Error; err != nil {
		t.Fatalf("写位点失败: %v", err)
	}
	if got := unreadOf(t, tms, "sms1", "13800138000"); got != 1 {
		t.Fatalf("同毫秒未读应为 1，实际 %d", got)
	}

	// 标记到 s-a（等于当前位点）不应推进
	res, err := cursors.MarkRead(ctx, "sms1", "13800138000", "s-a", "dev_test")
	if err != nil {
		t.Fatalf("标记失败: %v", err)
	}
	if res.Advanced {
		t.Fatal("位点相同不应推进")
	}
	if res.UnreadCount != 1 {
		t.Fatalf("未读应仍为 1，实际 %d", res.UnreadCount)
	}

	// 标到 s-b 才真正读完
	res2, err := cursors.MarkRead(ctx, "sms1", "13800138000", "s-b", "dev_test")
	if err != nil {
		t.Fatalf("标记失败: %v", err)
	}
	if res2.UnreadCount != 0 {
		t.Fatalf("应为 0 未读，实际 %d", res2.UnreadCount)
	}
}

func TestMarkRead_RejectsForeignMessage(t *testing.T) {
	cursors, tms, _ := newCursorSvc(t)
	ctx := context.Background()

	seedTMS(t, tms, querySeed()) // m3 属于 sms2 / 13900139000

	// 消息不属于该会话
	_, err := cursors.MarkRead(ctx, "sms1", "13800138000", "m3", "dev_test")
	assertAPICode(t, err, "MESSAGE_NOT_IN_CONVERSATION")

	// 消息不存在
	_, err = cursors.MarkRead(ctx, "sms1", "13800138000", "nope", "dev_test")
	assertAPICode(t, err, "MESSAGE_NOT_FOUND")

	// 号码为空
	_, err = cursors.MarkRead(ctx, "sms1", "  ", "", "dev_test")
	assertAPICode(t, err, "MISSING_PEER")
}

func TestMarkAllRead_CoversEveryConversation(t *testing.T) {
	cursors, tms, _ := newCursorSvc(t)
	ctx := context.Background()

	seedTMS(t, tms, querySeed())
	if got := unreadOf(t, tms, "sms1", "13800138000"); got != 1 {
		t.Fatalf("seed 前 sms1 应有 1 条未读，实际 %d", got)
	}

	n, err := cursors.MarkAllRead(ctx, "", "dev_test")
	if err != nil {
		t.Fatalf("全部已读失败: %v", err)
	}
	if n != 2 {
		t.Fatalf("应为 2 个会话建位点，实际 %d", n)
	}
	if got := unreadOf(t, tms, "sms1", "13800138000"); got != 0 {
		t.Fatalf("sms1 应为 0 未读，实际 %d", got)
	}
	if got := unreadOf(t, tms, "sms2", "13900139000"); got != 0 {
		t.Fatalf("sms2 应为 0 未读，实际 %d", got)
	}

	// 按卡过滤：只标记 sms2 时，sms1 的新未读不受影响
	if err := tms.Save(ctx, &models.TextMessage{
		ID: "later", From: "13800138000", Type: models.MessageTypeIncoming,
		Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 8000,
	}); err != nil {
		t.Fatalf("插入失败: %v", err)
	}
	if _, err := cursors.MarkAllRead(ctx, "sms2", "dev_test"); err != nil {
		t.Fatalf("按卡标记失败: %v", err)
	}
	if got := unreadOf(t, tms, "sms1", "13800138000"); got != 1 {
		t.Fatalf("按卡标记不应影响 sms1，实际未读 %d", got)
	}
}

// 历史数据（DeviceID 列为 NULL）必须仍能聚合成会话并正常算未读：
// SQL 里 NULL <> ” 为 NULL（假），漏掉 COALESCE 会整条消失。
func TestConversations_HistoricalNullDeviceID(t *testing.T) {
	cursors, tms, db := newCursorSvc(t)
	ctx := context.Background()

	if err := db.Exec(`INSERT INTO text_messages
		(id, "from", "to", content, type, status, device_id, retry_until, created_at, updated_at)
		VALUES ('old1', '13600136000', '', '老短信', 'incoming', 'received', NULL, 0, 7000, 7000)`).Error; err != nil {
		t.Fatalf("插入历史数据失败: %v", err)
	}

	list, err := tms.GetConversations(ctx)
	if err != nil {
		t.Fatalf("查会话失败: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("历史会话不应被漏掉，实际 %d 个", len(list))
	}
	if list[0].DeviceID != "" {
		t.Fatalf("历史会话 deviceId 应为空串，实际 %q", list[0].DeviceID)
	}
	if list[0].UnreadCount != 1 {
		t.Fatalf("历史会话应有 1 条未读，实际 %d", list[0].UnreadCount)
	}

	// 位点键同样用空串，标完应为 0
	if _, err := cursors.MarkRead(ctx, "", "13600136000", "", "dev_test"); err != nil {
		t.Fatalf("标记历史会话失败: %v", err)
	}
	if got := unreadOf(t, tms, "", "13600136000"); got != 0 {
		t.Fatalf("标记后应为 0 未读，实际 %d", got)
	}
}

// MarkAllRead 带 deviceId 时必须只影响那一张卡：
// 用户在多卡场景下点「这张卡全部已读」，不该把另一张卡的未读一起清掉
// （那等于把还没看的短信静默作废）。
func TestMarkAllRead_ScopedToSingleDevice(t *testing.T) {
	svc := newQuerySvc(t)
	cursors := NewConversationCursorService(zap.NewNop(), svc.db)
	tms := svc.textMessages
	ctx := context.Background()

	seedTMS(t, tms, []models.TextMessage{
		{ID: "s1-old", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 1000},
		{ID: "s2-old", From: "13900139000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms2", CreatedAt: 1000},
	})
	if _, err := cursors.EnsureSeeded(ctx); err != nil {
		t.Fatalf("seed 失败: %v", err)
	}
	// 两张卡各来一条新的
	seedTMS(t, tms, []models.TextMessage{
		{ID: "s1-new", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 2000},
		{ID: "s2-new", From: "13900139000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms2", CreatedAt: 2000},
	})
	if n := unreadOf(t, tms, "sms1", "13800138000"); n != 1 {
		t.Fatalf("sms1 新消息应未读 1 条，实际 %d", n)
	}

	if _, err := cursors.MarkAllRead(ctx, "sms1", "dev_test"); err != nil {
		t.Fatalf("全部已读失败: %v", err)
	}
	if n := unreadOf(t, tms, "sms1", "13800138000"); n != 0 {
		t.Fatalf("sms1 应已清零，实际 %d", n)
	}
	if n := unreadOf(t, tms, "sms2", "13900139000"); n != 1 {
		t.Fatalf("sms2 不该被影响，应仍为 1，实际 %d", n)
	}
}
