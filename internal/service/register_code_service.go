package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"go.uber.org/zap"
)

const (
	// RegisterCodeValidity 注册码有效期。
	//
	// 5 分钟的依据：注册码是「管理员当面/当场发给用户，用户马上输进手机」的东西，
	// 不做跨天投递。过期重新生成的成本为零，而有效期越短，被截图外传后滥用的窗口越小。
	RegisterCodeValidity = 5 * time.Minute

	// registerCodeEntropyBytes 12 字节 = 96 bit 熵，配 24 个十六进制字符。
	// 相对「5 分钟 + 一次性」的组合，暴力枚举在这里没有可行路径。
	registerCodeEntropyBytes = 12
)

// RegisterCodeService 生成与撤回设备注册码。
//
// 注册码是整个系统里唯一的「无凭证入口」闸门：
// POST /api/client/v1/register 不需要任何已有凭证，只认这张码。
// 所以它必须一次性、短时效、可撤回。
type RegisterCodeService struct {
	logger *zap.Logger
	repo   *repo.RegisterCodeRepo
}

func NewRegisterCodeService(logger *zap.Logger, r *repo.RegisterCodeRepo) *RegisterCodeService {
	return &RegisterCodeService{logger: logger, repo: r}
}

// Generate 生成一张新注册码，绑定到 username（设备注册后即归属该账号）。
func (s *RegisterCodeService) Generate(ctx context.Context, username, note string) (*models.RegisterCode, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, fmt.Errorf("必须指定注册码归属账号")
	}

	raw := make([]byte, registerCodeEntropyBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("生成注册码失败: %w", err)
	}
	code := "rc_" + hex.EncodeToString(raw)

	now := time.Now()
	rc := models.NewRegisterCode(code, username, strings.TrimSpace(note), now, RegisterCodeValidity)
	if err := s.repo.Create(ctx, rc); err != nil {
		return nil, err
	}

	s.logger.Info("已生成设备注册码",
		zap.String("username", username),
		zap.String("note", rc.Note),
		zap.Time("expires_at", time.UnixMilli(rc.ExpiresAt)))
	return rc, nil
}

// List 列出管理端要展示的注册码。
//
// includeAll=false（默认）只给「仍可用」的那几条：页面上要的是
// 「现在还有哪些码能拿去注册」，不是历史台账。
// includeAll=true 才返回最近 N 条含已用/已过期的，留给排查用。
func (s *RegisterCodeService) List(ctx context.Context, limit int, includeAll bool) ([]models.RegisterCode, error) {
	if includeAll {
		return s.repo.ListRecent(ctx, limit)
	}
	return s.repo.ListUsable(ctx, time.Now().UnixMilli())
}

// Revoke 撤回一张尚未使用的注册码。
//
// 已使用的码不可撤回：它已经是「某台设备由谁授权」的审计记录，
// 要收回设备权限请走设备吊销（ClientDeviceService.Revoke）。
func (s *RegisterCodeService) Revoke(ctx context.Context, code string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return fmt.Errorf("注册码不能为空")
	}
	ok, err := s.repo.DeleteUnused(ctx, code)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("注册码不存在或已被使用，无法撤回")
	}
	s.logger.Info("已撤回设备注册码", zap.String("code", code))
	return nil
}
