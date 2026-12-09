package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	// ClientFingerprintLength 设备指纹长度。sha256 十六进制固定 64 字符。
	// 卡死长度是为了让客户端的实现错误在注册时就暴露，
	// 而不是等到「两台不同手机算出同一个空指纹」那天才发现。
	ClientFingerprintLength = 64

	// registerAttemptLimit 单 IP 每分钟允许的注册尝试次数。
	// 注册码本身有 96 bit 熵，爆破不现实；限流主要挡无脑扫描和日志洪水。
	registerAttemptLimit  = 10
	registerAttemptWindow = time.Minute
)

// ClientDeviceService 安卓客户端设备的注册与生命周期管理。
//
// 认证不在这里做（见 ClientAuthService）：注册是「凭注册码换身份」，
// 之后所有请求都靠 ECDSA 签名，服务端不再参与任何秘密的分发。
type ClientDeviceService struct {
	logger *zap.Logger
	db     *gorm.DB
	// devices/codes 用全局 db；注册时通过 WithTx 换成事务句柄
	devices  *repo.ClientDeviceRepo
	codes    *repo.RegisterCodeRepo
	attempts *ipAttemptCounter
}

func NewClientDeviceService(
	logger *zap.Logger,
	db *gorm.DB,
	devices *repo.ClientDeviceRepo,
	codes *repo.RegisterCodeRepo,
) *ClientDeviceService {
	return &ClientDeviceService{
		logger:   logger,
		db:       db,
		devices:  devices,
		codes:    codes,
		attempts: newIPAttemptCounter(registerAttemptLimit, registerAttemptWindow),
	}
}

// RegisterRequest 客户端注册入参。
type RegisterRequest struct {
	Code        string `json:"code"`
	Fingerprint string `json:"fingerprint"`
	Model       string `json:"model"`
	OSVersion   string `json:"osVersion"`
	AppVersion  string `json:"appVersion"`
	PublicKey   string `json:"publicKey"`
	ClientIP    string `json:"-"`
}

// RegisterResult 注册结果。
//
// 刻意不返回任何秘密：客户端的私钥从未离开过 Keystore，
// 服务端没有任何「需要下发一次的东西」。
type RegisterResult struct {
	DeviceID string `json:"deviceId"`
	Username string `json:"username"`
	// Reused true 表示「同一指纹重新注册」（重装 App / 恢复出厂），复用了原有行
	Reused bool `json:"reused"`
}

