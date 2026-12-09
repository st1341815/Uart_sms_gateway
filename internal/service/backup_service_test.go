package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestMergeAppSection(t *testing.T) {
	app := map[string]any{
		"JWT": map[string]any{"Secret": "new-secret"},
	}

	t.Run("replace existing section keeps other sections and comments", func(t *testing.T) {
		current := strings.Join([]string{
			"# 顶部注释",
			"database:",
			"  type: sqlite",
			"  sqlite:",
			"    path: ./data/app.db",
			"App:",
			"  JWT:",
			"    Secret: old-secret",
			"# 日志配置",
			"log:",
			"  level: info",
			"",
		}, "\n")

		merged, err := mergeAppSection([]byte(current), app)
		if err != nil {
			t.Fatalf("mergeAppSection() error = %v", err)
		}
		text := string(merged)
		if strings.Contains(text, "old-secret") {
			t.Fatalf("旧配置未被替换: %s", text)
		}
		if !strings.Contains(text, "new-secret") {
			t.Fatalf("新配置未写入: %s", text)
		}
		if !strings.Contains(text, "path: ./data/app.db") || !strings.Contains(text, "# 日志配置") {
			t.Fatalf("其它段或注释丢失: %s", text)
		}
		if strings.Count(text, "App:") != 1 {
			t.Fatalf("App 段重复: %s", text)
		}
	})

	t.Run("append when section missing", func(t *testing.T) {
		current := "database:\n  type: sqlite\n"
		merged, err := mergeAppSection([]byte(current), app)
		if err != nil {
			t.Fatalf("mergeAppSection() error = %v", err)
		}
		text := string(merged)
		if !strings.Contains(text, "database:") || !strings.Contains(text, "new-secret") {
			t.Fatalf("合并结果不正确: %s", text)
		}
	})

	t.Run("lowercase key is recognised", func(t *testing.T) {
		current := "app:\n  JWT:\n    Secret: old\nlog:\n  level: info\n"
		merged, err := mergeAppSection([]byte(current), app)
		if err != nil {
			t.Fatalf("mergeAppSection() error = %v", err)
		}
		text := string(merged)
		if strings.Contains(text, "old") || !strings.Contains(text, "new-secret") {
			t.Fatalf("小写 app 段未替换: %s", text)
		}
		if !strings.Contains(text, "level: info") {
			t.Fatalf("log 段丢失: %s", text)
		}
	})

	t.Run("empty current file", func(t *testing.T) {
		merged, err := mergeAppSection(nil, app)
		if err != nil {
			t.Fatalf("mergeAppSection() error = %v", err)
		}
		if !strings.Contains(string(merged), "new-secret") {
			t.Fatalf("空配置合并失败: %s", string(merged))
		}
	})
}

func TestExtractAppSection(t *testing.T) {
	app, err := extractAppSection([]byte("App:\n  JWT:\n    Secret: abc\n  Serial:\n    Port: /dev/ttyUSB0\n"))
	if err != nil {
		t.Fatalf("extractAppSection() error = %v", err)
	}
	section, ok := app.(map[string]any)
	if !ok {
		t.Fatalf("App 段类型异常: %T", app)
	}
	if _, ok := section["JWT"]; !ok {
		t.Fatalf("App 段缺少 JWT: %v", section)
	}

	if _, err := extractAppSection([]byte("database:\n  type: sqlite\n")); err == nil {
		t.Fatal("缺少 App 段时应返回错误")
	}
	if _, err := extractAppSection([]byte("App:\n  - broken\n   bad: [")); err == nil {
		t.Fatal("非法 YAML 应返回错误")
	}
}

func newBackupTestDB(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Property{},
		&models.TextMessage{},
		&models.ScheduledTask{},
		&models.UserCredential{},
		&models.APIKey{},
		&models.SMSTemplate{},
		&models.APISendLog{},
		&models.ClientDevice{},
		&models.RegisterCode{},
		&models.ConversationReadCursor{},
	); err != nil {
		t.Fatalf("迁移测试数据库失败: %v", err)
	}
	return db, dir
}

