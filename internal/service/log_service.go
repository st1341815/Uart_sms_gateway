package service

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// LogService 系统日志查看：把 zap 落盘的文本日志读成可查询的只读视图。
//
// 设计取舍（2026-12-10，做这块时定的）：
//
//   - **不做内存 ring buffer**。进程内缓存最大的问题不是占内存，而是「重启即丢」——
//     而出问题、进程被 docker 重启，恰恰是最需要知道「刚才发生了什么」的时刻。
//     文件日志能活下来，所以这里只读文件，不引入第二套内存日志。
//   - **不引 Elasticsearch / Loki**。部署目标是「一台小机器 + compose」，多一个组件
//     就多一个半夜会挂的东西。当前量级（每天几十 MB 上限）反向读尾部完全够用。
//   - **只读**。不提供清空/轮转/删除按钮——日志的第一价值是证据，
//     一个「清空」按钮迟早会有人手滑点掉正在排查的那份。
const (
	// defaultLogFile 与 config.example.yaml 的 log.filename 保持一致
	defaultLogFile = "./logs/sms.log"

	// maxScanBytes 单次查询从文件尾反向读的上限（4 MiB）。
	// 文件涨到 200MB 也不会被整个读进内存：读够行数或读够字节就停。
	maxScanBytes = 4 << 20
	// logReadChunk 反向读的块大小
	logReadChunk = 64 << 10
	// maxLogLines 单次返回条数上限。前端一次渲染几千行既慢又没人看。
	maxLogLines = 2000
	// defaultLogLines 前端不指定时的默认条数
	defaultLogLines = 200
)

// LogEntry 一条日志。
//
// 字段与 zap 落盘的 console 格式一一对应：
//
//	2026-12-10 16:48:22.812	INFO	service/x.go:36	消息	{"k": "v"}
type LogEntry struct {
	// Time 原始时间串，不做解析：日志是给人看的，转成时间戳再转回来只会引入时区问题
	Time string `json:"time"`
	// Level INFO / WARN / ERROR / DEBUG
	Level string `json:"level"`
	// Caller 产生日志的位置，如 service/serial_service.go:271
	Caller string `json:"caller"`
	// Msg 消息正文
	Msg string `json:"msg"`
	// Fields 结构化字段的原始 JSON 串；前端可展开，不解析以免字段结构变化时崩
	Fields string `json:"fields"`
	// Raw 原始整行。解析不出格式的行（多行堆栈、第三方库输出）靠它兜底
	Raw string `json:"raw"`
}

// LogFileInfo 日志文件元信息
type LogFileInfo struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
	Exists  bool   `json:"exists"`
}

// LogQuery 查询条件
type LogQuery struct {
	// Levels 级别白名单（大写，空表示不过滤）
	Levels []string
	// Keyword 关键字，匹配整行原始文本（大小写不敏感）
	Keyword string
	// Limit 返回条数上限（最新的在前）
	Limit int
}

// LogResult 查询结果
type LogResult struct {
	File LogFileInfo `json:"file"`
	// Entries 最新的在前
	Entries []LogEntry `json:"entries"`
	// Scanned 扫描过的行数（过滤前），用来提示「是不是没读到更早的」
	Scanned int `json:"scanned"`
	// Truncated 是否因为字节/行数上限提前停止，为 true 时更早的日志没读
	Truncated bool `json:"truncated"`
	// Levels 扫描范围内出现过的级别，前端据此渲染筛选按钮，不写死
	Levels []string `json:"levels"`
}

// LogService 日志查看服务
type LogService struct {
	path   string
	logger *zap.Logger
}

// NewLogService 创建服务。configPath 用于从部署配置里取 log.filename——
// 日志路径**只能**来自配置，绝不接受前端传参：那等于给了个任意文件读取接口。
func NewLogService(configPath string, logger *zap.Logger) *LogService {
	return &LogService{path: resolveLogPath(configPath), logger: logger}
}

// NewLogServiceWithPath 直接用指定路径构造，跳过一次 config.yaml 解析。
//
// 给测试和「指向另一个文件排查」用：路径只能由代码/配置决定，
// 前端传来的路径永远不接受——否则这个接口就成了任意文件读取。
func NewLogServiceWithPath(path string, logger *zap.Logger) *LogService {
	if path == "" {
		path = defaultLogFile
	}
	return &LogService{path: path, logger: logger}
}

// resolveLogPath 从 config.yaml 的 log.filename 解析日志路径。
//
// 解析失败一律回退默认值而不是报错：日志页是排查工具，
// 它自己因为配置读不到而挂掉就太讽刺了。
func resolveLogPath(configPath string) string {
	if configPath == "" {
		return defaultLogFile
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return defaultLogFile
	}
	var parsed struct {
		Log struct {
			Filename string `yaml:"filename"`
		} `yaml:"log"`
	}
	if err := yaml.Unmarshal(data, &parsed); err != nil || strings.TrimSpace(parsed.Log.Filename) == "" {
		return defaultLogFile
	}
	name := strings.TrimSpace(parsed.Log.Filename)
	// 相对路径以「配置文件所在目录」为基准而不是进程 cwd：
	// docker 里两者通常一致，但本地 `go run ./cmd/serv` 从别的目录启动时会不一致。
	if !filepath.IsAbs(name) {
		return filepath.Join(filepath.Dir(configPath), name)
	}
	return name
}

