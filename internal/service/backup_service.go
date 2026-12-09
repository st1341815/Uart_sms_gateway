package service

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/version"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v3"
	"gorm.io/gorm"
)

const (
	// BackupAppName 备份包标识，用于识别备份来源
	BackupAppName = "uart_sms_forwarder"
	// BackupFormatVersion 当前支持的最高备份格式版本
	BackupFormatVersion = 1

	backupMetaEntry   = "meta.json"
	backupDBEntry     = "database/app.db"
	backupConfigEntry = "config.yaml"

	// MaxBackupUploadSize 允许上传的备份文件大小上限（512MB）
	MaxBackupUploadSize int64 = 512 << 20
	maxMetaEntrySize    int64 = 1 << 20

	// 保留的恢复前自动备份数量
	maxPreRestoreBackups = 10
)

// backupTables 参与备份/恢复的数据表，顺序与 AutoMigrate 保持一致。
//
// ⚠️ 多设备版（gateway）比单设备版（forwarder）多 4 张表：
// user_credentials / api_keys / sms_templates / api_send_logs。
// 恢复时按「备份包里有哪张表就恢复哪张」取交集（见 buildInspect），
// 所以两个版本的备份包可以互相恢复——但缺表方向（gateway 备份 → forwarder 恢复）
// 会丢这 4 张表的数据，属预期。
//
// client_devices / register_codes 是安卓客户端接入阶段新增的：
// 前者是客户端设备身份（ECDSA 公钥），后者是一次性注册码。
//
// ⚠️ 早先这里写过「client_devices 必须和 api_keys 一起搬，否则客户端能验签
// 却没有可用的 Key」——已不成立：客户端认证只认设备签名，ClientDevice 上
// 没有、也不该有 APIKeyID。
//
// conversation_read_cursors 是未读功能新增的：位点丢了不会丢数据，
// 但会让所有历史会话重新变成未读，恢复后体验上像「全都没看过」。
var backupTables = []string{
	"properties",
	"text_messages",
	"scheduled_tasks",
	"user_credentials",
	"api_keys",
	"sms_templates",
	"api_send_logs",
	"client_devices",
	"register_codes",
	"conversation_read_cursors",
}

// BackupMeta 备份包元信息（meta.json）
type BackupMeta struct {
	App           string           `json:"app"`            // 固定为 uart_sms_forwarder
	FormatVersion int              `json:"formatVersion"`  // 备份格式版本
	AppVersion    string           `json:"appVersion"`     // 导出时的程序版本
	CreatedAt     int64            `json:"createdAt"`      // 导出时间（时间戳毫秒）
	Hostname      string           `json:"hostname"`       // 导出时的主机名
	IncludeConfig bool             `json:"includeConfig"`  // 是否包含 config.yaml
	DatabaseSize  int64            `json:"databaseSize"`   // 数据库快照字节数
	Tables        map[string]int64 `json:"tables"`         // 各表行数
	Note          string           `json:"note,omitempty"` // 备注
}

// BackupConfigSummary 备份内配置文件的摘要（不含敏感值）
type BackupConfigSummary struct {
	Users        []string `json:"users"`
	OIDCEnabled  bool     `json:"oidcEnabled"`
	Devices      []string `json:"devices"` // 多设备版：形如「英国漫游卡 (/dev/ttyACM2)」
	DatabasePath string   `json:"databasePath"`
	LogFilename  string   `json:"logFilename"`
}

// BackupInspect 备份包预检结果
type BackupInspect struct {
	Meta             BackupMeta           `json:"meta"`
	CurrentVersion   string               `json:"currentVersion"`
	CurrentTables    map[string]int64     `json:"currentTables"`
	TableCounts      map[string]int64     `json:"tableCounts"`
	RestorableTables []string             `json:"restorableTables"`
	HasConfig        bool                 `json:"hasConfig"`
	ConfigSummary    *BackupConfigSummary `json:"configSummary,omitempty"`
	Warnings         []string             `json:"warnings"`
}

// BackupExport 导出结果
type BackupExport struct {
	FileName string
	Data     []byte
	Meta     BackupMeta
}

// RestoreOptions 恢复选项
type RestoreOptions struct {
	RestoreDatabase bool
	RestoreConfig   bool
}

