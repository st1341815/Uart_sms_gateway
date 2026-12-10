package service

import (
	"context"
	"testing"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/config"
	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// newOneDeviceDM 只有一张卡的 DeviceManager（不连串口）。
//
// SerialService 里必须塞一个真的 TextMessageService：SendSMS 会先落一条
// text_messages 记录再写串口，假实例少了它就会 nil panic。
func newOneDeviceDM(t *testing.T, db *gorm.DB, id string) *DeviceManager {
	t.Helper()
	tms := NewTextMessageService(zap.NewNop(), repo.NewTextMessageRepo(db))
	return &DeviceManager{
		devices: map[string]*SerialService{
			id: {deviceID: id, textMsgService: tms, logger: zap.NewNop()},
		},
		deviceConfig: map[string]config.DeviceConfig{id: {ID: id, Name: id}},
		order:        []string{id},
		limiters:     newSendRateLimiters(),
	}
}

func newClientMsgSvc(t *testing.T, dm *DeviceManager) *ClientMessageService {
	t.Helper()
	db := newAPIDB(t)
	return NewClientMessageService(zap.NewNop(), db, dm,
		NewTemplateService(zap.NewNop(), db),
		NewTextMessageService(zap.NewNop(), repo.NewTextMessageRepo(db)))
}

// newClientMsgStack 单卡 + 可发短信的完整栈（含 text_messages 表）。
func newClientMsgStack(t *testing.T) (*ClientMessageService, *DeviceManager, *gorm.DB) {
	t.Helper()
	db := newAPIDB(t)
	if err := db.AutoMigrate(&models.TextMessage{}); err != nil {
		t.Fatalf("迁移 text_messages 失败: %v", err)
	}
	dm := newOneDeviceDM(t, db, "sms1")
	svc := NewClientMessageService(zap.NewNop(), db, dm,
		NewTemplateService(zap.NewNop(), db),
		NewTextMessageService(zap.NewNop(), repo.NewTextMessageRepo(db)))
	return svc, dm, db
}

// stackSvc 只要单卡栈的 service（db 通过 svc.db 取）。
func stackSvc(t *testing.T) *ClientMessageService {
	t.Helper()
	svc, _, _ := newClientMsgStack(t)
	return svc
}

func testClientDevice() *models.ClientDevice {
	return &models.ClientDevice{ID: "dev_test", Username: "alice", Status: models.ClientDeviceStatusActive}
}

// ---------- 选卡 ----------

func TestResolveSendDevice_Explicit(t *testing.T) {
	svc := newClientMsgSvc(t, newTestDM())

	// 显式指定一张存在的卡：即便它在离线状态也要尊重用户选择
	// （离线判断留给 SendSMS，那里能给出准确的"串口未连接"原因）
	got, err := svc.resolveSendDevice("sms2")
	if err != nil {
		t.Fatalf("显式指定设备不应失败: %v", err)
	}
	if got != "sms2" {
		t.Fatalf("应返回指定设备，实际 %s", got)
	}
}

func TestResolveSendDevice_Unknown(t *testing.T) {
	svc := newClientMsgSvc(t, newTestDM())

	_, err := svc.resolveSendDevice("sms404")
	assertAPICode(t, err, "DEVICE_NOT_FOUND")
}

func TestResolveSendDevice_OnlyOne(t *testing.T) {
	svc := stackSvc(t)

	got, err := svc.resolveSendDevice("")
	if err != nil {
		t.Fatalf("只有一张卡时应自动选中: %v", err)
	}
	if got != "sms1" {
		t.Fatalf("应返回唯一设备，实际 %s", got)
	}
}

func TestResolveSendDevice_MultipleRequiresChoice(t *testing.T) {
	// 两张卡且都没连串口 → 不应瞎猜，直接报「没有可用设备」
	svc := newClientMsgSvc(t, newTestDM())
	_, err := svc.resolveSendDevice("")
	assertAPICode(t, err, "DEVICE_OFFLINE")

	// 完全没有卡
	empty := newClientMsgSvc(t, &DeviceManager{
		devices:      map[string]*SerialService{},
		deviceConfig: map[string]config.DeviceConfig{},
		order:        []string{},
		limiters:     newSendRateLimiters(),
	})
	_, err = empty.resolveSendDevice("")
	assertAPICode(t, err, "NO_DEVICE")
}

// ---------- 限流 ----------

func TestClientDeviceRateLimit(t *testing.T) {
	svc := newClientMsgSvc(t, newTestDM())

	for i := 0; i < ClientSendRateLimitPerMinute; i++ {
		if err := svc.checkDeviceLimit("dev_x"); err != nil {
			t.Fatalf("第 %d 次不该被限流: %v", i+1, err)
		}
	}
	err := svc.checkDeviceLimit("dev_x")
	assertAPICode(t, err, "CLIENT_RATE_LIMIT")

	// 限流按设备隔离：另一台手机不受影响
	if err := svc.checkDeviceLimit("dev_y"); err != nil {
		t.Fatalf("不同设备不应共享配额: %v", err)
	}
}

// TestPhoneLimitSharedAcrossChannels 手机号限流是跨通道共享的。
//
// 这条测试守的是一个真实漏洞：如果客户端另算一套，"同一号码 24 小时 10 条"
// 就变成 20 条，而话费是实打实的。
func TestPhoneLimitSharedAcrossChannels(t *testing.T) {
	db := newAPIDB(t)
	ctx := context.Background()
	logger := zap.NewNop()

	// 模拟「刚刚通过 /openapi 给这个号发过一条」
	if err := db.Create(&models.APISendLog{
		ID:        "log1",
		KeyID:     "key1",
		Phone:     "13800138000",
		Status:    "accepted",
		CreatedAt: time.Now().UnixMilli(),
	}).Error; err != nil {
		t.Fatalf("预置日志失败: %v", err)
	}

	// 客户端通道立刻再发同一个号 → 必须被 60 秒间隔拦住
	err := checkPhoneSendLimit(ctx, db, logger, "13800138000")
	assertAPICode(t, err, "PHONE_TOO_FREQUENT")

	// 换一个号码则不受影响
	if err := checkPhoneSendLimit(ctx, db, logger, "13900139000"); err != nil {
		t.Fatalf("不同手机号不应互相影响: %v", err)
	}
}

func TestPhoneDailyLimitCountsBothChannels(t *testing.T) {
	db := newAPIDB(t)
	ctx := context.Background()
	logger := zap.NewNop()

	// 塞满 24 小时配额，一半记在 Key 名下、一半记在客户端名下
	for i := 0; i < PhoneDailyLimit; i++ {
		log := &models.APISendLog{
			ID:        "log" + string(rune('a'+i)),
			Phone:     "13800138000",
			Status:    "accepted",
			CreatedAt: time.Now().Add(-time.Hour).UnixMilli(),
		}
		if i%2 == 0 {
			log.KeyID = "key1"
		} else {
			log.ClientDeviceID = "dev_test"
		}
		if err := db.Create(log).Error; err != nil {
			t.Fatalf("预置日志失败: %v", err)
		}
	}

	err := checkPhoneSendLimit(ctx, db, logger, "13800138000")
	assertAPICode(t, err, "PHONE_DAILY_LIMIT")
}

// ---------- Send ----------

func TestClientSend_RejectsAndAudits(t *testing.T) {
	ctx := context.Background()
	svc := stackSvc(t)
	dev := testClientDevice()

	cases := []struct {
		name string
		req  ClientSendRequest
		code string
	}{
		{"空号码", ClientSendRequest{Content: "hi"}, "INVALID_PHONE"},
		// 收件号码不再限定大陆手机（1.10.0 起为 5-25 位数字），所以"格式错"只能用
		// 真正非法的东西来测：含字母 / 位数不够。
		{"号码含字母", ClientSendRequest{Phone: "1380013800a", Content: "hi"}, "INVALID_PHONE"},
		{"号码位数不够", ClientSendRequest{Phone: "1234", Content: "hi"}, "INVALID_PHONE"},
		{"没内容", ClientSendRequest{Phone: "13800138000"}, "EMPTY_CONTENT"},
		{"内容过长", ClientSendRequest{Phone: "13800138000", Content: longText(501)}, "CONTENT_TOO_LONG"},
		{"模板不存在", ClientSendRequest{Phone: "13800138000", Template: "nope"}, "TEMPLATE_NOT_FOUND"},
		{"设备不存在", ClientSendRequest{Phone: "13800138000", Content: "hi", Device: "sms404"}, "DEVICE_NOT_FOUND"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := svc.Send(ctx, dev, c.req, "192.0.2.9")
			assertAPICode(t, err, c.code)
		})
	}

	// 每次拒绝都必须留痕（排查"为什么发不出去"全靠这张表）
	var rejected int64
	if err := svc.db.Model(&models.APISendLog{}).Where("status = ?", "rejected").Count(&rejected).Error; err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if int(rejected) != len(cases) {
		t.Fatalf("拒绝记录数 = %d，期望 %d", rejected, len(cases))
	}

	// 审计行要能认出是哪台客户端
	var one models.APISendLog
	if err := svc.db.First(&one).Error; err != nil {
		t.Fatalf("读日志失败: %v", err)
	}
	if one.ClientDeviceID != dev.ID {
		t.Fatalf("审计日志未记录客户端设备: %+v", one)
	}
}

