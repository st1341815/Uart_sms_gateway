package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// ConversationCursorService 管理会话已读位点。
//
// 位点是一台「读到哪了」的书签，不是消息上的标记：
//
//	conversation_read_cursors(device_id, peer) → (last_read_at, last_read_id)
//
// 写入必须**只前进**。客户端会重试、旧页面会回放、多线程会并发标记，
// 任何一次「把位点往回推」的写入，都会让看过的消息重新变未读——这种 bug
// 用户描述不出来，只会觉得 App 乱标红点。所以两条写路径（单会话 / 全标）
// 都带 `WHERE 新位点 > 旧位点` 的守卫。
type ConversationCursorService struct {
	logger *zap.Logger
	db     *gorm.DB
}

func NewConversationCursorService(logger *zap.Logger, db *gorm.DB) *ConversationCursorService {
	return &ConversationCursorService{logger: logger, db: db}
}

// MarkReadResult 标记已读后的会话状态，客户端可直接据此更新角标。
type MarkReadResult struct {
	Peer     string `json:"peer"`
	DeviceID string `json:"deviceId"`
	// UnreadCount 标记后的剩余未读数。正常为 0；若标记期间恰好来了新短信，
	// 会返回非 0 —— 这是客户端唯一能感知「我标记的同时又进了新消息」的途径。
	UnreadCount int64 `json:"unreadCount"`
	// Advanced false 表示位点本该前进但被守卫拦下（重复请求、回放）或没有可读的消息。
	Advanced bool `json:"advanced"`
}

// EnsureSeeded 为「还没有位点记录的历史会话」建立初始位点（= 各会话最新一条）。
//
// 为什么要有这一步：未读的判定基准是位点，位点为 0 意味着「一切都没读过」。
// 上线第 6 阶段的用户库里已有几万条历史短信，不 seed 的话升级后第一次打开
// App，所有老会话全是红点——几百个红点等于没有红点，用户会以为系统坏了，
// 而真正刚收到的那条反而被噪音淹没。
//
// 用 INSERT OR IGNORE 而不是「一次性标记」：主键已存在即跳过，所以本函数
// 每次启动都可以安全重跑，也不会覆盖用户之后标记的位点。
func (s *ConversationCursorService) EnsureSeeded(ctx context.Context) (int64, error) {
	res := s.db.WithContext(ctx).Exec(`
INSERT OR IGNORE INTO conversation_read_cursors
  (device_id, peer, last_read_at, last_read_id, updated_by, updated_at)
SELECT dev, peer, created_at, id, 'seed', ?
FROM (
  SELECT COALESCE(device_id, '') AS dev,
         CASE WHEN type = 'incoming' THEN "from" ELSE "to" END AS peer,
         id, created_at,
         ROW_NUMBER() OVER (
           PARTITION BY COALESCE(device_id, ''),
                        CASE WHEN type = 'incoming' THEN "from" ELSE "to" END
           ORDER BY created_at DESC, id DESC
         ) AS rn
  FROM text_messages
) WHERE rn = 1 AND peer <> ''
`, time.Now().UnixMilli())
	if res.Error != nil {
		s.logger.Error("初始化会话已读位点失败", zap.Error(res.Error))
		return 0, fmt.Errorf("初始化会话已读位点失败: %w", res.Error)
	}
	if res.RowsAffected > 0 {
		s.logger.Info("已为历史会话建立初始已读位点", zap.Int64("count", res.RowsAffected))
	}
	return res.RowsAffected, nil
}

