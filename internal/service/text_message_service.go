package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

// TextMessagePublisher 短信落库后的推送目标（由 EventHub 实现）。
//
// 用接口而不是直接依赖 EventHub：TextMessageService 在几十个测试里被直接构造，
// 硬依赖一个具体类型会把推送的复杂度传染给所有不关心推送的测试。
type TextMessagePublisher interface {
	PublishMessage(msg models.TextMessage)
}

// TextMessageService 短信服务
type TextMessageService struct {
	repo   *repo.TextMessageRepo
	logger *zap.Logger

	publisher TextMessagePublisher
}

// NewTextMessageService 创建短信服务实例
func NewTextMessageService(logger *zap.Logger, repo *repo.TextMessageRepo) *TextMessageService {
	return &TextMessageService{
		repo:   repo,
		logger: logger,
	}
}

// SetPublisher 注入推送器。nil 表示不推送（测试与不关心实时性的场景）。
func (s *TextMessageService) SetPublisher(p TextMessagePublisher) {
	s.publisher = p
}

// Stats 统计信息
type Stats struct {
	TotalCount    int64 `json:"totalCount"`
	IncomingCount int64 `json:"incomingCount"`
	OutgoingCount int64 `json:"outgoingCount"`
	TodayCount    int64 `json:"todayCount"`
}

// Conversation 会话信息
type Conversation struct {
	Peer string `json:"peer"` // 对方号码
	// DeviceID 该会话归属的收发设备（sms1/sms2...）。
	// 同一号码可能同时与两张卡有往来，因此会话的唯一键是「设备 + 对方号码」，
	// 前端据此按卡分组展示。历史数据（deviceId 字段引入前）为空串。
	DeviceID     string              `json:"deviceId"`
	LastMessage  *models.TextMessage `json:"lastMessage"`  // 最后一条消息
	MessageCount int64               `json:"messageCount"` // 消息总数
	// UnreadCount 未读条数，只统计 incoming：自己发出去的不需要「读」。
	// 已读基准来自 conversation_read_cursors 的 (last_read_at, last_read_id) 位点。
	UnreadCount int64 `json:"unreadCount"`
}

// conversationKey 会话分组键：设备 + 对方号码。
// 用 \x00 分隔，避免号码里出现分隔符导致的键碰撞。
func conversationKey(deviceID, peer string) string {
	return deviceID + "\x00" + peer
}

// Save 保存短信记录
func (s *TextMessageService) Save(ctx context.Context, msg *models.TextMessage) error {
	if err := s.repo.Save(ctx, msg); err != nil {
		s.logger.Error("保存短信记录失败", zap.Error(err), zap.String("id", msg.ID))
		return fmt.Errorf("保存短信记录失败: %w", err)
	}

	// 落库之后才推送：客户端收到推送去查库必须能查到，否则会出现
	// 「先收到通知、刷新却看不到这条」的竞态。
	s.publish(*msg)
	return nil
}

// Get 获取单条短信记录
func (s *TextMessageService) Get(ctx context.Context, id string) (*models.TextMessage, error) {
	msg, err := s.repo.FindById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("短信记录不存在")
		}
		s.logger.Error("获取短信记录失败", zap.Error(err), zap.String("id", id))
		return nil, fmt.Errorf("获取短信记录失败: %w", err)
	}
	return &msg, nil
}

// Delete 删除单条短信记录
func (s *TextMessageService) Delete(ctx context.Context, id string) error {
	if err := s.repo.DeleteById(ctx, id); err != nil {
		s.logger.Error("删除短信记录失败", zap.Error(err), zap.String("id", id))
		return fmt.Errorf("删除短信记录失败: %w", err)
	}
	s.logger.Info("删除短信记录成功", zap.String("id", id))
	return nil
}

// Clear 清空所有短信记录
func (s *TextMessageService) Clear(ctx context.Context) error {
	db := s.repo.GetDB(ctx)
	if err := db.Where("1 = 1").Delete(&models.TextMessage{}).Error; err != nil {
		s.logger.Error("清空短信记录失败", zap.Error(err))
		return fmt.Errorf("清空短信记录失败: %w", err)
	}
	s.logger.Info("清空短信记录成功")
	return nil
}

