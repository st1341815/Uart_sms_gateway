package service

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"github.com/go-orz/cache"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	// PropertyIDNotificationChannels 通知渠道配置的固定 ID
	PropertyIDNotificationChannels = "notification_channels"

	// PropertyIDSimStatusNotify SIM 卡上下线通知开关的固定 ID
	PropertyIDSimStatusNotify = "sim_status_notify"
)

type PropertyService struct {
	repo   *repo.PropertyRepo
	logger *zap.Logger
	// 内存缓存，使用 go-orz/cache，永不过期
	cache cache.Cache[string, *models.Property]
}

func NewPropertyService(logger *zap.Logger, db *gorm.DB) *PropertyService {
	return &PropertyService{
		repo:   repo.NewPropertyRepo(db),
		logger: logger,
		cache:  cache.New[string, *models.Property](time.Minute), // 0 表示永不过期
	}
}

// Get 获取属性（返回原始 JSON 字符串）
func (s *PropertyService) Get(ctx context.Context, id string) (*models.Property, error) {
	// 先尝试从缓存读取
	if property, ok := s.cache.Get(id); ok {
		return property, nil
	}

	// 缓存未命中，从数据库读取
	property, err := s.repo.FindById(ctx, id)
	if err != nil {
		return nil, err
	}

	// 更新缓存
	s.cache.Set(id, &property, time.Hour)

	return &property, nil
}

// GetValue 获取属性值并反序列化
func (s *PropertyService) GetValue(ctx context.Context, id string, target interface{}) error {
	// 使用 Get 方法，内部已经支持缓存
	property, err := s.Get(ctx, id)
	if err != nil {
		return err
	}

	if property.Value == "" {
		return nil
	}

	return json.Unmarshal([]byte(property.Value), target)
}

// Set 设置属性（接收对象，自动序列化）
func (s *PropertyService) Set(ctx context.Context, id string, name string, value interface{}) error {
	jsonValue, err := json.Marshal(value)
	if err != nil {
		return err
	}

	property := &models.Property{
		ID:        id,
		Name:      name,
		Value:     string(jsonValue),
		CreatedAt: time.Now().UnixMilli(),
		UpdatedAt: time.Now().UnixMilli(),
	}

	err = s.repo.Save(ctx, property)
	if err != nil {
		return err
	}

	// 清空缓存中的该项，下次读取时会重新从数据库加载
	s.cache.Delete(id)

	return nil
}

func (s *PropertyService) GetNotificationChannelConfigs(ctx context.Context) ([]models.NotificationChannelConfig, error) {
	var allChannels []models.NotificationChannelConfig
	err := s.GetValue(ctx, PropertyIDNotificationChannels, &allChannels)
	if err != nil {
		return nil, fmt.Errorf("获取通知渠道配置失败: %w", err)
	}
	return allChannels, nil
}

// GetSimStatusNotifyEnabled 读取 SIM 上下线通知开关。
//
// 读不到配置时按「开启」处理：这个功能的默认预期是"掉线得让人知道"，
// 配置缺失（老库升级、JSON 损坏）不该把告警静默掉。
func (s *PropertyService) GetSimStatusNotifyEnabled(ctx context.Context) bool {
	var cfg models.SimStatusNotifyConfig
	if err := s.GetValue(ctx, PropertyIDSimStatusNotify, &cfg); err != nil {
		s.logger.Debug("读取 SIM 上下线通知开关失败，按默认开启处理", zap.Error(err))
		return true
	}
	return cfg.Enabled
}

// defaultPropertyConfig 默认配置项定义
type defaultPropertyConfig struct {
	ID    string
	Name  string
	Value interface{}
}

// defaultPropertyConfigs 所有需要初始化的默认配置。
//
// 提为包级变量的原因：InvalidateCache 需要知道「缓存里可能有哪几个 key」——
// go-orz/cache 没有暴露 Clear/keys，只能按 ID 逐个删。放在这里新增配置项时
// 缓存失效逻辑自动覆盖，不会漏。
var defaultPropertyConfigs = []defaultPropertyConfig{
	{
		ID:    PropertyIDNotificationChannels,
		Name:  "通知渠道配置",
		Value: []models.NotificationChannelConfig{},
	},
	{
		ID:    PropertyIDSimStatusNotify,
		Name:  "SIM 上下线通知",
		Value: models.SimStatusNotifyConfig{Enabled: true},
	},
	{
		ID:   PropertyIDBackupSchedule,
		Name: "定时备份配置",
		Value: BackupScheduleConfig{
			Enabled:       false,
			Cron:          "0 3 * * *",
			IncludeConfig: true,
			Keep:          defaultBackupKeep,
			Targets:       []BackupTarget{},
		},
	},
	{
		ID:    PropertyIDBackupRuns,
		Name:  "定时备份执行历史",
		Value: []BackupRunRecord{},
	},
}

// InvalidateCache 清空内存缓存中的全部配置项。
//
// 使用场景：从备份恢复数据库后，进程内的缓存仍是恢复前的旧值，
// 必须清掉，否则「恢复成功但界面还显示旧配置」，会让人以为恢复没生效。
func (s *PropertyService) InvalidateCache() {
	for _, config := range defaultPropertyConfigs {
		s.cache.Delete(config.ID)
	}
	s.logger.Info("配置缓存已清空", zap.Int("count", len(defaultPropertyConfigs)))
}

// InitializeDefaultConfigs 初始化默认配置（如果数据库中不存在）
func (s *PropertyService) InitializeDefaultConfigs(ctx context.Context) error {
	// 遍历并初始化每个配置
	for _, config := range defaultPropertyConfigs {
		if err := s.initializeProperty(ctx, config); err != nil {
			return fmt.Errorf("初始化 %s 失败: %w", config.Name, err)
		}
	}

	s.logger.Info("默认配置初始化完成")
	return nil
}

// initializeProperty 初始化单个配置项
func (s *PropertyService) initializeProperty(ctx context.Context, config defaultPropertyConfig) error {
	// 检查配置是否已存在
	exists, err := s.repo.ExistsById(ctx, config.ID)
	if err != nil {
		return err
	}

	if exists {
		// 配置已存在，无需初始化
		s.logger.Info("配置已存在，跳过初始化", zap.String("name", config.Name))
		return nil
	}

	// 配置不存在，创建默认配置
	if err := s.Set(ctx, config.ID, config.Name, config.Value); err != nil {
		return err
	}
	s.logger.Info("配置默认值已初始化", zap.String("name", config.Name))
	return nil
}