// Path 当前读取的日志文件路径
func (s *LogService) Path() string { return s.path }

// Info 日志文件元信息
func (s *LogService) Info() LogFileInfo {
	info := LogFileInfo{Path: s.path}
	st, err := os.Stat(s.path)
	if err != nil {
		return info
	}
	info.Exists = true
	info.Size = st.Size()
	info.ModTime = st.ModTime().UnixMilli()
	return info
}

// Query 读取并过滤日志。
func (s *LogService) Query(q LogQuery) (*LogResult, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = defaultLogLines
	}
	if limit > maxLogLines {
		limit = maxLogLines
	}

	res := &LogResult{
		File:    s.Info(),
		Entries: []LogEntry{},
		Levels:  []string{},
	}
	if !res.File.Exists {
		return res, nil
	}

	lines, truncated, err := readTailLines(s.path, maxScanBytes, limit)
	if err != nil {
		return nil, err
	}
	res.Truncated = truncated
	res.Scanned = len(lines)

	levelSet := make(map[string]struct{})
	wanted := make(map[string]struct{}, len(q.Levels))
	for _, lv := range q.Levels {
		wanted[strings.ToUpper(strings.TrimSpace(lv))] = struct{}{}
	}
	keyword := strings.ToLower(q.Keyword)

	// 从后往前取：最新的日志才是排查时想看的
	for i := len(lines) - 1; i >= 0 && len(res.Entries) < limit; i-- {
		raw := lines[i]
		if raw == "" {
			continue
		}
		entry := parseLogLine(raw)
		if entry.Level != "" {
			levelSet[entry.Level] = struct{}{}
		}
		if len(wanted) > 0 {
			if _, ok := wanted[entry.Level]; !ok {
				continue
			}
		}
		if keyword != "" && !strings.Contains(strings.ToLower(raw), keyword) {
			continue
		}
		res.Entries = append(res.Entries, entry)
	}

	for lv := range levelSet {
		res.Levels = append(res.Levels, lv)
	}
	// 固定顺序，避免每次刷新筛选按钮跳来跳去
	order := []string{"DEBUG", "INFO", "WARN", "ERROR", ""}
	sorted := make([]string, 0, len(res.Levels))
	for _, lv := range order {
		for _, got := range res.Levels {
			if got == lv {
				sorted = append(sorted, lv)
				break
			}
		}
	}
	res.Levels = sorted
	return res, nil
}

// parseLogLine 解析一行 zap console 输出。
//
// 用 SplitN(..., 5)：第 5 段是剩余全部，即使字段 JSON 里出现制表符也不会被切断。
func parseLogLine(raw string) LogEntry {
	parts := strings.SplitN(raw, "\t", 5)
	if len(parts) < 4 {
		// 多行堆栈、第三方库 print 等：原样交出去，不要试图猜格式
		return LogEntry{Raw: raw, Msg: raw}
	}
	entry := LogEntry{
		Time:   parts[0],
		Level:  strings.ToUpper(parts[1]),
		Caller: parts[2],
		Msg:    parts[3],
		Raw:    raw,
	}
	if len(parts) == 5 {
		entry.Fields = parts[4]
	}
	return entry
}

// readTailLines 从文件尾反向读，最多读 maxBytes 字节 / wantLines+ 行。
//
// 为什么反向读而不是整个读进来再切：日志文件会一直长大，
// 而用户 99% 的场景只看最后几百行。反向读让「文件多大」和「响应多慢」解耦。
func readTailLines(path string, maxBytes int64, wantLines int) ([]string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	size := st.Size()
	if size == 0 {
		return nil, false, nil
	}

	// chunks 按「从尾部往前」的顺序收集，最后反转拼回正序
	var chunks [][]byte
	total := int64(0)
	offset := size
	truncated := false

	for offset > 0 {
		n := int64(logReadChunk)
		if offset < n {
			n = offset
		}
		offset -= n
		chunk := make([]byte, n)
		if _, err := f.ReadAt(chunk, offset); err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		chunks = append(chunks, chunk)
		total += n

		if total >= maxBytes {
			truncated = offset > 0
			break
		}
		if countNewlines(chunks) > wantLines {
			truncated = offset > 0
			break
		}
	}

	var buf bytes.Buffer
	for i := len(chunks) - 1; i >= 0; i-- {
		buf.Write(chunks[i])
	}
	data := buf.Bytes()

	// 从块边界切进来时第一行多半是半截，丢掉
	if offset > 0 {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		} else {
			data = nil
		}
	}

	text := strings.TrimRight(string(data), "\r\n")
	if text == "" {
		return nil, truncated, nil
	}
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines, truncated, nil
}

func countNewlines(chunks [][]byte) int {
	n := 0
	for _, c := range chunks {
		n += bytes.Count(c, []byte{'\n'})
	}
	return n
}
