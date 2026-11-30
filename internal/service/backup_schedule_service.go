package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	"go.uber.org/zap"
)

const (
	// PropertyIDBackupSchedule 定时备份配置在 properties 表里的 ID
	PropertyIDBackupSchedule = "backup_schedule"
	// PropertyIDBackupRuns 定时备份执行历史
	PropertyIDBackupRuns = "backup_runs"

	// 执行历史最多保留条数
	maxBackupRunRecords = 50
	// 每个远端目标默认保留份数
	defaultBackupKeep = 7
)

// BackupScheduleConfig 定时备份配置（整体存 properties 表，随备份包一起走）
type BackupScheduleConfig struct {
	Enabled       bool           `json:"enabled"`
	Cron          string         `json:"cron"` // 标准 5 段表达式，如 0 3 * * *
	IncludeConfig bool           `json:"includeConfig"`
	Keep          int            `json:"keep"` // 每个目标保留最近 N 份
	Targets       []BackupTarget `json:"targets"`
}

// BackupRunTargetResult 单个远端目标的执行结果
type BackupRunTargetResult struct {
	TargetID   string `json:"targetId"`
	TargetName string `json:"targetName"`
	Success    bool   `json:"success"`
	Error      string `json:"error,omitempty"`
	ObjectName string `json:"objectName,omitempty"`
}

// BackupRunRecord 一次定时/手动备份的执行记录
type BackupRunRecord struct {
	ID       string                  `json:"id"`
	At       int64                   `json:"at"`
	Trigger  string                  `json:"trigger"` // schedule | manual
	Success  bool                    `json:"success"`
	FileName string                  `json:"fileName"`
	Size     int64                   `json:"size"`
	Tables   map[string]int64        `json:"tables,omitempty"`
	Targets  []BackupRunTargetResult `json:"targets"`
	Error    string                  `json:"error,omitempty"`
}

// BackupScheduleService 定时备份 + 远端存储
type BackupScheduleService struct {
	logger   *zap.Logger
	backup   *BackupService
	property *PropertyService
	box      *SecretBox

	cron     *cron.Cron
	started  bool
	entryID  cron.EntryID
	hasEntry bool

	mu sync.Mutex // 串行化「执行一次」，避免定时与手动撞车
}

// NewBackupScheduleService 创建服务
func NewBackupScheduleService(logger *zap.Logger, backup *BackupService, property *PropertyService, box *SecretBox) *BackupScheduleService {
	return &BackupScheduleService{
		logger:   logger,
		backup:   backup,
		property: property,
		box:      box,
		cron:     cron.New(),
	}
}

// ==================== 配置读写 ====================

// LoadConfig 读取配置（含密文，内部使用）
func (s *BackupScheduleService) LoadConfig(ctx context.Context) (*BackupScheduleConfig, error) {
	var cfg BackupScheduleConfig
	if err := s.property.GetValue(ctx, PropertyIDBackupSchedule, &cfg); err != nil {
		return nil, fmt.Errorf("读取定时备份配置失败: %w", err)
	}
	if cfg.Keep <= 0 {
		cfg.Keep = defaultBackupKeep
	}
	if cfg.Cron == "" {
		cfg.Cron = "0 3 * * *"
	}
	if cfg.Targets == nil {
		cfg.Targets = []BackupTarget{}
	}
	return &cfg, nil
}

// ViewConfig 返回给前端的配置（抹掉密钥）
func (s *BackupScheduleService) ViewConfig(ctx context.Context) (*BackupScheduleConfig, error) {
	cfg, err := s.LoadConfig(ctx)
	if err != nil {
		return nil, err
	}
	view := *cfg
	view.Targets = make([]BackupTarget, 0, len(cfg.Targets))
	for _, target := range cfg.Targets {
		view.Targets = append(view.Targets, target.View())
	}
	return &view, nil
}