// Register 凭注册码注册一台设备。
//
// 顺序刻意如此：
//  1. 先跑纯校验（指纹格式、公钥可解析）—— 客户端 bug 不该烧掉一次性的码；
//  2. 再在事务里「查码 → 查指纹 → 原子占码 → 写设备」，
//     任一步失败整笔回滚，码回到未使用状态，用户可重试。
func (s *ClientDeviceService) Register(ctx context.Context, req RegisterRequest) (*RegisterResult, error) {
	if !s.attempts.Allow(req.ClientIP) {
		return nil, NewAPIError(http.StatusTooManyRequests, "TOO_MANY_ATTEMPTS",
			"注册尝试过于频繁，请稍后再试")
	}

	code := strings.TrimSpace(req.Code)
	if code == "" {
		return nil, NewAPIError(http.StatusBadRequest, "MISSING_CODE", "注册码不能为空")
	}
	fingerprint := strings.ToLower(strings.TrimSpace(req.Fingerprint))
	if err := ValidateClientFingerprint(fingerprint); err != nil {
		return nil, err
	}
	pubPEM := strings.TrimSpace(req.PublicKey)
	if _, err := ParseClientPublicKey(pubPEM); err != nil {
		return nil, err
	}

	var result *RegisterResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		codes := s.codes.WithTx(tx)
		devices := s.devices.WithTx(tx)
		now := time.Now()

		rc, err := codes.FindByCode(ctx, code)
		if err != nil {
			return err
		}
		if rc == nil {
			return NewAPIError(http.StatusForbidden, "CODE_NOT_FOUND", "注册码无效")
		}
		switch rc.Status(now.UnixMilli()) {
		case models.RegisterCodeStatusUsed:
			return NewAPIError(http.StatusForbidden, "CODE_USED", "注册码已被使用")
		case models.RegisterCodeStatusExpired:
			return NewAPIError(http.StatusForbidden, "CODE_EXPIRED", "注册码已过期，请重新生成")
		}

		existing, err := devices.FindByFingerprint(ctx, fingerprint)
		if err != nil {
			return err
		}

		deviceID := "dev_" + uuid.NewString()
		if existing != nil {
			deviceID = existing.ID
		}

		// 原子占码：并发下两个请求只可能有一个拿到 used_at = 0 的行
		ok, err := codes.Consume(ctx, code, deviceID, now.UnixMilli())
		if err != nil {
			return err
		}
		if !ok {
			return NewAPIError(http.StatusForbidden, "CODE_EXPIRED", "注册码已被使用或已过期")
		}

		dev := &models.ClientDevice{
			ID:          deviceID,
			Fingerprint: fingerprint,
			Model:       trimTo(req.Model, 64),
			OSVersion:   trimTo(req.OSVersion, 32),
			AppVersion:  trimTo(req.AppVersion, 32),
			PublicKey:   pubPEM,
			Username:    rc.Username,
			Status:      models.ClientDeviceStatusActive,
			LastIP:      req.ClientIP,
			LastSeenAt:  now.UnixMilli(),
		}

		if existing != nil {
			// 重装 App（Keystore 里的密钥随卸载一起销毁）→ 只能换公钥重新注册。
			// 复用原行而不是新建：fingerprint 有唯一索引，新建必然冲突；
			// 而且「同一台手机」在审计上应该是一行。
			dev.CreatedAt = existing.CreatedAt
			if err := devices.Save(ctx, dev); err != nil {
				return err
			}
			s.logger.Warn("同一指纹的设备重新注册，已覆盖原有公钥",
				zap.String("device_id", deviceID),
				zap.String("previous_username", existing.Username),
				zap.String("username", rc.Username))
		} else {
			if err := devices.Create(ctx, dev); err != nil {
				return err
			}
		}

		result = &RegisterResult{
			DeviceID: deviceID,
			Username: rc.Username,
			Reused:   existing != nil,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.logger.Info("客户端注册成功",
		zap.String("device_id", result.DeviceID),
		zap.String("username", result.Username),
		zap.String("model", req.Model),
		zap.String("ip", req.ClientIP),
		zap.Bool("reused", result.Reused))
	return result, nil
}

// List 列出全部客户端设备（管理端）。
func (s *ClientDeviceService) List(ctx context.Context) ([]models.ClientDevice, error) {
	return s.devices.List(ctx)
}

// Revoke 吊销设备。验签时 status != active 即拒，可重新用注册码注册。
func (s *ClientDeviceService) Revoke(ctx context.Context, id string) error {
	dev, err := s.devices.FindByID(ctx, id)
	if err != nil {
		return err
	}
	if dev == nil {
		return NewAPIError(http.StatusNotFound, "DEVICE_NOT_FOUND", "设备不存在")
	}
	if dev.Status == models.ClientDeviceStatusRevoked {
		return nil // 幂等
	}
	if err := s.devices.UpdateStatus(ctx, id, models.ClientDeviceStatusRevoked); err != nil {
		return err
	}
	s.logger.Warn("已吊销客户端设备",
		zap.String("device_id", id), zap.String("username", dev.Username))
	return nil
}

// Delete 物理删除设备行（清理测试机用）。
func (s *ClientDeviceService) Delete(ctx context.Context, id string) error {
	res := s.db.WithContext(ctx).Delete(&models.ClientDevice{}, "id = ?", id)
	if res.Error != nil {
		return fmt.Errorf("删除设备失败: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return NewAPIError(http.StatusNotFound, "DEVICE_NOT_FOUND", "设备不存在")
	}
	return nil
}

// ValidateClientFingerprint 校验指纹格式。
func ValidateClientFingerprint(fp string) error {
	if fp == "" {
		return NewAPIError(http.StatusBadRequest, "MISSING_FINGERPRINT", "设备指纹不能为空")
	}
	if len(fp) != ClientFingerprintLength {
		return NewAPIError(http.StatusBadRequest, "INVALID_FINGERPRINT",
			fmt.Sprintf("设备指纹必须是 %d 位 sha256 十六进制", ClientFingerprintLength))
	}
	for _, r := range fp {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return NewAPIError(http.StatusBadRequest, "INVALID_FINGERPRINT",
				"设备指纹必须是 sha256 十六进制（小写）")
		}
	}
	return nil
}

func trimTo(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) > max {
		return s[:max]
	}
	return s
}

// ipAttemptCounter 简单的「每 key 每分钟 N 次」计数器。
//
// 只用于注册入口的粗粒度限流，不追求精确：滑窗用固定窗口近似，
// 边界上最多放过 2 倍流量，对「挡扫描」这个目标完全够用。
type ipAttemptCounter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	entries map[string]*attemptEntry
}

type attemptEntry struct {
	count   int
	resetAt time.Time
}

func newIPAttemptCounter(limit int, window time.Duration) *ipAttemptCounter {
	return &ipAttemptCounter{
		limit:   limit,
		window:  window,
		entries: make(map[string]*attemptEntry),
	}
}

// Allow 记一次尝试，超限返回 false。
func (c *ipAttemptCounter) Allow(key string) bool {
	if key == "" {
		key = "unknown"
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	// 防内存增长：条目过多时顺手清掉已过窗口的
	if len(c.entries) > 4096 {
		for k, e := range c.entries {
			if now.After(e.resetAt) {
				delete(c.entries, k)
			}
		}
	}

	e, ok := c.entries[key]
	if !ok || now.After(e.resetAt) {
		c.entries[key] = &attemptEntry{count: 1, resetAt: now.Add(c.window)}
		return true
	}
	if e.count >= c.limit {
		return false
	}
	e.count++
	return true
}