// MarkRead 把某个会话标记为已读到 messageID（为空则读到最新一条）。
func (s *ConversationCursorService) MarkRead(
	ctx context.Context, deviceID, peer, messageID, updatedBy string,
) (*MarkReadResult, error) {
	peer = strings.TrimSpace(peer)
	if peer == "" {
		return nil, NewAPIError(http.StatusBadRequest, "MISSING_PEER", "必须指定对方号码")
	}
	deviceID = strings.TrimSpace(deviceID)

	at, id, err := s.resolveReadTarget(ctx, deviceID, peer, messageID)
	if err != nil {
		return nil, err
	}

	advanced := false
	if at > 0 {
		// UPSERT + 只前进守卫。冲突时若新位点不更靠后，WHERE 让 DO UPDATE
		// 不生效——这一行不会报错，只是「什么都没改」，所以用 RowsAffected 判断。
		res := s.db.WithContext(ctx).Exec(`
INSERT INTO conversation_read_cursors
  (device_id, peer, last_read_at, last_read_id, updated_by, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(device_id, peer) DO UPDATE SET
  last_read_at = excluded.last_read_at,
  last_read_id = excluded.last_read_id,
  updated_by   = excluded.updated_by,
  updated_at   = excluded.updated_at
WHERE excluded.last_read_at > conversation_read_cursors.last_read_at
   OR (excluded.last_read_at = conversation_read_cursors.last_read_at
       AND excluded.last_read_id > conversation_read_cursors.last_read_id)
`, deviceID, peer, at, id, updatedBy, time.Now().UnixMilli())
		if res.Error != nil {
			s.logger.Error("标记会话已读失败",
				zap.Error(res.Error), zap.String("device_id", deviceID), zap.String("peer", peer))
			return nil, fmt.Errorf("标记已读失败: %w", res.Error)
		}
		advanced = res.RowsAffected > 0
	}

	unread, err := s.countUnread(ctx, deviceID, peer)
	if err != nil {
		return nil, err
	}
	return &MarkReadResult{
		Peer:        peer,
		DeviceID:    deviceID,
		UnreadCount: unread,
		Advanced:    advanced,
	}, nil
}

// resolveReadTarget 把「读到哪条」解析成 (createdAt, id) 位点。
//
// 显式 messageID 时校验它确实属于该会话：否则客户端传任意一条别人的消息 id
// 就能把位点推到自己还没看过的地方（虽然单人系统危害有限，但这是白送的
// 正确性，成本只有一次查询）。
func (s *ConversationCursorService) resolveReadTarget(
	ctx context.Context, deviceID, peer, messageID string,
) (int64, string, error) {
	db := s.db.WithContext(ctx)

	if mid := strings.TrimSpace(messageID); mid != "" {
		var msg models.TextMessage
		if err := db.Where("id = ?", mid).Take(&msg).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				return 0, "", NewAPIError(http.StatusNotFound, "MESSAGE_NOT_FOUND", "消息不存在: "+mid)
			}
			return 0, "", fmt.Errorf("查询消息失败: %w", err)
		}
		if msgPeerOf(&msg) != peer || msg.DeviceID != deviceID {
			return 0, "", NewAPIError(http.StatusBadRequest, "MESSAGE_NOT_IN_CONVERSATION",
				"该消息不属于此会话")
		}
		return msg.CreatedAt, msg.ID, nil
	}

	// 未指定：读到该会话最新一条。
	// 排序带 id：同毫秒多条时只按 created_at 无法定序。
	var msg models.TextMessage
	q := db.Where("((type = ? AND \"from\" = ?) OR (type = ? AND \"to\" = ?))",
		models.MessageTypeIncoming, peer, models.MessageTypeOutgoing, peer,
	).Where("COALESCE(device_id, '') = ?", deviceID).
		Order("created_at DESC, id DESC").Limit(1)
	if err := q.Take(&msg).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			// 空会话：没有可读的消息，不建位点（建了也只是 0，没有意义）
			return 0, "", nil
		}
		return 0, "", fmt.Errorf("查询会话消息失败: %w", err)
	}
	return msg.CreatedAt, msg.ID, nil
}

