package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// ---------- 解析 ----------

func TestParseLogLine(t *testing.T) {
	raw := "2026-12-10 16:48:22.812\tWARN\thandler/openapi_handler.go:59\t开放接口认证失败\t{\"ip\": \"127.0.0.1\"}"
	e := parseLogLine(raw)
	if e.Time != "2026-12-10 16:48:22.812" {
		t.Fatalf("时间解析错: %q", e.Time)
	}
	if e.Level != "WARN" {
		t.Fatalf("级别解析错: %q", e.Level)
	}
	if e.Caller != "handler/openapi_handler.go:59" {
		t.Fatalf("调用位置解析错: %q", e.Caller)
	}
	if e.Msg != "开放接口认证失败" {
		t.Fatalf("消息解析错: %q", e.Msg)
	}
	if e.Fields != `{"ip": "127.0.0.1"}` {
		t.Fatalf("字段解析错: %q", e.Fields)
	}
}

func TestParseLogLine_NoFields(t *testing.T) {
	e := parseLogLine("2026-12-10 16:48:22.812\tINFO\tinternal/app.go:281\t应用启动完成")
	if e.Level != "INFO" || e.Fields != "" {
		t.Fatalf("无字段行解析错: %+v", e)
	}
}

// 解析不了的行（多行堆栈、第三方输出）不能丢：原样返回，前端有 Raw 可展示。
func TestParseLogLine_Fallback(t *testing.T) {
	raw := "panic: runtime error: index out of range"
	e := parseLogLine(raw)
	if e.Raw != raw || e.Msg != raw {
		t.Fatalf("兜底行为错: %+v", e)
	}
	if e.Level != "" {
		t.Fatalf("兜底行不该有级别: %q", e.Level)
	}
}

// 字段 JSON 里含制表符时，SplitN(5) 必须保住第 5 段
func TestParseLogLine_TabInsideFields(t *testing.T) {
	raw := "t\tINFO\tc.go:1\tmsg\t{\"k\": \"a\tb\"}"
	e := parseLogLine(raw)
	if e.Fields != "{\"k\": \"a\tb\"}" {
		t.Fatalf("字段被切断: %q", e.Fields)
	}
}

// ---------- 查询 ----------

func writeTempLog(t *testing.T, lines []string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "sms.log")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("写临时日志失败: %v", err)
	}
	return p
}

func TestQuery_FiltersAndOrder(t *testing.T) {
	path := writeTempLog(t, []string{
		"2026-12-10 10:00:00.000\tINFO\ta.go:1\t第一条\t{\"n\": 1}",
		"2026-12-10 10:00:01.000\tWARN\tb.go:2\t第二条\t{\"n\": 2}",
		"2026-12-10 10:00:02.000\tERROR\tc.go:3\t第三条串口失败\t{\"n\": 3}",
		"2026-12-10 10:00:03.000\tINFO\td.go:4\t第四条\t{\"n\": 4}",
	})
	svc := &LogService{path: path, logger: zap.NewNop()}

	// 无过滤：最新在前
	res, err := svc.Query(LogQuery{})
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(res.Entries) != 4 {
		t.Fatalf("条数 = %d，期望 4", len(res.Entries))
	}
	if res.Entries[0].Msg != "第四条" {
		t.Fatalf("应为最新在前，首条 = %q", res.Entries[0].Msg)
	}
	if len(res.Levels) != 3 { // DEBUG 没出现
		t.Fatalf("级别集合 = %v", res.Levels)
	}

	// 级别过滤：只有 ERROR
	res, err = svc.Query(LogQuery{Levels: []string{"error"}})
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Level != "ERROR" {
		t.Fatalf("级别过滤错: %+v", res.Entries)
	}

	// 多级别
	res, _ = svc.Query(LogQuery{Levels: []string{"WARN", "ERROR"}})
	if len(res.Entries) != 2 {
		t.Fatalf("多级别过滤条数 = %d，期望 2", len(res.Entries))
	}

	// 关键字（大小写不敏感，匹配中文）
	res, _ = svc.Query(LogQuery{Keyword: "串口"})
	if len(res.Entries) != 1 {
		t.Fatalf("关键字过滤条数 = %d，期望 1", len(res.Entries))
	}

	// limit 只保留最新的 N 条
	res, _ = svc.Query(LogQuery{Limit: 2})
	if len(res.Entries) != 2 || res.Entries[0].Msg != "第四条" {
		t.Fatalf("limit 行为错: %+v", res.Entries)
	}

	// 超大 limit 被夹到上限，不该 panic 也不该拒绝
	res, _ = svc.Query(LogQuery{Limit: 99999})
	if len(res.Entries) != 4 {
		t.Fatalf("超大 limit 应返回全部 4 条，实际 %d", len(res.Entries))
	}
}

