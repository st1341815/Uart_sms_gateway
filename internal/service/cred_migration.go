package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// CredMigration 启动时的「密文自愈」。
//
// 场景：JWT Secret 换过（手改 config.yaml + 重启最常见），而库里还有用旧密钥
// 加密的凭据 —— api_keys.secret_enc（AK/SK 的 SK）和 properties.backup_schedule
// 里的 secretEnc / passwordEnc（S3 / WebDAV 凭据）。旧密钥若在 keyring 里，这里
// 就能把它们逐个解开、用当前密钥重新加密写回（明文只在内存里过一下，不落盘不打印）。
//
// 全部处理成功 → 把 keyring 剪到只剩当前密钥（旧密钥不再留在磁盘上）。
// 有任何一条解不开（旧密钥已彻底丢失）→ 保留 keyring 原样，并在日志里点名，
// 不阻断启动（与改造前行为一致，只是出错的位置从「用户触发备份时」提前到了启动日志）。
type CredMigration struct {
	logger   *zap.Logger
	db       *gorm.DB
	property *PropertyService
	apiKeys  *APIKeyService
	box      *SecretBox
	keyring  *Keyring
}

// NewCredMigration 组装启动迁移器
func NewCredMigration(logger *zap.Logger, db *gorm.DB, property *PropertyService,
	apiKeys *APIKeyService, box *SecretBox, keyring *Keyring) *CredMigration {
	return &CredMigration{
		logger:   logger,
		db:       db,
		property: property,
		apiKeys:  apiKeys,
		box:      box,
		keyring:  keyring,
	}
}

// Run 执行自愈迁移。返回 error 只表示「迁移流程本身出了问题」；
// 个别密文解不开记为 failed（日志里点名），不返回 error。
func (m *CredMigration) Run(ctx context.Context) error {
	if m.keyring == nil || len(m.keyring.History()) == 0 {
		return nil // 没有历史密钥：没什么可迁移的
	}

	migrated, failed := 0, 0

	// ---- 1) api_keys.secret_enc ----
	var keys []models.APIKey
	if err := m.db.WithContext(ctx).Find(&keys).Error; err != nil {
		return fmt.Errorf("读取 api_keys 失败: %w", err)
	}
	for _, k := range keys {
		if strings.TrimSpace(k.SecretEnc) == "" {
			continue
		}
		if _, err := m.apiKeys.decryptSecretWithCurrent(k.SecretEnc); err == nil {
			continue // 已经是当前密钥的密文
		}
		plain, err := m.apiKeys.decryptSecret(k.SecretEnc)
		if err != nil {
			failed++
			m.logger.Error("API Key 的 Secret 密文无法用当前/历史密钥解开，需要重置该 Key 的 Secret",
				zap.String("id", k.ID), zap.String("name", k.Name),
				zap.String("access_key", k.AccessKey), zap.Error(err))
			continue
		}
		enc, err := m.apiKeys.encryptSecret(plain)
		if err != nil {
			failed++
			m.logger.Error("API Key 的 Secret 重加密失败", zap.String("access_key", k.AccessKey), zap.Error(err))
			continue
		}
		if err := m.db.WithContext(ctx).Model(&models.APIKey{}).Where("id = ?", k.ID).
			Updates(map[string]interface{}{
				"secret_enc": enc,
				"updated_at": time.Now().UnixMilli(),
			}).Error; err != nil {
			failed++
			m.logger.Error("API Key 的 Secret 重加密后写库失败", zap.String("access_key", k.AccessKey), zap.Error(err))
			continue
		}
		migrated++
		m.logger.Info("API Key 的 Secret 已用当前 JWT Secret 重新加密",
			zap.String("name", k.Name), zap.String("access_key", k.AccessKey))
	}

	// ---- 2) properties.backup_schedule 的远端存储凭据 ----
	var cfg BackupScheduleConfig
	prop, propErr := m.property.Get(ctx, PropertyIDBackupSchedule)
	switch {
	case errors.Is(propErr, gorm.ErrRecordNotFound):
		// 从未配置过定时备份：跳过
	case propErr != nil:
		failed++
		m.logger.Error("读取定时备份配置失败，跳过远端凭据的密文迁移", zap.Error(propErr))
	case prop.Value != "" && json.Unmarshal([]byte(prop.Value), &cfg) != nil:
		failed++
		m.logger.Error("定时备份配置 JSON 解析失败，跳过远端凭据的密文迁移")
	default:
		changed := false
		for i := range cfg.Targets {
			t := &cfg.Targets[i]

			// S3 的 SecretKey
			if strings.TrimSpace(t.SecretEnc) != "" {
				newEnc, ok, err := reencryptWithCurrent(t.SecretEnc, m.box)
				if err != nil {
					failed++
					m.logger.Error("备份目标的 SecretKey 密文无法用当前/历史密钥解开，需要重新填写该目标的密钥",
						zap.String("target", t.Name), zap.String("target_id", t.ID), zap.Error(err))
				} else if ok {
					t.SecretEnc = newEnc
					changed = true
					migrated++
					m.logger.Info("备份目标的 SecretKey 已用当前 JWT Secret 重新加密",
						zap.String("target", t.Name), zap.String("target_id", t.ID))
				}
			}

			// WebDAV 的密码
			if strings.TrimSpace(t.PasswordEnc) != "" {
				newEnc, ok, err := reencryptWithCurrent(t.PasswordEnc, m.box)
				if err != nil {
					failed++
					m.logger.Error("备份目标的 WebDAV 密码密文无法用当前/历史密钥解开，需要重新填写该目标的密码",
						zap.String("target", t.Name), zap.String("target_id", t.ID), zap.Error(err))
				} else if ok {
					t.PasswordEnc = newEnc
					changed = true
					migrated++
					m.logger.Info("备份目标的 WebDAV 密码已用当前 JWT Secret 重新加密",
						zap.String("target", t.Name), zap.String("target_id", t.ID))
				}
			}
		}
		if changed {
			if err := m.property.Set(ctx, PropertyIDBackupSchedule, "定时备份配置", &cfg); err != nil {
				failed++
				m.logger.Error("定时备份配置写库失败，远端凭据重加密未生效", zap.Error(err))
			}
		}
	}

	if failed == 0 {
		if err := m.keyring.RetainOnlyCurrent(); err != nil {
			m.logger.Warn("历史密钥剪枝写盘失败（不影响功能）", zap.Error(err))
		}
		m.logger.Info("凭据密文自愈完成：历史密钥已剪除，仅保留当前 JWT Secret",
			zap.Int("migrated", migrated))
	} else {
		m.logger.Warn("凭据密文自愈未完全成功：保留历史密钥待下次启动重试",
			zap.Int("migrated", migrated), zap.Int("failed", failed))
	}
	return nil
}

// reencryptWithCurrent 检查一个密文：
//   - 当前密钥能解 → ok=false, err=nil（无需改动）
//   - 历史密钥能解 → 用当前密钥重新加密，ok=true
//   - 谁都解不开 → ok=false, err != nil
func reencryptWithCurrent(enc string, box *SecretBox) (string, bool, error) {
	if _, err := box.DecryptWithCurrent(enc); err == nil {
		return "", false, nil
	}
	plain, err := box.Decrypt(enc)
	if err != nil {
		return "", false, err
	}
	newEnc, err := box.Encrypt(plain)
	if err != nil {
		return "", false, fmt.Errorf("重新加密失败: %w", err)
	}
	return newEnc, true, nil
}