// RestoreResult 恢复结果
type RestoreResult struct {
	Tables           map[string]int64 `json:"tables"`
	ConfigRestored   bool             `json:"configRestored"`
	RestartRequired  bool             `json:"restartRequired"`
	PreRestoreBackup string           `json:"preRestoreBackup"`
	ConfigBackupFile string           `json:"configBackupFile,omitempty"`
	Warnings         []string         `json:"warnings"`
}

// BackupHistoryItem 服务器上保存的自动备份
type BackupHistoryItem struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"createdAt"`
}

// BackupService 备份与恢复服务
type BackupService struct {
	logger     *zap.Logger
	db         *gorm.DB
	configPath string
	dataDir    string
	backupDir  string
	mu         sync.Mutex
}

// NewBackupService 创建备份服务
func NewBackupService(logger *zap.Logger, db *gorm.DB, configPath string) *BackupService {
	service := &BackupService{
		logger:     logger,
		db:         db,
		configPath: configPath,
	}
	service.dataDir = service.resolveDataDir()
	service.backupDir = filepath.Join(service.dataDir, "backups")
	return service
}

// DataDir 数据库所在目录
func (s *BackupService) DataDir() string {
	return s.dataDir
}

// BackupDir 自动备份存放目录
func (s *BackupService) BackupDir() string {
	return s.backupDir
}

// resolveDataDir 通过 PRAGMA database_list 反查数据库文件所在目录
func (s *BackupService) resolveDataDir() string {
	var rows []struct {
		Seq  int
		Name string
		File string
	}
	if err := s.db.Raw("PRAGMA database_list").Scan(&rows).Error; err != nil {
		s.logger.Warn("读取数据库文件路径失败", zap.Error(err))
		return "."
	}
	for _, row := range rows {
		if row.Name != "main" || row.File == "" {
			continue
		}
		abs, err := filepath.Abs(row.File)
		if err != nil {
			return filepath.Dir(row.File)
		}
		return filepath.Dir(abs)
	}
	return "."
}

// Export 导出备份包（zip 字节流）
func (s *BackupService) Export(ctx context.Context, includeConfig bool, note string) (*BackupExport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.export(ctx, includeConfig, note)
}

func (s *BackupService) export(ctx context.Context, includeConfig bool, note string) (*BackupExport, error) {
	now := time.Now()

	tmpDir, err := os.MkdirTemp("", "uart-sms-backup-")
	if err != nil {
		return nil, fmt.Errorf("创建临时目录失败: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	snapshotPath := filepath.Join(tmpDir, "app.db")
	if err := s.db.WithContext(ctx).Exec("VACUUM INTO ?", snapshotPath).Error; err != nil {
		return nil, fmt.Errorf("生成数据库快照失败: %w", err)
	}

	snapshotInfo, err := os.Stat(snapshotPath)
	if err != nil {
		return nil, fmt.Errorf("读取数据库快照失败: %w", err)
	}

	tableCounts, err := s.countCurrentTables(ctx)
	if err != nil {
		return nil, err
	}

	meta := BackupMeta{
		App:           BackupAppName,
		FormatVersion: BackupFormatVersion,
		AppVersion:    version.GetVersion(),
		CreatedAt:     now.UnixMilli(),
		DatabaseSize:  snapshotInfo.Size(),
		Tables:        tableCounts,
		Note:          strings.TrimSpace(note),
	}
	if hostname, err := os.Hostname(); err == nil {
		meta.Hostname = hostname
	}

	var configData []byte
	if includeConfig && s.configPath != "" {
		data, err := os.ReadFile(s.configPath)
		switch {
		case err == nil:
			configData = data
			meta.IncludeConfig = true
		case os.IsNotExist(err):
			s.logger.Warn("配置文件不存在，备份将不包含配置文件", zap.String("path", s.configPath))
		default:
			return nil, fmt.Errorf("读取配置文件失败: %w", err)
		}
	}

	var buf bytes.Buffer
	zipWriter := zip.NewWriter(&buf)

	metaData, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("序列化备份元信息失败: %w", err)
	}
	if err := writeZipEntry(zipWriter, backupMetaEntry, metaData); err != nil {
		return nil, err
	}
	if err := writeZipEntryFromFile(zipWriter, backupDBEntry, snapshotPath); err != nil {
		return nil, err
	}
	if meta.IncludeConfig {
		if err := writeZipEntry(zipWriter, backupConfigEntry, configData); err != nil {
			return nil, err
		}
	}
	if err := zipWriter.Close(); err != nil {
		return nil, fmt.Errorf("打包备份失败: %w", err)
	}

	fileName := fmt.Sprintf("uart-sms-forwarder-backup-%s.zip", now.Format("20060102-150405"))
	s.logger.Info("导出备份完成",
		zap.String("file", fileName),
		zap.Bool("includeConfig", meta.IncludeConfig),
		zap.Int64("databaseSize", meta.DatabaseSize),
		zap.Int("zipSize", buf.Len()),
	)

	return &BackupExport{FileName: fileName, Data: buf.Bytes(), Meta: meta}, nil
}

// Inspect 预检备份包（不修改任何数据）
func (s *BackupService) Inspect(ctx context.Context, zipPath string) (*BackupInspect, error) {
	pkg, err := s.openPackage(ctx, zipPath)
	if err != nil {
		return nil, err
	}
	defer pkg.Close()
	return s.buildInspect(ctx, pkg)
}

// Restore 从备份包恢复
func (s *BackupService) Restore(ctx context.Context, zipPath string, opts RestoreOptions) (*RestoreResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !opts.RestoreDatabase && !opts.RestoreConfig {
		return nil, errors.New("请至少选择恢复数据库或恢复配置文件")
	}

	pkg, err := s.openPackage(ctx, zipPath)
	if err != nil {
		return nil, err
	}
	defer pkg.Close()

	inspect, err := s.buildInspect(ctx, pkg)
	if err != nil {
		return nil, err
	}
	if opts.RestoreConfig && !pkg.HasConfig() {
		return nil, errors.New("备份包中不包含配置文件，无法恢复配置")
	}

	result := &RestoreResult{
		Tables:   map[string]int64{},
		Warnings: inspect.Warnings,
	}

	// 恢复前先落一份自动备份，出问题还能退回去
	preBackup, err := s.export(ctx, true, "restore-pre")
	if err != nil {
		return nil, fmt.Errorf("创建恢复前自动备份失败，已中止恢复: %w", err)
	}
	if err := os.MkdirAll(s.backupDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建备份目录失败，已中止恢复: %w", err)
	}
	preBackupPath := filepath.Join(s.backupDir, fmt.Sprintf("pre-restore-%s.zip", time.Now().Format("20060102-150405")))
	if err := os.WriteFile(preBackupPath, preBackup.Data, 0o600); err != nil {
		return nil, fmt.Errorf("保存恢复前自动备份失败，已中止恢复: %w", err)
	}
	result.PreRestoreBackup = preBackupPath
	s.cleanupPreRestoreBackups()

	if opts.RestoreDatabase {
		tables := make([]string, 0, len(backupTables))
		for _, table := range backupTables {
			if _, ok := pkg.TableCounts()[table]; ok {
				tables = append(tables, table)
			}
		}
		if len(tables) == 0 {
			return nil, errors.New("备份包中没有可恢复的数据表")
		}
		if err := s.importSnapshot(ctx, pkg.SnapshotPath(), tables); err != nil {
			return nil, err
		}
		counts, err := s.countCurrentTables(ctx)
		if err != nil {
			return nil, err
		}
		result.Tables = counts
	}

	if opts.RestoreConfig {
		configBackup, err := s.restoreConfigFile(pkg.ConfigData())
		if err != nil {
			return nil, err
		}
		result.ConfigRestored = true
		result.ConfigBackupFile = configBackup
		result.RestartRequired = true
	}

	s.logger.Info("从备份恢复完成",
		zap.Bool("database", opts.RestoreDatabase),
		zap.Bool("config", opts.RestoreConfig),
		zap.String("preRestoreBackup", result.PreRestoreBackup),
	)

	return result, nil
}

// ListHistory 列出服务器上保存的自动备份
func (s *BackupService) ListHistory() ([]BackupHistoryItem, error) {
	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []BackupHistoryItem{}, nil
		}
		return nil, fmt.Errorf("读取备份目录失败: %w", err)
	}

	items := make([]BackupHistoryItem, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".zip") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		items = append(items, BackupHistoryItem{
			Name:      entry.Name(),
			Size:      info.Size(),
			CreatedAt: info.ModTime().UnixMilli(),
		})
	}

	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt > items[j].CreatedAt })
	return items, nil
}

// HistoryPath 返回服务器上某个自动备份的完整路径（带文件名校验）
func (s *BackupService) HistoryPath(name string) (string, error) {
	if name == "" || name != filepath.Base(name) || strings.Contains(name, "..") {
		return "", errors.New("非法的备份文件名")
	}
	if !strings.HasSuffix(strings.ToLower(name), ".zip") {
		return "", errors.New("非法的备份文件名")
	}
	path := filepath.Join(s.backupDir, name)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return "", errors.New("备份文件不存在")
		}
		return "", fmt.Errorf("读取备份文件失败: %w", err)
	}
	return path, nil
}

// backupPackage 已解包并校验过的备份内容
type backupPackage struct {
	tmpDir       string
	snapshotPath string
	meta         BackupMeta
	tableCounts  map[string]int64
	configData   []byte
	hasConfig    bool
}

func (p *backupPackage) SnapshotPath() string { return p.snapshotPath }
func (p *backupPackage) ConfigData() []byte   { return p.configData }
func (p *backupPackage) HasConfig() bool      { return p.hasConfig }
func (p *backupPackage) TableCounts() map[string]int64 {
	return p.tableCounts
}
func (p *backupPackage) Close() { _ = os.RemoveAll(p.tmpDir) }

// openPackage 解包备份文件并做基础校验
func (s *BackupService) openPackage(ctx context.Context, zipPath string) (*backupPackage, error) {
	zipReader, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, errors.New("无法读取备份文件，请确认上传的是本系统导出的 zip 备份包")
	}
	defer zipReader.Close()

	meta, err := readBackupMeta(zipReader)
	if err != nil {
		return nil, err
	}

	dbEntry := findZipEntry(zipReader, backupDBEntry)
	if dbEntry == nil {
		return nil, fmt.Errorf("备份包缺少数据库文件 %s", backupDBEntry)
	}

	tmpDir, err := os.MkdirTemp("", "uart-sms-restore-")
	if err != nil {
		return nil, fmt.Errorf("创建临时目录失败: %w", err)
	}

	pkg := &backupPackage{tmpDir: tmpDir, meta: meta}
	pkg.snapshotPath = filepath.Join(tmpDir, "app.db")

	if err := extractZipEntry(dbEntry, pkg.snapshotPath, MaxBackupUploadSize); err != nil {
		pkg.Close()
		return nil, err
	}

	tableCounts, err := s.inspectSnapshot(ctx, pkg.snapshotPath)
	if err != nil {
		pkg.Close()
		return nil, err
	}
	pkg.tableCounts = tableCounts

	if configEntry := findZipEntry(zipReader, backupConfigEntry); configEntry != nil {
		data, err := readZipEntry(configEntry, 8<<20)
		if err != nil {
			pkg.Close()
			return nil, err
		}
		pkg.configData = data
		pkg.hasConfig = true
	}

	return pkg, nil
}

func (s *BackupService) buildInspect(ctx context.Context, pkg *backupPackage) (*BackupInspect, error) {
	currentTables, err := s.countCurrentTables(ctx)
	if err != nil {
		return nil, err
	}

	restorable := make([]string, 0, len(backupTables))
	for _, table := range backupTables {
		if _, ok := pkg.tableCounts[table]; ok {
			restorable = append(restorable, table)
		}
	}

	inspect := &BackupInspect{
		Meta:             pkg.meta,
		CurrentVersion:   version.GetVersion(),
		CurrentTables:    currentTables,
		TableCounts:      pkg.tableCounts,
		RestorableTables: restorable,
		HasConfig:        pkg.hasConfig,
		Warnings:         make([]string, 0, 3),
	}

	if pkg.hasConfig {
		summary, err := summarizeConfig(pkg.configData)
		if err != nil {
			return nil, fmt.Errorf("备份包中的 config.yaml 无法解析: %w", err)
		}
		inspect.ConfigSummary = summary
	}

	if len(restorable) == 0 {
		inspect.Warnings = append(inspect.Warnings, "备份包的数据库中没有本系统的数据表，恢复后数据可能为空")
	}
	if pkg.meta.AppVersion != "" && pkg.meta.AppVersion != inspect.CurrentVersion {
		inspect.Warnings = append(inspect.Warnings, fmt.Sprintf(
			"备份由版本 %s 导出，当前运行版本为 %s，恢复后如有异常请升级到对应版本",
			pkg.meta.AppVersion, inspect.CurrentVersion,
		))
	}
	if pkg.hasConfig {
		inspect.Warnings = append(inspect.Warnings, "备份包含配置文件（含用户密码哈希、OIDC 密钥等敏感信息），请妥善保管")
	}

	return inspect, nil
}

// inspectSnapshot 挂载备份数据库，读取表结构与行数
func (s *BackupService) inspectSnapshot(ctx context.Context, snapshotPath string) (map[string]int64, error) {
	counts := make(map[string]int64, len(backupTables))

	err := s.db.WithContext(ctx).Connection(func(tx *gorm.DB) error {
		if err := tx.Exec("ATTACH DATABASE ? AS restoring", snapshotPath).Error; err != nil {
			return errors.New("备份包中的数据库文件无法打开，可能已损坏")
		}
		defer func() {
			if err := tx.Exec("DETACH DATABASE restoring").Error; err != nil {
				s.logger.Warn("卸载备份数据库失败", zap.Error(err))
			}
		}()

		var names []string
		if err := tx.Raw("SELECT name FROM restoring.sqlite_master WHERE type = 'table'").Scan(&names).Error; err != nil {
			return fmt.Errorf("读取备份数据库表结构失败: %w", err)
		}
		existing := make(map[string]struct{}, len(names))
		for _, name := range names {
			existing[name] = struct{}{}
		}

		for _, table := range backupTables {
			if _, ok := existing[table]; !ok {
				continue
			}
			var count int64
			if err := tx.Raw(fmt.Sprintf(`SELECT COUNT(*) FROM restoring."%s"`, table)).Scan(&count).Error; err != nil {
				return fmt.Errorf("统计备份表 %s 行数失败: %w", table, err)
			}
			counts[table] = count
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return counts, nil
}

// importSnapshot 把备份数据库中的数据整体导入当前数据库（单事务，失败自动回滚）
//
// ⚠️ 不直接 `INSERT INTO t SELECT * FROM restoring.t`：备份包可能来自更早的版本，
// 表结构（列数/列序）与当前不一致时 SELECT * 会直接报 "table has N columns but M
// values were supplied"，把用户挡在恢复门外。这里改成「取两表列名交集」，
// 缺的列走数据库默认值 —— 老备份包也能恢复，只是新加的列是空的。
func (s *BackupService) importSnapshot(ctx context.Context, snapshotPath string, tables []string) error {
	return s.db.WithContext(ctx).Connection(func(tx *gorm.DB) error {
		if err := tx.Exec("ATTACH DATABASE ? AS restoring", snapshotPath).Error; err != nil {
			return errors.New("备份包中的数据库文件无法打开，可能已损坏")
		}
		defer func() {
			if err := tx.Exec("DETACH DATABASE restoring").Error; err != nil {
				s.logger.Warn("卸载备份数据库失败", zap.Error(err))
			}
		}()

		return tx.Transaction(func(inner *gorm.DB) error {
			for _, table := range tables {
				currentColumns, err := tableColumns(inner, "", table)
				if err != nil {
					return fmt.Errorf("读取表 %s 结构失败: %w", table, err)
				}
				snapshotColumns, err := tableColumns(inner, "restoring", table)
				if err != nil {
					return fmt.Errorf("读取备份表 %s 结构失败: %w", table, err)
				}

				inSnapshot := make(map[string]struct{}, len(snapshotColumns))
				for _, column := range snapshotColumns {
					inSnapshot[column] = struct{}{}
				}
				shared := make([]string, 0, len(currentColumns))
				for _, column := range currentColumns {
					if _, ok := inSnapshot[column]; ok {
						shared = append(shared, `"`+column+`"`)
					}
				}
				if len(shared) == 0 {
					return fmt.Errorf("表 %s 在备份包与当前数据库之间没有共同字段，无法恢复", table)
				}
				if len(shared) != len(currentColumns) {
					s.logger.Warn("备份包表结构与当前版本不一致，按字段交集恢复",
						zap.String("table", table),
						zap.Int("shared_columns", len(shared)),
						zap.Int("current_columns", len(currentColumns)))
				}
				columnList := strings.Join(shared, ", ")

				if err := inner.Exec(fmt.Sprintf(`DELETE FROM "%s"`, table)).Error; err != nil {
					return fmt.Errorf("清空表 %s 失败: %w", table, err)
				}
				if err := inner.Exec(fmt.Sprintf(
					`INSERT INTO "%s" (%s) SELECT %s FROM restoring."%s"`, table, columnList, columnList, table,
				)).Error; err != nil {
					return fmt.Errorf("导入表 %s 失败: %w", table, err)
				}
			}
			return nil
		})
	})
}

// tableColumns 读取某张表的字段名（schema 为空表示当前库）
func tableColumns(tx *gorm.DB, schema, table string) ([]string, error) {
	var columns []string
	query := fmt.Sprintf(`SELECT name FROM pragma_table_info('%s')`, table)
	if schema != "" {
		query = fmt.Sprintf(`SELECT name FROM pragma_table_info('%s', '%s')`, table, schema)
	}
	if err := tx.Raw(query).Scan(&columns).Error; err != nil {
		return nil, err
	}
	return columns, nil
}

// countCurrentTables 统计当前数据库各表行数
func (s *BackupService) countCurrentTables(ctx context.Context) (map[string]int64, error) {
	counts := make(map[string]int64, len(backupTables))
	for _, table := range backupTables {
		var count int64
		if err := s.db.WithContext(ctx).Raw(fmt.Sprintf(`SELECT COUNT(*) FROM "%s"`, table)).Scan(&count).Error; err != nil {
			return nil, fmt.Errorf("统计表 %s 行数失败: %w", table, err)
		}
		counts[table] = count
	}
	return counts, nil
}

// restoreConfigFile 把备份中的 App 配置段合并回当前配置文件
func (s *BackupService) restoreConfigFile(configData []byte) (string, error) {
	if s.configPath == "" {
		return "", errors.New("当前未指定配置文件路径，无法恢复配置")
	}
	if len(configData) == 0 {
		return "", errors.New("备份包中不包含配置文件")
	}

	appSection, err := extractAppSection(configData)
	if err != nil {
		return "", err
	}

	var current []byte
	current, err = os.ReadFile(s.configPath)
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("读取当前配置文件失败: %w", err)
	}

	merged, err := mergeAppSection(current, appSection)
	if err != nil {
		return "", err
	}

	var check map[string]any
	if err := yaml.Unmarshal(merged, &check); err != nil {
		return "", fmt.Errorf("合并后的配置文件无法解析，已取消写入: %w", err)
	}

	backupFile := ""
	if len(current) > 0 {
		backupFile = fmt.Sprintf("%s.bak-%s", s.configPath, time.Now().Format("20060102-150405"))
		if abs, err := filepath.Abs(backupFile); err == nil {
			backupFile = abs
		}
		if err := os.WriteFile(backupFile, current, 0o600); err != nil {
			return "", fmt.Errorf("备份当前配置文件失败: %w", err)
		}
	}

	mode := os.FileMode(0o600)
	if info, err := os.Stat(s.configPath); err == nil && info.Mode().Perm() != 0 {
		mode = info.Mode().Perm()
	}

	tmpPath := s.configPath + ".tmp"
	if err := os.WriteFile(tmpPath, merged, mode); err != nil {
		return "", fmt.Errorf("写入配置文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, s.configPath); err != nil {
		// docker 部署时 config.yaml 常以单文件 bind mount 挂载，rename 会返回 EBUSY，
		// 这种情况下退化为直接覆盖写（inode 不变，宿主机上的文件同样被更新）
		_ = os.Remove(tmpPath)
		if writeErr := os.WriteFile(s.configPath, merged, mode); writeErr != nil {
			return "", fmt.Errorf("替换配置文件失败: %w", writeErr)
		}
		s.logger.Warn("配置文件无法原子替换，已直接覆盖写入", zap.String("path", s.configPath), zap.Error(err))
	}

	return backupFile, nil
}

// cleanupPreRestoreBackups 只保留最近的若干个恢复前自动备份
func (s *BackupService) cleanupPreRestoreBackups() {
	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		return
	}

	type backupFile struct {
		path    string
		modTime time.Time
	}
	files := make([]backupFile, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "pre-restore-") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, backupFile{path: filepath.Join(s.backupDir, entry.Name()), modTime: info.ModTime()})
	}
	if len(files) <= maxPreRestoreBackups {
		return
	}

	sort.Slice(files, func(i, j int) bool { return files[i].modTime.After(files[j].modTime) })
	for _, file := range files[maxPreRestoreBackups:] {
		if err := os.Remove(file.path); err != nil {
			s.logger.Warn("清理旧的自动备份失败", zap.String("file", file.path), zap.Error(err))
		}
	}
}

// ==================== 配置文件处理 ====================

// extractAppSection 从配置文件内容中取出 App 段
func extractAppSection(configData []byte) (any, error) {
	var parsed map[string]any
	if err := yaml.Unmarshal(configData, &parsed); err != nil {
		return nil, fmt.Errorf("备份中的配置文件无法解析: %w", err)
	}
	for key, value := range parsed {
		if strings.EqualFold(key, "app") {
			if value == nil {
				return nil, errors.New("备份配置中的 App 段为空")
			}
			return value, nil
		}
	}
	return nil, errors.New("备份配置中缺少 App 段（用户、JWT、串口、OIDC 配置）")
}

// mergeAppSection 用新的 App 段替换当前配置文件中的 App 段，其余段落（含注释）保持不变
func mergeAppSection(current []byte, app any) ([]byte, error) {
	var sectionBuf bytes.Buffer
	encoder := yaml.NewEncoder(&sectionBuf)
	encoder.SetIndent(2)
	if err := encoder.Encode(map[string]any{"App": app}); err != nil {
		return nil, fmt.Errorf("序列化 App 配置失败: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("序列化 App 配置失败: %w", err)
	}
	sectionLines := strings.Split(strings.TrimRight(sectionBuf.String(), "\n"), "\n")

	if len(bytes.TrimSpace(current)) == 0 {
		header := "# 由备份恢复生成，请核对 database / log / server 段是否与当前部署一致\n"
		return []byte(header + strings.Join(sectionLines, "\n") + "\n"), nil
	}

	lines := strings.Split(string(current), "\n")
	start := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			continue
		}
		key := trimmed
		if idx := strings.Index(trimmed, ":"); idx >= 0 {
			key = trimmed[:idx]
		}
		if strings.EqualFold(strings.TrimSpace(key), "App") {
			start = i
			break
		}
	}

	if start < 0 {
		text := strings.TrimRight(string(current), "\n")
		return []byte(text + "\n\n" + strings.Join(sectionLines, "\n") + "\n"), nil
	}

	end := start + 1
	for end < len(lines) {
		line := lines[end]
		if strings.TrimSpace(line) == "" || line[0] == ' ' || line[0] == '\t' {
			end++
			continue
		}
		break
	}

	merged := make([]string, 0, len(lines)+len(sectionLines))
	merged = append(merged, lines[:start]...)
	merged = append(merged, sectionLines...)
	merged = append(merged, "")
	merged = append(merged, lines[end:]...)
	return []byte(strings.TrimRight(strings.Join(merged, "\n"), "\n") + "\n"), nil
}

// summarizeConfig 提取配置文件中的非敏感摘要
func summarizeConfig(configData []byte) (*BackupConfigSummary, error) {
	var parsed struct {
		Database struct {
			Sqlite struct {
				Path string `yaml:"path"`
			} `yaml:"sqlite"`
		} `yaml:"database"`
		Log struct {
			Filename string `yaml:"filename"`
		} `yaml:"log"`
		App struct {
			Users map[string]string `yaml:"Users"`
			OIDC  *struct {
				Enabled bool `yaml:"Enabled"`
			} `yaml:"OIDC"`
			Serial struct {
				// 多设备版：Devices 列表；Port 是单设备时代留下的兼容字段
				Port    string `yaml:"Port"`
				Devices []struct {
					ID      string `yaml:"ID"`
					Name    string `yaml:"Name"`
					Port    string `yaml:"Port"`
					Enabled bool   `yaml:"Enabled"`
				} `yaml:"Devices"`
			} `yaml:"Serial"`
		} `yaml:"App"`
	}
	if err := yaml.Unmarshal(configData, &parsed); err != nil {
		return nil, err
	}

	users := make([]string, 0, len(parsed.App.Users))
	for name := range parsed.App.Users {
		users = append(users, name)
	}
	sort.Strings(users)

	devices := make([]string, 0, len(parsed.App.Serial.Devices))
	for _, device := range parsed.App.Serial.Devices {
		label := device.Name
		if label == "" {
			label = device.ID
		}
		if label == "" {
			label = device.Port
		}
		if device.Port != "" {
			label = fmt.Sprintf("%s (%s)", label, device.Port)
		}
		if !device.Enabled {
			label += " · 已停用"
		}
		devices = append(devices, label)
	}
	if len(devices) == 0 && parsed.App.Serial.Port != "" {
		devices = append(devices, parsed.App.Serial.Port)
	}

	summary := &BackupConfigSummary{
		Users:        users,
		Devices:      devices,
		DatabasePath: parsed.Database.Sqlite.Path,
		LogFilename:  parsed.Log.Filename,
	}
	if parsed.App.OIDC != nil {
		summary.OIDCEnabled = parsed.App.OIDC.Enabled
	}
	return summary, nil
}

// ==================== zip 辅助 ====================

func readBackupMeta(zipReader *zip.ReadCloser) (BackupMeta, error) {
	var meta BackupMeta

	entry := findZipEntry(zipReader, backupMetaEntry)
	if entry == nil {
		return meta, fmt.Errorf("备份包缺少 %s，可能不是本系统导出的备份", backupMetaEntry)
	}

	data, err := readZipEntry(entry, maxMetaEntrySize)
	if err != nil {
		return meta, err
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, fmt.Errorf("备份元信息无法解析: %w", err)
	}
	if meta.App != BackupAppName {
		return meta, errors.New("备份包不属于本系统（标识不匹配）")
	}
	if meta.FormatVersion > BackupFormatVersion {
		return meta, fmt.Errorf("备份格式版本 %d 高于当前程序支持的 %d，请先升级程序", meta.FormatVersion, BackupFormatVersion)
	}
	return meta, nil
}

func findZipEntry(zipReader *zip.ReadCloser, name string) *zip.File {
	for _, file := range zipReader.File {
		if file.Name == name {
			return file
		}
	}
	return nil
}

func readZipEntry(file *zip.File, limit int64) ([]byte, error) {
	reader, err := file.Open()
	if err != nil {
		return nil, fmt.Errorf("读取备份内容 %s 失败: %w", file.Name, err)
	}
	defer reader.Close()

	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, fmt.Errorf("读取备份内容 %s 失败: %w", file.Name, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("备份内容 %s 超过大小限制", file.Name)
	}
	return data, nil
}

func extractZipEntry(file *zip.File, target string, limit int64) error {
	reader, err := file.Open()
	if err != nil {
		return fmt.Errorf("读取备份内容 %s 失败: %w", file.Name, err)
	}
	defer reader.Close()

	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}

	written, copyErr := io.Copy(out, io.LimitReader(reader, limit+1))
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("解压备份内容 %s 失败: %w", file.Name, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("写入临时文件失败: %w", closeErr)
	}
	if written > limit {
		_ = os.Remove(target)
		return fmt.Errorf("备份内容 %s 超过大小限制", file.Name)
	}
	return nil
}

func writeZipEntry(zipWriter *zip.Writer, name string, data []byte) error {
	writer, err := zipWriter.Create(name)
	if err != nil {
		return fmt.Errorf("写入备份内容 %s 失败: %w", name, err)
	}
	if _, err := writer.Write(data); err != nil {
		return fmt.Errorf("写入备份内容 %s 失败: %w", name, err)
	}
	return nil
}

func writeZipEntryFromFile(zipWriter *zip.Writer, name string, path string) error {
	source, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("读取文件 %s 失败: %w", path, err)
	}
	defer source.Close()

	writer, err := zipWriter.Create(name)
	if err != nil {
		return fmt.Errorf("写入备份内容 %s 失败: %w", name, err)
	}
	if _, err := io.Copy(writer, source); err != nil {
		return fmt.Errorf("写入备份内容 %s 失败: %w", name, err)
	}
	return nil
}