// GetStats 获取统计信息
func (s *TextMessageService) GetStats(ctx context.Context) (*Stats, error) {
	db := s.repo.GetDB(ctx)

	stats := &Stats{}

	// 总数
	if err := db.Model(&models.TextMessage{}).Count(&stats.TotalCount).Error; err != nil {
		return nil, fmt.Errorf("统计总数失败: %w", err)
	}

	// 接收数量
	if err := db.Model(&models.TextMessage{}).Where("type = ?", "incoming").Count(&stats.IncomingCount).Error; err != nil {
		return nil, fmt.Errorf("统计接收数量失败: %w", err)
	}

	// 发送数量
	if err := db.Model(&models.TextMessage{}).Where("type = ?", "outgoing").Count(&stats.OutgoingCount).Error; err != nil {
		return nil, fmt.Errorf("统计发送数量失败: %w", err)
	}

	// 今日数量（按 created_at 字段）
	// 注意：不能用 time.Now().Truncate(24*time.Hour)——那是对 UTC epoch 取整，
	// 在 UTC+8 下统计的其实是「北京时间 08:00 之后」，每天都会错。
	now := time.Now()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).UnixMilli()
	if err := db.Model(&models.TextMessage{}).Where("created_at >= ?", todayStart).Count(&stats.TodayCount).Error; err != nil {
		return nil, fmt.Errorf("统计今日数量失败: %w", err)
	}

	return stats, nil
}

func (s *TextMessageService) UpdateStatusById(ctx context.Context, id string, status models.MessageStatus) error {
	return s.repo.UpdateColumnsById(ctx, id, map[string]interface{}{
		"status": status,
	})
}