func TestClientSend_TemplateRendered(t *testing.T) {
	ctx := context.Background()
	svc := stackSvc(t)

	if _, err := svc.templates.Create(ctx, "verify", "验证码", "您的验证码是{code}", "", true); err != nil {
		t.Fatalf("建模板失败: %v", err)
	}

	// 模组没连串口：SendSMS 会把它排进补发队列（pending）而不是报错——
	// 这是既有设计（离线期间的告警短信不该石沉大海），客户端拿到的是 accepted。
	res, err := svc.Send(ctx, testClientDevice(), ClientSendRequest{
		Phone:    "13800138000",
		Template: "verify",
		Params:   map[string]string{"code": "1234"},
	}, "192.0.2.9")
	if err != nil {
		t.Fatalf("卡离线时应排队而不是失败: %v", err)
	}
	if res.Status != "accepted" {
		t.Fatalf("状态应为 accepted，实际 %s", res.Status)
	}
	if res.DeviceID != "sms1" {
		t.Fatalf("应记录实际发送的卡，实际 %s", res.DeviceID)
	}

	// 审计行要留痕，并带上客户端设备 ID
	var logEntry models.APISendLog
	if err := svc.db.Where("client_device_id = ?", "dev_test").First(&logEntry).Error; err != nil {
		t.Fatalf("审计记录未落库: %v", err)
	}
	if logEntry.Status != "accepted" || logEntry.DeviceID != "sms1" {
		t.Fatalf("审计字段不对: %+v", logEntry)
	}

	// 真正排队的消息体是渲染后的内容（{code} 必须被替换）
	var msg models.TextMessage
	// 用结构体条件而不是手写 "to = ?"：to 是 SQL 保留字，裸写会语法错误
	if err := svc.db.Where(&models.TextMessage{To: "13800138000"}).First(&msg).Error; err != nil {
		t.Fatalf("text_messages 未落库: %v", err)
	}
	if msg.Content != "您的验证码是1234" {
		t.Fatalf("模板未渲染: %q", msg.Content)
	}
	if msg.Status != models.MessageStatusPending {
		t.Fatalf("卡离线时应为 pending，实际 %s", msg.Status)
	}
}

func longText(n int) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = '测'
	}
	return string(b)
}