// SaveConfig 保存配置：校验 cron、加密新填的密钥、保留未修改的旧密钥
func (s *BackupScheduleService) SaveConfig(ctx context.Context, cfg *BackupScheduleConfig) error {
	if cfg == nil {
		return errors.New("配置不能为空")
	}
	if cfg.Cron == "" {
		cfg.Cron = "0 3 * * *"
	}
	if _, err := cron.ParseStandard(cfg.Cron); err != nil {
		return fmt.Errorf("cron 表达式不合法（形如 0 3 * * *，5 段）: %w", err)
	}
	if cfg.Keep <= 0 {
		cfg.Keep = defaultBackupKeep
	}
	if cfg.Keep > 365 {
		cfg.Keep = 365
	}

	previous, _ := s.LoadConfig(ctx)
	previousByID := make(map[string]BackupTarget, len(previous.Targets))
	for _, target := range previous.Targets {
		previousByID[target.ID] = target
	}

	seen := make(map[string]struct{}, len(cfg.Targets))
	for i := range cfg.Targets {
		target := &cfg.Targets[i]
		if target.Type != RemoteTypeS3 && target.Type != RemoteTypeWebDAV {
			return fmt.Errorf("第 %d 个目标的类型 %q 不受支持", i+1, target.Type)
		}
		if target.ID == "" {
			target.ID = uuid.NewString()
		}
		if _, dup := seen[target.ID]; dup {
			return errors.New("存在重复的存储目标")
		}
		seen[target.ID] = struct{}{}

		if strings.TrimSpace(target.Name) == "" {
			if target.Type == RemoteTypeS3 {
				target.Name = "S3 " + target.Bucket
			} else {
				target.Name = "WebDAV"
			}
		}
		target.Prefix = cleanPrefix(target.Prefix)

		prev := previousByID[target.ID]
		if target.Type == RemoteTypeS3 {
			target.Password, target.PasswordEnc = "", ""
			if target.SecretKey != "" {
				enc, err := s.box.Encrypt(target.SecretKey)
				if err != nil {
					return fmt.Errorf("加密 SecretKey 失败: %w", err)
				}
				target.SecretEnc = enc
			} else {
				// 留空 = 不修改
				target.SecretEnc = prev.SecretEnc
			}
			if target.AccessKey == "" {
				target.AccessKey = prev.AccessKey
			}
		} else {
			target.SecretKey, target.SecretEnc = "", ""
			target.AccessKey, target.Region, target.Bucket = "", "", ""
			target.Endpoint, target.UseSSL, target.PathStyle = "", false, false
			if target.Password != "" {
				enc, err := s.box.Encrypt(target.Password)
				if err != nil {
					return fmt.Errorf("加密密码失败: %w", err)
				}
				target.PasswordEnc = enc
			} else {
				target.PasswordEnc = prev.PasswordEnc
			}
			if target.Username == "" {
				target.Username = prev.Username
			}
		}
	}

	if err := s.property.Set(ctx, PropertyIDBackupSchedule, "定时备份配置", cfg); err != nil {
		return fmt.Errorf("保存定时备份配置失败: %w", err)
	}
	if err := s.Reload(ctx); err != nil {
		return err
	}
	s.logger.Info("定时备份配置已保存",
		zap.Bool("enabled", cfg.Enabled),
		zap.String("cron", cfg.Cron),
		zap.Int("targets", len(cfg.Targets)))
	return nil
}

// Reload 按当前配置重建 cron 计划
func (s *BackupScheduleService) Reload(ctx context.Context) error {
	if !s.started {
		return nil
	}
	if s.hasEntry {
		s.cron.Remove(s.entryID)
		s.hasEntry = false
	}

	cfg, err := s.LoadConfig(ctx)
	if err != nil {
		return err
	}
	if !cfg.Enabled {
		s.logger.Info("定时备份已停用")
		return nil
	}
	hasEnabledTarget := false
	for _, target := range cfg.Targets {
		if target.Enabled {
			hasEnabledTarget = true
			break
		}
	}
	if !hasEnabledTarget {
		s.logger.Warn("定时备份已启用但没有可用的存储目标，暂不调度")
		return nil
	}

	entryID, err := s.cron.AddFunc(cfg.Cron, func() {
		ctx := context.Background()
		record, err := s.RunOnce(ctx, "schedule")
		if err != nil {
			s.logger.Error("定时备份执行失败", zap.Error(err))
			return
		}
		if !record.Success {
			s.logger.Warn("定时备份部分目标失败", zap.String("file", record.FileName))
		}
	})
	if err != nil {
		return fmt.Errorf("注册定时备份计划失败: %w", err)
	}
	s.entryID = entryID
	s.hasEntry = true
	s.logger.Info("定时备份已启用", zap.String("cron", cfg.Cron), zap.Int("keep", cfg.Keep))
	return nil
}