func TestBackupExportAndRestore(t *testing.T) {
	ctx := context.Background()
	db, dir := newBackupTestDB(t)

	db.Create(&models.Property{ID: "notification_channels", Name: "通知渠道配置", Value: "[]", CreatedAt: 1, UpdatedAt: 1})
	db.Create(&models.TextMessage{ID: "m1", From: "10086", To: "10010", Content: "原始短信", Type: models.MessageTypeIncoming, Status: models.MessageStatusReceived, CreatedAt: 1, UpdatedAt: 1})
	db.Create(&models.ScheduledTask{ID: "t1", Name: "季度提醒", Enabled: true, IntervalDays: 90, PhoneNumber: "10086", Content: "hello", CreatedAt: 1, UpdatedAt: 1})

	configPath := filepath.Join(dir, "config.yaml")
	configContent := strings.Join([]string{
		"database:",
		"  enabled: true",
		"  type: sqlite",
		"  sqlite:",
		"    path: ./data/app.db",
		"App:",
		"  JWT:",
		"    Secret: backup-secret",
		"  Users:",
		"    admin: $2y$12$abcdefghijklmnopqrstuv",
		"",
	}, "\n")
	if err := os.WriteFile(configPath, []byte(configContent), 0o600); err != nil {
		t.Fatalf("写入测试配置失败: %v", err)
	}

	svc := NewBackupService(zap.NewNop(), db, configPath)

	exported, err := svc.Export(ctx, true, "单元测试")
	if err != nil {
		t.Fatalf("导出备份失败: %v", err)
	}
	if !exported.Meta.IncludeConfig {
		t.Fatal("备份应包含配置文件")
	}
	if exported.Meta.Tables["text_messages"] != 1 {
		t.Fatalf("备份行数统计异常: %v", exported.Meta.Tables)
	}

	zipPath := filepath.Join(dir, "backup.zip")
	if err := os.WriteFile(zipPath, exported.Data, 0o600); err != nil {
		t.Fatalf("写入备份文件失败: %v", err)
	}

	inspect, err := svc.Inspect(ctx, zipPath)
	if err != nil {
		t.Fatalf("预检备份失败: %v", err)
	}
	if inspect.TableCounts["text_messages"] != 1 {
		t.Fatalf("预检行数异常: %v", inspect.TableCounts)
	}
	if inspect.ConfigSummary == nil || len(inspect.ConfigSummary.Users) != 1 {
		t.Fatalf("预检配置摘要异常: %+v", inspect.ConfigSummary)
	}

	// 模拟误删数据 + 配置被改坏
	if err := db.Exec(`DELETE FROM text_messages`).Error; err != nil {
		t.Fatalf("清空短信失败: %v", err)
	}
	db.Create(&models.TextMessage{ID: "m2", Content: "误写", Type: models.MessageTypeIncoming, Status: models.MessageStatusReceived, CreatedAt: 2, UpdatedAt: 2})
	if err := os.WriteFile(configPath, []byte("database:\n  type: sqlite\nApp:\n  JWT:\n    Secret: broken\n"), 0o600); err != nil {
		t.Fatalf("写入损坏配置失败: %v", err)
	}

	result, err := svc.Restore(ctx, zipPath, RestoreOptions{RestoreDatabase: true, RestoreConfig: true})
	if err != nil {
		t.Fatalf("恢复备份失败: %v", err)
	}
	if result.Tables["text_messages"] != 1 {
		t.Fatalf("恢复后短信行数异常: %v", result.Tables)
	}
	if !result.ConfigRestored || !result.RestartRequired {
		t.Fatalf("配置恢复状态异常: %+v", result)
	}
	if result.PreRestoreBackup == "" {
		t.Fatal("缺少恢复前自动备份")
	}
	if _, err := os.Stat(result.PreRestoreBackup); err != nil {
		t.Fatalf("恢复前自动备份文件不存在: %v", err)
	}

	var restored models.TextMessage
	if err := db.First(&restored, "id = ?", "m1").Error; err != nil {
		t.Fatalf("恢复后的原始短信不存在: %v", err)
	}
	if restored.Content != "原始短信" {
		t.Fatalf("恢复内容异常: %+v", restored)
	}
	var wrong models.TextMessage
	if err := db.First(&wrong, "id = ?", "m2").Error; err == nil {
		t.Fatal("恢复后不应保留误写数据")
	}

	restoredConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("读取恢复后的配置失败: %v", err)
	}
	if !strings.Contains(string(restoredConfig), "backup-secret") {
		t.Fatalf("配置未恢复: %s", restoredConfig)
	}
	if !strings.Contains(string(restoredConfig), "database:") {
		t.Fatalf("配置 database 段丢失: %s", restoredConfig)
	}
}

func TestBackupRejectsBrokenPackage(t *testing.T) {
	ctx := context.Background()
	db, dir := newBackupTestDB(t)
	svc := NewBackupService(zap.NewNop(), db, filepath.Join(dir, "config.yaml"))

	broken := filepath.Join(dir, "broken.zip")
	if err := os.WriteFile(broken, []byte("not a zip"), 0o600); err != nil {
		t.Fatalf("写入损坏文件失败: %v", err)
	}
	if _, err := svc.Inspect(ctx, broken); err == nil {
		t.Fatal("损坏的备份文件应被拒绝")
	}
	if _, err := svc.Restore(ctx, broken, RestoreOptions{RestoreDatabase: true}); err == nil {
		t.Fatal("损坏的备份文件不应能恢复")
	}
}

func TestHistoryPathRejectsTraversal(t *testing.T) {
	db, dir := newBackupTestDB(t)
	svc := NewBackupService(zap.NewNop(), db, filepath.Join(dir, "config.yaml"))

	for _, name := range []string{"../etc/passwd", "a/b.zip", "test.txt", ""} {
		if _, err := svc.HistoryPath(name); err == nil {
			t.Fatalf("非法文件名 %q 应被拒绝", name)
		}
	}
}
