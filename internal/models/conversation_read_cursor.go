package models

// ConversationReadCursor 会话已读位点。
//
// # 为什么位点绑「短信卡 + 对方号码」，不绑客户端设备
//
// 这是单人系统：用户换手机、重装 App 都会重新注册，拿到新的 client_device_id。
// 如果位点绑设备，重装后所有会话又变未读——换个手机红点全回来，用户只会
// 认为「这 App 乱标未读」。已读是「人看过」的状态，不是「某台设备看过」的状态。
//
// # 为什么存位点而不是给每条消息打 read 标记
//
// 短信记录不可变（内容、created_at 都不会变），所以「读到哪」是一个单调
// 递增的标量。每条消息打标记等于把 N 条记录的写入换成一个位点的一次
// UPDATE，而且位点天然支持「只读到一半」。
//
// # 为什么要 LastReadID
//
// 只比 LastReadAt 不够：补发重试和串口批量回执会在同一毫秒落多条消息，
// 时间相等时无法判断后半批有没有读过——表现为「刚看过的消息又变未读」。
// 用 (LastReadAt, LastReadID) 复合比较，位数秒级的时间戳才有确定顺序。
//
// DeviceID 为空串表示「历史数据（DeviceID 列引入前的消息）」，
// 与 text_messages 聚合时的 COALESCE(device_id,”) 对齐。
type ConversationReadCursor struct {
	DeviceID string `gorm:"primaryKey;size:32" json:"deviceId"` // sms1…；历史数据为空串
	Peer     string `gorm:"primaryKey;size:32" json:"peer"`     // 对方号码

	LastReadAt int64  `gorm:"index" json:"lastReadAt"`   // 已读到的消息 createdAt（毫秒）
	LastReadID string `gorm:"size:64" json:"lastReadId"` // 同毫秒多条的决胜键

	// UpdatedBy 是最后标记已读的客户端设备 id，仅用于审计。
	// 不参与任何查询条件——它是「谁点的」，不是「算谁的」。
	UpdatedBy string `gorm:"size:64" json:"updatedBy"`
	UpdatedAt int64  `gorm:"autoUpdateTime:milli" json:"updatedAt"`
}

func (ConversationReadCursor) TableName() string { return "conversation_read_cursors" }
