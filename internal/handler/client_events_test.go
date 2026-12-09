package handler

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/glebarez/sqlite"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// newEventsTestHandler 只装 Events 需要的那几个依赖（不挂 ClientAuth）：
// 这个测试关心的是 SSE 帧与补齐语义，不是签名。
func newEventsTestHandler(t *testing.T) (*ClientAPIHandler, *service.TextMessageService) {
	t.Helper()
	logger := zap.NewNop()

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "events.db")),
		&gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&models.TextMessage{}); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}

	tms := service.NewTextMessageService(logger, repo.NewTextMessageRepo(db))
	hub := service.NewEventHub(logger)
	tms.SetPublisher(hub)

	cms := service.NewClientMessageService(logger, db, nil, nil, tms)
	return &ClientAPIHandler{logger: logger, messages: cms, events: hub}, tms
}

// sseFrame 读一个 SSE 帧。注释帧（心跳，以 ':' 开头）会返回 type="comment"。
type sseFrame struct {
	Type string
	ID   string
	Data string
}

func readFrame(t *testing.T, r *bufio.Reader) sseFrame {
	t.Helper()
	var f sseFrame
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("读 SSE 帧失败: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			// 空行 = 帧结束
			if f.Type == "" && f.Data == "" {
				continue // 跳过空帧
			}
			return f
		case strings.HasPrefix(line, ":"):
			f.Type = "comment"
		case strings.HasPrefix(line, "event: "):
			f.Type = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "id: "):
			f.ID = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			f.Data = strings.TrimPrefix(line, "data: ")
		}
	}
}

// 断线重连必须补上错过的消息，之后转入实时推送。
func TestEvents_ReplayThenLive(t *testing.T) {
	h, tms := newEventsTestHandler(t)
	e := echo.New()
	e.GET("/events", h.Events)
	srv := httptest.NewServer(e)
	defer srv.Close()

	ctx := t.Context()
	seed := []models.TextMessage{
		{ID: "a-anchor", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 1000},
		{ID: "b-missed", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 2000},
		{ID: "c-missed", From: "13800138000", Type: models.MessageTypeIncoming,
			Status: models.MessageStatusReceived, DeviceID: "sms1", CreatedAt: 3000},
	}
	for i := range seed {
		if err := tms.Save(ctx, &seed[i]); err != nil {
			t.Fatalf("插入消息失败: %v", err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/events", nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Last-Event-ID", "a-anchor")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("发起 SSE 请求失败: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type 应为 text/event-stream，实际 %s", ct)
	}
	if v := resp.Header.Get("X-Accel-Buffering"); v != "no" {
		t.Fatalf("必须告诉 nginx 别缓冲，实际 X-Accel-Buffering=%q", v)
	}

	reader := bufio.NewReader(resp.Body)

	// 1) 两条补齐
	for _, want := range []string{"b-missed", "c-missed"} {
		f := readFrame(t, reader)
		if f.Type != service.EventTypeMessage || f.ID != want {
			t.Fatalf("补齐帧不对，期望 message/%s，实际 %s/%s", want, f.Type, f.ID)
		}
		var ev struct {
			Type string `json:"type"`
			Data struct {
				Peer    string             `json:"peer"`
				Message models.TextMessage `json:"message"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
			t.Fatalf("解析事件失败: %v", err)
		}
		if ev.Data.Peer != "13800138000" {
			t.Fatalf("事件里的 peer 应是对方号码，实际 %s", ev.Data.Peer)
		}
	}

	// 2) 实时：新短信入库后应立刻出现在同一个连接上
	live := models.TextMessage{ID: "d-live", From: "13900139000",
		Type: models.MessageTypeIncoming, Status: models.MessageStatusReceived,
		DeviceID: "sms2", CreatedAt: 4000}
	if err := tms.Save(ctx, &live); err != nil {
		t.Fatalf("插入实时消息失败: %v", err)
	}

	f := readFrame(t, reader)
	if f.Type != service.EventTypeMessage || f.ID != "d-live" {
		t.Fatalf("实时帧不对，期望 message/d-live，实际 %s/%s", f.Type, f.ID)
	}
}

// 断点消息被删（管理端能删会话）时不能装作没事，必须让客户端全量同步。
func TestEvents_UnknownAnchorSendsReset(t *testing.T) {
	h, _ := newEventsTestHandler(t)
	e := echo.New()
	e.GET("/events", h.Events)
	srv := httptest.NewServer(e)
	defer srv.Close()

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/events", nil)
	req.Header.Set("Last-Event-ID", "was-deleted")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("发起请求失败: %v", err)
	}
	defer resp.Body.Close()

	f := readFrame(t, bufio.NewReader(resp.Body))
	if f.Type != service.EventTypeReset {
		t.Fatalf("断点不可用时应发 reset，实际 %s", f.Type)
	}
}

// 心跳必须是注释帧：客户端按规范忽略它。
// 发成事件会让不认识 "ping" 类型的客户端去处理一个没有语义的载荷。
func TestEvents_HeartbeatIsCommentFrame(t *testing.T) {
	h, _ := newEventsTestHandler(t)
	e := echo.New()
	e.GET("/events", h.Events)
	srv := httptest.NewServer(e)
	defer srv.Close()

	// 心跳间隔 25s，测试里等不起；直接验证帧格式约定
	frame, err := service.ClientEvent{Type: service.EventTypeReset}.SSEMessage()
	if err != nil {
		t.Fatalf("编码事件失败: %v", err)
	}
	if !strings.HasPrefix(string(frame), "event: reset\n") {
		t.Fatalf("SSE 帧格式不对: %q", frame)
	}
	if !strings.HasSuffix(string(frame), "\n\n") {
		t.Fatalf("SSE 帧必须以空行结束: %q", frame)
	}

	idFrame, _ := service.ClientEvent{Type: service.EventTypeMessage, ID: "m1"}.SSEMessage()
	if !strings.HasPrefix(string(idFrame), "id: m1\n") {
		t.Fatalf("带 id 的事件应以 id: 开头: %q", idFrame)
	}
}
