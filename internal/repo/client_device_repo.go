package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/go-orz/orz"
	"gorm.io/gorm"
)

// ClientDeviceRepo 已注册安卓设备的持久化。
type ClientDeviceRepo struct {
	orz.Repository[models.ClientDevice, string]
	db *gorm.DB
}

func NewClientDeviceRepo(db *gorm.DB) *ClientDeviceRepo {
	return &ClientDeviceRepo{
		Repository: orz.NewRepository[models.ClientDevice, string](db),
		db:         db,
	}
}

// WithTx 返回绑定到指定事务的副本。
//
// 注册流程要在一笔事务里同时写 register_codes 和 client_devices，
// 而仓储默认持有全局 db —— 直接复用会跑到事务外面去，回滚时注册码已烧掉、
// 设备却没建成。值拷贝是安全的：Repository 与 db 都是无状态句柄。
func (r *ClientDeviceRepo) WithTx(tx *gorm.DB) *ClientDeviceRepo {
	return &ClientDeviceRepo{
		Repository: orz.NewRepository[models.ClientDevice, string](tx),
		db:         tx,
	}
}

// FindByFingerprint 按设备指纹查。唯一索引保证最多一条。
// 没找到时返回 (nil, nil)，与「查询出错」区分开，调用方据此决定走新增还是拒绝。
func (r *ClientDeviceRepo) FindByFingerprint(ctx context.Context, fingerprint string) (*models.ClientDevice, error) {
	var d models.ClientDevice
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
func (r *ClientDeviceRepo) FindByID(ctx context.Context, id string) (*models.ClientDevice, error) {
	var d models.ClientDevice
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
func (r *ClientDeviceRepo) List(ctx context.Context) ([]models.ClientDevice, error) {
	var list []models.ClientDevice
	if err := r.db.WithContext(ctx).Order("created_at DESC").Find(&list).Error; err != nil {
		return nil, fmt.Errorf("列出设备失败: %w", err)
	}
	if list == nil {
		list = []models.ClientDevice{}
	}
	return list, nil
}

// Create 新增设备。指纹冲突会返回错误（唯一索引兜底）。
func (r *ClientDeviceRepo) Create(ctx context.Context, d *models.ClientDevice) error {
	if err := r.db.WithContext(ctx).Create(d).Error; err != nil {
		return fmt.Errorf("创建设备失败: %w", err)
	}
	return nil
}

// Save 全量更新设备（用于「吊销后重新注册」复用同一行）。
func (r *ClientDeviceRepo) Save(ctx context.Context, d *models.ClientDevice) error {
	if err := r.db.WithContext(ctx).Save(d).Error; err != nil {
		return fmt.Errorf("保存设备失败: %w", err)
	}
	return nil
}

// UpdateStatus 只改状态，不碰其他字段。
func (r *ClientDeviceRepo) UpdateStatus(ctx context.Context, id string, status models.ClientDeviceStatus) error {
	res := r.db.WithContext(ctx).Model(&models.ClientDevice{}).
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
func (r *ClientDeviceRepo) TouchLastSeen(ctx context.Context, id, ip string, nowMillis int64) error {
	return r.db.WithContext(ctx).Model(&models.ClientDevice{}).
		Where("id = ?", id).
		Updates(map[string]any{"last_seen_at": nowMillis, "last_ip": ip}).Error
}