// Start 启动调度器（应用启动时调用一次）
func (s *BackupScheduleService) Start(ctx context.Context) {
	s.started = true
	if err := s.Reload(ctx); err != nil {
		s.logger.Error("初始化定时备份失败", zap.Error(err))
	}
	s.cron.Start()
	s.logger.Info("定时备份调度器已启动")
}

// Stop 停止调度器
func (s *BackupScheduleService) Stop() {
	if s.cron != nil {
		s.cron.Stop()
	}
}

// ==================== 执行 ====================

// RunOnce 立即执行一次：导出 → 逐个目标上传 → 按保留份数清理
func (s *BackupScheduleService) RunOnce(ctx context.Context, trigger string) (*BackupRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.LoadConfig(ctx)
	if err != nil {
		return nil, err
	}

	targets := make([]BackupTarget, 0, len(cfg.Targets))
	for _, target := range cfg.Targets {
		if target.Enabled {
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 {
		return nil, errors.New("没有启用的存储目标，请先在「定时备份」里添加并启用")
	}

	exported, err := s.backup.Export(ctx, cfg.IncludeConfig, "auto-"+trigger)
	if err != nil {
		return nil, fmt.Errorf("生成备份包失败: %w", err)
	}

	record := &BackupRunRecord{
		ID:       uuid.NewString(),
		At:       time.Now().UnixMilli(),
		Trigger:  trigger,
		FileName: exported.FileName,
		Size:     int64(len(exported.Data)),
		Tables:   exported.Meta.Tables,
		Targets:  make([]BackupRunTargetResult, 0, len(targets)),
		Success:  true,
	}

	for _, target := range targets {
		result := BackupRunTargetResult{TargetID: target.ID, TargetName: target.Name}
		storage, err := newRemoteStorage(target, s.box)
		if err != nil {
			result.Error = err.Error()
		} else if err := storage.Upload(ctx, exported.FileName, exported.Data); err != nil {
			result.Error = err.Error()
		} else {
			result.Success = true
			result.ObjectName = exported.FileName
			if pruned, err := s.prune(storage, cfg.Keep); err != nil {
				s.logger.Warn("清理远端旧备份失败", zap.String("target", target.Name), zap.Error(err))
			} else if pruned > 0 {
				s.logger.Info("已清理远端旧备份", zap.String("target", target.Name), zap.Int("count", pruned))
			}
		}
		if !result.Success {
			record.Success = false
			s.logger.Warn("上传备份到远端失败",
				zap.String("target", target.Name),
				zap.String("type", target.Type),
				zap.String("error", result.Error))
		}
		record.Targets = append(record.Targets, result)
	}

	s.appendRunRecord(ctx, record)
	return record, nil
}

// prune 只保留最近 keep 份备份
func (s *BackupScheduleService) prune(storage RemoteStorage, keep int) (int, error) {
	if keep <= 0 {
		return 0, nil
	}
	objects, err := storage.List(context.Background())
	if err != nil {
		return 0, err
	}
	if len(objects) <= keep {
		return 0, nil
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].LastModified > objects[j].LastModified })

	removed := 0
	for _, object := range objects[keep:] {
		if err := storage.Delete(context.Background(), object.Name); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// ==================== 执行历史 ====================

// ListRuns 读取执行历史（新的在前）
func (s *BackupScheduleService) ListRuns(ctx context.Context) ([]BackupRunRecord, error) {
	var records []BackupRunRecord
	if err := s.property.GetValue(ctx, PropertyIDBackupRuns, &records); err != nil {
		// 从未执行过时 properties 里是空数组，解析不会报错；真报错就当空历史
		s.logger.Debug("读取备份执行历史失败，按空处理", zap.Error(err))
		return []BackupRunRecord{}, nil
	}
	if records == nil {
		records = []BackupRunRecord{}
	}
	return records, nil
}

func (s *BackupScheduleService) appendRunRecord(ctx context.Context, record *BackupRunRecord) {
	records, err := s.ListRuns(ctx)
	if err != nil {
		records = []BackupRunRecord{}
	}
	records = append([]BackupRunRecord{*record}, records...)
	if len(records) > maxBackupRunRecords {
		records = records[:maxBackupRunRecords]
	}
	if err := s.property.Set(ctx, PropertyIDBackupRuns, "定时备份执行历史", records); err != nil {
		s.logger.Warn("保存备份执行历史失败", zap.Error(err))
	}
}

// ==================== 远端操作 ====================

// storageFor 按 ID 取已配置目标的客户端
func (s *BackupScheduleService) storageFor(ctx context.Context, targetID string) (RemoteStorage, BackupTarget, error) {
	cfg, err := s.LoadConfig(ctx)
	if err != nil {
		return nil, BackupTarget{}, err
	}
	for _, target := range cfg.Targets {
		if target.ID != targetID {
			continue
		}
		storage, err := newRemoteStorage(target, s.box)
		if err != nil {
			return nil, target, err
		}
		return storage, target, nil
	}
	return nil, BackupTarget{}, errors.New("存储目标不存在")
}

// ListRemote 列出某个目标上的备份文件（新的在前）
func (s *BackupScheduleService) ListRemote(ctx context.Context, targetID string) ([]RemoteObject, error) {
	storage, _, err := s.storageFor(ctx, targetID)
	if err != nil {
		return nil, err
	}
	objects, err := storage.List(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].LastModified > objects[j].LastModified })
	return objects, nil
}