func TestQuery_MissingFile(t *testing.T) {
	svc := &LogService{path: filepath.Join(t.TempDir(), "nope.log"), logger: zap.NewNop()}
	res, err := svc.Query(LogQuery{})
	if err != nil {
		t.Fatalf("文件不存在不应报错: %v", err)
	}
	if res.File.Exists || len(res.Entries) != 0 {
		t.Fatalf("文件不存在时应回空结果: %+v", res)
	}
}

// ---------- 尾部读 ----------

// 文件远大于单次扫描上限时，只能读到尾部，且要标 truncated
func TestQuery_TruncatesBigFile(t *testing.T) {
	var lines []string
	// 每条约 200 字节，凑到 > maxScanBytes
	pad := strings.Repeat("x", 180)
	for i := 0; i < 30000; i++ {
		lines = append(lines, "2026-12-10 10:00:00.000\tINFO\ta.go:1\t"+pad)
	}
	path := writeTempLog(t, lines)
	svc := &LogService{path: path, logger: zap.NewNop()}

	res, err := svc.Query(LogQuery{Limit: 10})
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(res.Entries) != 10 {
		t.Fatalf("条数 = %d，期望 10", len(res.Entries))
	}
	if !res.Truncated {
		t.Fatalf("大文件应标记 truncated=true（更早的日志没读）")
	}
	if res.Scanned > 40000 {
		t.Fatalf("扫描行数异常 = %d", res.Scanned)
	}
}

// 反向读从块边界切进来时，第一行是半截，必须丢掉。
//
// 注意要真的跨块：单次读一块 64 KiB，文件小于 64 KiB 时一次就读完、
// 不存在半行问题（早期我把用例写成 250 字节，测的其实是「整文件都读到了」）。
func TestReadTailLines_DropsPartialFirstLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sms.log")

	// 首行故意做成 100 KiB，保证反向读 64 KiB 时第一行必然被切断
	longLine := "2026-12-10 10:00:00.000\tINFO\ta.go:1\t" + strings.Repeat("y", 100<<10)
	tail := []string{
		"2026-12-10 10:00:01.000\tINFO\ta.go:1\t倒数第二条",
		"2026-12-10 10:00:02.000\tINFO\ta.go:1\t最后一条",
	}
	content := longLine + "\n" + strings.Join(tail, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	lines, truncated, err := readTailLines(path, 64<<10, 10)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if !truncated {
		t.Fatalf("只读了尾部 64 KiB，应标记 truncated")
	}
	// 首行半截被丢弃后，剩下的必须都是完整行
	for _, line := range lines {
		if !strings.Contains(line, "\tINFO\ta.go:1\t") {
			t.Fatalf("残留了不完整的行（前 40 字符）: %q", line[:min(40, len(line))])
		}
	}
	if len(lines) != len(tail) {
		t.Fatalf("应只剩 %d 条完整行，实际 %d 条", len(tail), len(lines))
	}
	if !strings.HasSuffix(lines[len(lines)-1], "最后一条") {
		t.Fatalf("末行内容不对: %q", lines[len(lines)-1])
	}
}

// ---------- 配置解析 ----------

func TestResolveLogPath(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("log:\n  level: info\n  filename: ./logs/sms.log\n"), 0o600); err != nil {
		t.Fatalf("写配置失败: %v", err)
	}
	// 相对路径以配置文件所在目录为基准
	want := filepath.Join(dir, "./logs/sms.log")
	if got := resolveLogPath(cfg); got != want {
		t.Fatalf("resolveLogPath = %q，期望 %q", got, want)
	}

	// 绝对路径原样保留
	absCfg := filepath.Join(dir, "abs.yaml")
	if err := os.WriteFile(absCfg, []byte("log:\n  filename: /var/log/sms.log\n"), 0o600); err != nil {
		t.Fatalf("写配置失败: %v", err)
	}
	if got := resolveLogPath(absCfg); got != "/var/log/sms.log" {
		t.Fatalf("绝对路径应原样返回，实际 %q", got)
	}

	// 配置缺失 / 没有 log 段 / 空值：一律回退默认，不报错
	if got := resolveLogPath(filepath.Join(dir, "missing.yaml")); got != defaultLogFile {
		t.Fatalf("缺配置应回退默认，实际 %q", got)
	}
	empty := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(empty, []byte("server:\n  addr: :8080\n"), 0o600); err != nil {
		t.Fatalf("写配置失败: %v", err)
	}
	if got := resolveLogPath(empty); got != defaultLogFile {
		t.Fatalf("无 log 段应回退默认，实际 %q", got)
	}
}
