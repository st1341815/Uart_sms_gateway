package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/go-orz/orz"
	"gorm.io/gorm"
)

// RegisterCodeRepo 一次性注册码的持久化。
//
// 注册码是「零凭证入口」上唯一的闸门，所以消费必须是原子的：
// 同一个码被两个客户端同时提交时，只有一个能拿到设备身份。
type RegisterCodeRepo struct {
	orz.Repository[models.RegisterCode, string]
	db *gorm.DB
}

func NewRegisterCodeRepo(db *gorm.DB) *RegisterCodeRepo {
	return &RegisterCodeRepo{
		Repository: orz.NewRepository[models.RegisterCode, string](db),
		db:         db,
	}
}

// WithTx 返回绑定到指定事务的副本（注册流程里与 client_devices 同事务）。
func (r *RegisterCodeRepo) WithTx(tx *gorm.DB) *RegisterCodeRepo {
	return &RegisterCodeRepo{
		Repository: orz.NewRepository[models.RegisterCode, string](tx),
		db:         tx,
	}
}

// DeleteUnused 删除一个尚未使用的注册码（管理员撤回）。
// 已使用的码不删：它是「哪个设备用哪张码注册」的审计线索。
func (r *RegisterCodeRepo) DeleteUnused(ctx context.Context, code string) (bool, error) {
	res := r.db.WithContext(ctx).
		Where("code = ? AND used_at = 0", code).
		Delete(&models.RegisterCode{})
	if res.Error != nil {
		return false, fmt.Errorf("撤回注册码失败: %w", res.Error)
	}
	return res.RowsAffected > 0, nil
}

// Create 写入一条新注册码。
func (r *RegisterCodeRepo) Create(ctx context.Context, rc *models.RegisterCode) error {
	if err := r.db.WithContext(ctx).Create(rc).Error; err != nil {
		return fmt.Errorf("创建注册码失败: %w", err)
	}
	return nil
}

// FindByCode 按码查。不存在返回 (nil, nil)。
func (r *RegisterCodeRepo) FindByCode(ctx context.Context, code string) (*models.RegisterCode, error) {
	var rc models.RegisterCode
	err := r.db.WithContext(ctx).Where("code = ?", code).First(&rc).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("查询注册码失败: %w", err)
	}
	return &rc, nil
}

// Consume 原子地占用一个注册码，成功返回 true。
//
// 用「带条件的 UPDATE + RowsAffected」而不是「先查后改」：
// 后者在并发下会双花。条件里同时判 used_at = 0 和未过期，
// 过期判断放在 SQL 里，避免客户端和服务端时钟偏差被拿来做文章。
func (r *RegisterCodeRepo) Consume(ctx context.Context, code, deviceID string, nowMillis int64) (bool, error) {
	res := r.db.WithContext(ctx).Model(&models.RegisterCode{}).
		Where("code = ? AND used_at = 0 AND expires_at > ?", code, nowMillis).
		Updates(map[string]any{
			"used_at": nowMillis,
			"used_by": deviceID,
		})
	if res.Error != nil {
		return false, fmt.Errorf("占用注册码失败: %w", res.Error)
	}
	return res.RowsAffected > 0, nil
}

// ListUsable 列出「现在还能用」的注册码：未被使用、且未过期。
//
// 管理端默认只看这个集合。注册码是一次性闸门，用完即废；把已用/已过期的
// 那几十条留在页面上只是噪音——它们没法再撤回，也不能再注册，唯一作用是
// 让人误以为「这里有一堆还能用的码」。历史仍在库里，需要排查时走 ListRecent。
func (r *RegisterCodeRepo) ListUsable(ctx context.Context, nowMs int64) ([]models.RegisterCode, error) {
	var list []models.RegisterCode
	err := r.db.WithContext(ctx).
		Where("used_at = 0 AND expires_at > ?", nowMs).
		Order("created_at DESC").
		Find(&list).Error
	if err != nil {
		return nil, fmt.Errorf("列出可用注册码失败: %w", err)
	}
	if list == nil {
		list = []models.RegisterCode{}
	}
	return list, nil
}

// ListRecent 按创建时间倒序列出最近的注册码，供管理端展示。
func (r *RegisterCodeRepo) ListRecent(ctx context.Context, limit int) ([]models.RegisterCode, error) {
	if limit <= 0 {
		limit = 50
	}
	var list []models.RegisterCode
	if err := r.db.WithContext(ctx).Order("created_at DESC").Limit(limit).Find(&list).Error; err != nil {
		return nil, fmt.Errorf("列出注册码失败: %w", err)
	}
	if list == nil {
		list = []models.RegisterCode{}
	}
	return list, nil
}

// DeleteStale 删除已经没用、也不会再被查的注册码：
// 已使用超过 retainMillis 的，或过期超过 retainMillis 的。
// 定期跑一次即可，纯清理，不影响正确性。
func (r *RegisterCodeRepo) DeleteStale(ctx context.Context, nowMillis, retainMillis int64) (int64, error) {
	cutoff := nowMillis - retainMillis
	res := r.db.WithContext(ctx).
		Where("(used_at > 0 AND used_at < ?) OR (used_at = 0 AND expires_at < ?)", cutoff, cutoff).
		Delete(&models.RegisterCode{})
	if res.Error != nil {
		return 0, fmt.Errorf("清理注册码失败: %w", res.Error)
	}
	return res.RowsAffected, nil
}