// DownloadRemote 从远端下载一个备份包
func (s *BackupScheduleService) DownloadRemote(ctx context.Context, targetID, name string) ([]byte, error) {
	if err := validateRemoteName(name); err != nil {
		return nil, err
	}
	storage, _, err := s.storageFor(ctx, targetID)
	if err != nil {
		return nil, err
	}
	return storage.Download(ctx, name)
}

// DeleteRemote 删除远端的一个备份包
func (s *BackupScheduleService) DeleteRemote(ctx context.Context, targetID, name string) error {
	if err := validateRemoteName(name); err != nil {
		return err
	}
	storage, _, err := s.storageFor(ctx, targetID)
	if err != nil {
		return err
	}
	return storage.Delete(ctx, name)
}

// RestoreFromRemote 从远端备份直接恢复
func (s *BackupScheduleService) RestoreFromRemote(ctx context.Context, targetID, name string, opts RestoreOptions) (*RestoreResult, error) {
	if err := validateRemoteName(name); err != nil {
		return nil, err
	}
	storage, _, err := s.storageFor(ctx, targetID)
	if err != nil {
		return nil, err
	}
	data, err := storage.Download(ctx, name)
	if err != nil {
		return nil, err
	}
	tmpPath, cleanup, err := writeTempFile("sms-remote-restore-*.zip", data)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	result, err := s.backup.Restore(ctx, tmpPath, opts)
	if err != nil {
		return nil, err
	}
	if opts.RestoreDatabase {
		s.property.InvalidateCache()
	}
	return result, nil
}

// TestTarget 用「表单里当前填的值」测连通性，不必先保存
func (s *BackupScheduleService) TestTarget(ctx context.Context, target BackupTarget) error {
	// 没填密钥时沿用库里已保存的那份
	if target.Type == RemoteTypeS3 && target.SecretKey == "" {
		if existing, ok := s.findTarget(ctx, target.ID); ok {
			target.SecretEnc = existing.SecretEnc
		}
	}
	if target.Type == RemoteTypeWebDAV && target.Password == "" {
		if existing, ok := s.findTarget(ctx, target.ID); ok {
			target.PasswordEnc = existing.PasswordEnc
		}
	}
	storage, err := newRemoteStorage(target, s.box)
	if err != nil {
		return err
	}
	return storage.Test(ctx)
}

func (s *BackupScheduleService) findTarget(ctx context.Context, id string) (BackupTarget, bool) {
	if id == "" {
		return BackupTarget{}, false
	}
	cfg, err := s.LoadConfig(ctx)
	if err != nil {
		return BackupTarget{}, false
	}
	for _, target := range cfg.Targets {
		if target.ID == id {
			return target, true
		}
	}
	return BackupTarget{}, false
}

// validateRemoteName 远端文件名只允许纯文件名（防路径穿越）
func validateRemoteName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		return errors.New("非法的备份文件名")
	}
	if !strings.HasSuffix(strings.ToLower(name), ".zip") {
		return errors.New("非法的备份文件名")
	}
	return nil
}