// MarkAllRead 把 deviceID 名下（为空则所有卡）的全部会话标为已读。
//
// 实现是一次性批量 UPSERT，不是「查会话列表再逐条标记」：后者在会话数上百时
// 是上百次往返，而且中途有并发插入会出现漏标。
func (s *ConversationCursorService) MarkAllRead(
	ctx context.Context, deviceID, updatedBy string,
) (int64, error) {
	deviceID = strings.TrimSpace(deviceID)

	// 一条 SQL 完成「取每个会话最新一条 + 写入位点」。
	// ON CONFLICT 的 WHERE 与单会话标记同源：只前进，不回退。
	const sql = `
INSERT INTO conversation_read_cursors
  (device_id, peer, last_read_at, last_read_id, updated_by, updated_at)
SELECT dev, peer, created_at, id, ?, ?
FROM (
  SELECT COALESCE(device_id, '') AS dev,
         CASE WHEN type = 'incoming' THEN "from" ELSE "to" END AS peer,
         id, created_at,
         ROW_NUMBER() OVER (
           PARTITION BY COALESCE(device_id, ''),
                        CASE WHEN type = 'incoming' THEN "from" ELSE "to" END
           ORDER BY created_at DESC, id DESC
         ) AS rn
  FROM text_messages
) WHERE rn = 1 AND peer <> '' AND (? = '' OR dev = ?)
ON CONFLICT(device_id, peer) DO UPDATE SET
  last_read_at = excluded.last_read_at,
  last_read_id = excluded.last_read_id,
  updated_by   = excluded.updated_by,
  updated_at   = excluded.updated_at
WHERE excluded.last_read_at > conversation_read_cursors.last_read_at
   OR (excluded.last_read_at = conversation_read_cursors.last_read_at
       AND excluded.last_read_id > conversation_read_cursors.last_read_id)
`
	now := time.Now().UnixMilli()
	res := s.db.WithContext(ctx).Exec(sql, updatedBy, now, deviceID, deviceID)
	if res.Error != nil {
		s.logger.Error("全部标记已读失败",
			zap.Error(res.Error), zap.String("device_id", deviceID))
		return 0, fmt.Errorf("全部标记已读失败: %w", res.Error)
	}
	return res.RowsAffected, nil
}

// countUnread 统计某会话当前未读数，口径与 conversationAggregateSQL 一致。
//
// 这里刻意不用 CASE 表达式过滤：先靠 device_id 索引把范围缩到一张卡，
// 再筛 incoming + "from"，比「全表算 CASE」快一个量级。
// incoming 的对方号码恒为 "from"（msgPeerOf 与之同源），所以不需要 JOIN 条件里再算 CASE。
func (s *ConversationCursorService) countUnread(ctx context.Context, deviceID, peer string) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(`
SELECT COUNT(*) FROM text_messages b
LEFT JOIN conversation_read_cursors r ON r.device_id = ? AND r.peer = ?
WHERE (b.device_id = ? OR (? = '' AND b.device_id IS NULL))
  AND b.type = 'incoming'
  AND b."from" = ?
  AND (b.created_at > COALESCE(r.last_read_at, 0)
       OR (b.created_at = COALESCE(r.last_read_at, 0)
           AND b.id > COALESCE(r.last_read_id, '')))
`, deviceID, peer, deviceID, deviceID, peer).Scan(&n).Error
	if err != nil {
		s.logger.Error("统计未读数失败", zap.Error(err),
			zap.String("device_id", deviceID), zap.String("peer", peer))
		return 0, fmt.Errorf("统计未读数失败: %w", err)
	}
	return n, nil
}

// msgPeerOf 取一条消息的「对方号码」。
// 与 SQL 里的 CASE WHEN type='incoming' THEN "from" ELSE "to" END 必须保持一致，
// 否则 Go 侧校验和 SQL 侧聚合会给出两套会话归属。
func msgPeerOf(msg *models.TextMessage) string {
	if msg.Type == models.MessageTypeIncoming {
		return msg.From
	}
	return msg.To
}
