package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

func newLogTestServer(t *testing.T) (*echo.Echo, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "sms.log")
	content := "" +
		"2026-12-10 10:00:00.000\tINFO\tservice/a.go:1\t设备启动\t{\"id\": \"sms1\"}\n" +
		"2026-12-10 10:00:01.000\tWARN\thandler/b.go:2\t手机号格式非法\t{\"phone\": \"138****\"}\n" +
		"2026-12-10 10:00:02.000\tERROR\tservice/c.go:3\t串口打开失败\t{\"err\": \"no such file\"}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写入日志失败: %v", err)
	}

	e := echo.New()
	h := NewLogHandler(zap.NewNop(), service.NewLogServiceWithPath(path, zap.NewNop()))
	e.GET("/api/logs", h.List)
	e.GET("/api/logs/download", h.Download)
	return e, path
}

// TestLogHandler_List 过滤与顺序：最新的在前，级别可多选
func TestLogHandler_List(t *testing.T) {
	e, path := newLogTestServer(t)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs?level=WARN,ERROR", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，body=%s", rec.Code, rec.Body.String())
	}

	var got service.LogResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !got.File.Exists || got.File.Path != path {
		t.Fatalf("文件信息不对: %+v", got.File)
	}
	if len(got.Entries) != 2 {
		t.Fatalf("应返回 2 条 WARN/ERROR，实际 %d 条", len(got.Entries))
	}
	// 最新在前
	if got.Entries[0].Level != "ERROR" || got.Entries[1].Level != "WARN" {
		t.Fatalf("顺序不对：%s, %s", got.Entries[0].Level, got.Entries[1].Level)
	}
	if got.Entries[0].Caller != "service/c.go:3" {
		t.Fatalf("调用位置解析错误: %q", got.Entries[0].Caller)
	}
}

// TestLogHandler_Keyword 关键字命中整行（含字段区）
func TestLogHandler_Keyword(t *testing.T) {
	e, _ := newLogTestServer(t)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs?keyword=sms1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var got service.LogResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if len(got.Entries) != 1 || got.Entries[0].Msg != "设备启动" {
		t.Fatalf("关键字过滤结果不对: %+v", got.Entries)
	}
}

// TestLogHandler_Download 下载走附件，内容为原文件
func TestLogHandler_Download(t *testing.T) {
	e, path := newLogTestServer(t)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs/download", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); cd == "" {
		t.Fatalf("缺少 Content-Disposition")
	}
	want, _ := os.ReadFile(path)
	if rec.Body.String() != string(want) {
		t.Fatalf("下载内容与文件不一致")
	}
}

// TestLogHandler_MissingFile 文件不存在时列表不报错（返回 exists=false），下载 404
func TestLogHandler_MissingFile(t *testing.T) {
	e := echo.New()
	h := NewLogHandler(zap.NewNop(), service.NewLogServiceWithPath(filepath.Join(t.TempDir(), "nope.log"), zap.NewNop()))
	e.GET("/api/logs", h.List)
	e.GET("/api/logs/download", h.Download)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("文件不存在时列表应 200，实际 %d", rec.Code)
	}
	var got service.LogResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if got.File.Exists {
		t.Fatalf("应标记 exists=false")
	}

	rec2 := httptest.NewRecorder()
	e.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/logs/download", nil))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("下载不存在文件应 404，实际 %d", rec2.Code)
	}
}
