package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/go-orz/orz"
	"gorm.io/gorm"
)

// DeviceRepo 已注册安卓设备的持久化。
type DeviceRepo struct {
	orz.Repository[models.Device, string]
	db *gorm.DB
}

func NewDeviceRepo(db *gorm.DB) *DeviceRepo {
	return &DeviceRepo{
		Repository: orz.NewRepository[models.Device, string](db),
		db:         db,
	}
}

// FindByFingerprint 按设备指纹查。唯一索引保证最多一条。
// 没找到时返回 (nil, nil)，与「查询出错」区分开，调用方据此决定走新增还是拒绝。
func (r *DeviceRepo) FindByFingerprint(ctx context.Context, fingerprint string) (*models.Device, error) {
	var d models.Device
	err := r.db.WithContext(ctx).Where("fingerprint = ?", fingerprint).First(&d).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("按指纹查询设备失败: %w", err)
	}
	return &d, nil
}

// FindByID 按设备 ID 查。不存在返回 (nil, nil)。
func (r *DeviceRepo) FindByID(ctx context.Context, id string) (*models.Device, error) {
	var d models.Device
	err := r.db.WithContext(ctx).Where("id = ?", id).First(&d).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("查询设备失败: %w", err)
	}
	return &d, nil
}

// List 列出全部设备，最近注册的在前。
func (r *DeviceRepo) List(ctx context.Context) ([]models.Device, error) {
	var list []models.Device
	if err := r.db.WithContext(ctx).Order("created_at DESC").Find(&list).Error; err != nil {
		return nil, fmt.Errorf("列出设备失败: %w", err)
	}
	if list == nil {
		list = []models.Device{}
	}
	return list, nil
}

// Create 新增设备。指纹冲突会返回错误（唯一索引兜底）。
func (r *DeviceRepo) Create(ctx context.Context, d *models.Device) error {
	if err := r.db.WithContext(ctx).Create(d).Error; err != nil {
		return fmt.Errorf("创建设备失败: %w", err)
	}
	return nil
}

// Save 全量更新设备（用于「吊销后重新注册」复用同一行）。
func (r *DeviceRepo) Save(ctx context.Context, d *models.Device) error {
	if err := r.db.WithContext(ctx).Save(d).Error; err != nil {
		return fmt.Errorf("保存设备失败: %w", err)
	}
	return nil
}

// UpdateStatus 只改状态，不碰其他字段。
func (r *DeviceRepo) UpdateStatus(ctx context.Context, id string, status models.DeviceStatus) error {
	res := r.db.WithContext(ctx).Model(&models.Device{}).
		Where("id = ?", id).
		Updates(map[string]any{"status": status})
	if res.Error != nil {
		return fmt.Errorf("更新设备状态失败: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("设备不存在: %s", id)
	}
	return nil
}

// TouchLastSeen 记录最近一次验签通过的时间与来源 IP。
// 失败不影响业务（这是审计信息，不该拖慢请求），调用方只记日志。
func (r *DeviceRepo) TouchLastSeen(ctx context.Context, id, ip string, nowMillis int64) error {
	return r.db.WithContext(ctx).Model(&models.Device{}).
		Where("id = ?", id).
		Updates(map[string]any{"last_seen_at": nowMillis, "last_ip": ip}).Error
}