// UpdateStatusIfSending 仅当当前状态为 sending 时才更新，返回受影响行数。
// 用于「超时置 unknown」：如果设备回执正好先到并已改成 sent/failed，
// 这里就不会覆盖它（避免把成功的结果盖成 unknown）。
func (s *TextMessageService) UpdateStatusIfSending(ctx context.Context, id string, status models.MessageStatus) (int64, error) {
	db := s.repo.GetDB(ctx)
	res := db.Model(&models.TextMessage{}).
		Where("id = ? AND status = ?", id, models.MessageStatusSending).
		Update("status", status)
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// publish 推送一条已落库的消息。
func (s *TextMessageService) publish(msg models.TextMessage) {
	if s.publisher == nil {
		return
	}
	// gorm 的 autoCreateTime 在 Save 时回填，但走了自定义路径或显式赋值时
	// 仍可能为 0；推送里带 0 会让客户端把它排到会话最前面。
	if msg.CreatedAt == 0 {
		msg.CreatedAt = time.Now().UnixMilli()
	}
	s.publisher.PublishMessage(msg)
}

// ExpireStaleSending 把「卡在 sending 超过 timeout」的记录置为 unknown。
//
// 背景：SendSMS 写串口成功后就置 sending，等设备异步回 sms_send_result 再改成
// sent/failed。若设备固件丢包、模块重启，回执永远不来，这条记录会永远显示
// 「发送中」——既误导用户，也没法区分「没发出去」和「发出去了但没回执」。
//
// 返回值：被更新的条数。
func (s *TextMessageService) ExpireStaleSending(ctx context.Context, timeout time.Duration) (int64, error) {
	db := s.repo.GetDB(ctx)
	cutoff := time.Now().Add(-timeout).UnixMilli()

	res := db.Model(&models.TextMessage{}).
		Where("status = ? AND created_at < ?", models.MessageStatusSending, cutoff).
		Update("status", models.MessageStatusUnknown)
	if res.Error != nil {
		return 0, fmt.Errorf("超时扫描失败: %w", res.Error)
	}
	if res.RowsAffected > 0 {
		s.logger.Warn("短信发送超时未收到设备回执，状态置为 unknown",
			zap.Int64("count", res.RowsAffected),
			zap.Duration("timeout", timeout))
	}
	return res.RowsAffected, nil
}

// conversationAggregateSQL 会话列表的聚合查询。
//
// # 为什么推给 SQL
//
// 旧实现是 `db.Order("created_at DESC").Find(&messages)` 把整表物化进
// Go，再在内存里 map 分组。分组本身（O(n)）很便宜，真正贵的是物化：
// 30 万条 × 约 500 字节 ≈ 150MB 常驻结构体 + 一次大 GC，而结果只有几百个
// 会话。SQLite 侧同样要扫全表，但它的行是紧凑二进制，且分组后只回传几百行。
//
// # 几个不能省的细节
//
//   - COALESCE(device_id,”)：DeviceID 列允许 NULL（该字段引入前的历史数据），
//     而 SQLite 里 NULL = ” / NULL <> ” 全为假，不 COALESCE 会让那些历史
//     会话被拆成空组或整条漏掉。
//   - 最后一条消息用 ROW_NUMBER() 取，**不能**用 MAX(created_at) 回表 JOIN：
//     补发重试与串口批量回执会在同一毫秒落多条，等值 JOIN 会把会话数翻倍。
//     排序键带上 id 才能在毫秒内定序。
//   - 未读只数 incoming：自己发出去的不需要读。位点可以推进到 outgoing
//     （用户看到自己发的最后一条即视为看过），因为它只影响比较基准，
//     不会把之后收到的消息误判成已读。
//   - 位点比较用 (created_at, id) 复合，理由同上：同毫秒多条时只比时间会
//     把后半批漏成未读。
//
// # 实测性能与拐点
//
// 当前只有 (device_id / from / to / type / status) 这类单列索引，而聚合按
// CASE 表达式分组、窗口按 (COALESCE(device_id,”), CASE...) 分区，
// 现有索引一个都用不上——全表扫是这段 SQL 的设计前提，不是遗漏。
//
// 实测（x86 沙箱，modernc 纯 Go SQLite，比 C 版慢 3~5 倍）：
//
//	5 万条 / 600 会话 → 约 200ms（其中窗口排序约占 145ms）
//	1 万条            → 约 40ms
//
// 个人场景一年几千条短信，打开首页的感知延迟在 50ms 内，够用。
// 真正的拐点在十万条以上：那时该做的是**会话物化表**（收短信时增量 upsert
// 会话行），而不是继续调这条 SQL —— 索引救不了按 CASE 表达式分组的聚合。
// 已行过这一步的替代方案是拆成「聚合 + 二次取最后一条」两次全表扫（约减半），
// 但复杂度和收益不成比例，没做。
const conversationAggregateSQL = `
WITH base AS (
  SELECT * FROM (
    SELECT COALESCE(device_id, '') AS dev,
           CASE WHEN type = 'incoming' THEN "from" ELSE "to" END AS peer,
           id, "from", "to", content, type, status,
           retry_until, created_at, updated_at
    FROM text_messages
  ) WHERE peer <> ''
),
joined AS (
  -- 位点在这里并进来：后面三个窗口聚合都要用它，提前 JOIN 省一次全表扫描
  SELECT base.*,
         COALESCE(r.last_read_at, 0)  AS lra,
         COALESCE(r.last_read_id, '') AS lrid
  FROM base
  LEFT JOIN conversation_read_cursors r
    ON r.device_id = base.dev AND r.peer = base.peer
),
w AS (
  -- 三个窗口函数共用同一个 PARTITION BY：SQLite 只排一次序，
  -- 比「聚合 CTE + 排名 CTE + 未读 CTE」各扫一遍全表快得多。
  SELECT joined.*,
         COUNT(*) OVER (PARTITION BY dev, peer) AS message_count,
         SUM(CASE WHEN type = 'incoming'
                   AND (created_at > lra OR (created_at = lra AND id > lrid))
                  THEN 1 ELSE 0 END)
           OVER (PARTITION BY dev, peer) AS unread_count,
         ROW_NUMBER() OVER (
           PARTITION BY dev, peer ORDER BY created_at DESC, id DESC
         ) AS rn
  FROM joined
)
SELECT
  dev                        AS device_id,
  peer                       AS peer,
  message_count              AS message_count,
  COALESCE(unread_count, 0)  AS unread_count,
  id                         AS id,
  COALESCE("from", '')       AS from_addr,
  COALESCE("to", '')         AS to_addr,
  COALESCE(content, '')      AS content,
  COALESCE(type, '')         AS msg_type,
  COALESCE(status, '')       AS status,
  dev                        AS msg_device_id,
  COALESCE(retry_until, 0)   AS retry_until,
  created_at                 AS created_at,
  COALESCE(updated_at, 0)    AS updated_at
FROM w
WHERE rn = 1
ORDER BY created_at DESC, id DESC
`

// conversationRow conversationAggregateSQL 的行结构（列名显式映射，不靠推断）
type conversationRow struct {
	DeviceID     string `gorm:"column:device_id"`
	Peer         string `gorm:"column:peer"`
	MessageCount int64  `gorm:"column:message_count"`
	UnreadCount  int64  `gorm:"column:unread_count"`

	ID          string `gorm:"column:id"`
	FromAddr    string `gorm:"column:from_addr"`
	ToAddr      string `gorm:"column:to_addr"`
	Content     string `gorm:"column:content"`
	Type        string `gorm:"column:msg_type"`
	Status      string `gorm:"column:status"`
	MsgDeviceID string `gorm:"column:msg_device_id"`
	RetryUntil  int64  `gorm:"column:retry_until"`
	CreatedAt   int64  `gorm:"column:created_at"`
	UpdatedAt   int64  `gorm:"column:updated_at"`
}

// GetConversations 获取会话列表。
//
// 会话的唯一键是「设备 + 对方号码」：同一号码可能同时与两张卡有往来
// （国内卡 + 境外卡），只按号码聚合会把两条独立的通信线搅成一条，
// 界面上也没法区分来源卡。
func (s *TextMessageService) GetConversations(ctx context.Context) ([]*Conversation, error) {
	db := s.repo.GetDB(ctx)

	var rows []conversationRow
	if err := db.Raw(conversationAggregateSQL).Scan(&rows).Error; err != nil {
		s.logger.Error("获取会话列表失败", zap.Error(err))
		return nil, fmt.Errorf("获取会话列表失败: %w", err)
	}

	conversations := make([]*Conversation, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		conversations = append(conversations, &Conversation{
			Peer:         r.Peer,
			DeviceID:     r.DeviceID,
			MessageCount: r.MessageCount,
			UnreadCount:  r.UnreadCount,
			LastMessage: &models.TextMessage{
				ID:         r.ID,
				From:       r.FromAddr,
				To:         r.ToAddr,
				Content:    r.Content,
				Type:       models.MessageType(r.Type),
				Status:     models.MessageStatus(r.Status),
				DeviceID:   r.MsgDeviceID,
				RetryUntil: r.RetryUntil,
				CreatedAt:  r.CreatedAt,
				UpdatedAt:  r.UpdatedAt,
			},
		})
	}

	return conversations, nil
}

// GetConversationMessages 获取指定会话的所有消息
//
// deviceID 非空时只返回该设备的消息：同一号码在两张卡上各有会话时，
// 不带设备过滤会把两条通信线混成一个列表。
func (s *TextMessageService) GetConversationMessages(ctx context.Context, peer string, deviceID string) ([]models.TextMessage, error) {
	db := s.repo.GetDB(ctx)

	var messages []models.TextMessage

	// 查询条件：(type=incoming AND from=peer) OR (type=outgoing AND to=peer)
	query := db.Where("(type = ? AND \"from\" = ?) OR (type = ? AND \"to\" = ?)",
		models.MessageTypeIncoming, peer,
		models.MessageTypeOutgoing, peer,
	)
	if deviceID != "" {
		query = query.Where("device_id = ?", deviceID)
	}

	if err := query.Order("created_at ASC").Find(&messages).Error; err != nil {
		s.logger.Error("获取会话消息失败", zap.Error(err), zap.String("peer", peer), zap.String("device_id", deviceID))
		return nil, fmt.Errorf("获取会话消息失败: %w", err)
	}

	// 逐条按已读位点打 Unread 标记（就地修改，不落库）。
	// 放在查询之后而不是 SQL 里：会话消息条数有限（一个会话通常几十到几百条），
	// 一次位点查询 + 内存比较，比再往这条 SQL 里塞一个 LEFT JOIN 更好读。
	s.markUnread(ctx, peer, deviceID, messages)

	return messages, nil
}

// markUnread 按会话已读位点给消息打 Unread 标记（就地修改 messages）。
//
// 口径与 conversationAggregateSQL 的 unread_count 必须一致：
//   - 只有 incoming 才算未读（自己发出去的不需要「读」）；
//   - 位点比较用 (created_at, id) 复合键——补发重试与串口批量回执会在同一
//     毫秒落多条，只比时间会把后半批误判成已读；
//   - 位点按 (device_id, peer) 存，deviceID 为空（=「所有卡与对方的会话」）
//     时必须逐消息用它自己的 device_id 去取位点，共用一条会把另一张卡的
//     消息判错。
//
// 位点查询失败只降级成「全部按已读显示」，不让整个会话打不开。
func (s *TextMessageService) markUnread(ctx context.Context, peer, deviceID string, messages []models.TextMessage) {
	if len(messages) == 0 {
		return
	}

	type cursorRow struct {
		DeviceID   string `gorm:"column:device_id"`
		LastReadAt int64  `gorm:"column:last_read_at"`
		LastReadID string `gorm:"column:last_read_id"`
	}

	q := s.repo.GetDB(ctx).Table("conversation_read_cursors").
		Select("device_id, last_read_at, last_read_id").
		Where("peer = ?", peer)
	if deviceID != "" {
		q = q.Where("device_id = ?", deviceID)
	}

	var rows []cursorRow
	if err := q.Scan(&rows).Error; err != nil {
		s.logger.Warn("读取会话已读位点失败，未读标记按已读处理",
			zap.Error(err), zap.String("peer", peer), zap.String("device_id", deviceID))
		return
	}

	cursors := make(map[string]cursorRow, len(rows))
	for _, r := range rows {
		cursors[r.DeviceID] = r
	}

	for i := range messages {
		msg := &messages[i]
		if msg.Type != models.MessageTypeIncoming {
			continue
		}
		c := cursors[msg.DeviceID]
		msg.Unread = msg.CreatedAt > c.LastReadAt ||
			(msg.CreatedAt == c.LastReadAt && msg.ID > c.LastReadID)
	}
}

// DeleteConversation 删除整个会话（与某个联系人的所有消息）
//
// deviceID 非空时只删该设备的消息，避免误删另一张卡上同名会话。
func (s *TextMessageService) DeleteConversation(ctx context.Context, peer string, deviceID string) error {
	db := s.repo.GetDB(ctx)

	// 删除条件：(type=incoming AND from=peer) OR (type=outgoing AND to=peer)
	query := db.Where("(type = ? AND \"from\" = ?) OR (type = ? AND \"to\" = ?)",
		models.MessageTypeIncoming, peer,
		models.MessageTypeOutgoing, peer,
	)
	if deviceID != "" {
		query = query.Where("device_id = ?", deviceID)
	}

	result := query.Delete(&models.TextMessage{})

	if result.Error != nil {
		s.logger.Error("删除会话失败", zap.Error(result.Error), zap.String("peer", peer), zap.String("device_id", deviceID))
		return fmt.Errorf("删除会话失败: %w", result.Error)
	}

	s.logger.Info("删除会话成功",
		zap.String("peer", peer),
		zap.String("device_id", deviceID),
		zap.Int64("deleted_count", result.RowsAffected))
	return nil
}
