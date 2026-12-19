package service

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.uber.org/zap"
)

// 默认 keyring 位置（容器内 ./data 是持久卷，和 .jwt_secret 同目录）。
const defaultKeyringFile = "./data/.keyring"

// 环境变量可覆盖 keyring 文件位置（与 JWT_SECRET_FILE 同风格）。
const keyringFileEnv = "SMS_KEYRING_FILE"

// keyringFile 落盘格式。
type keyringFile struct {
	Secrets []string `json:"secrets"` // 最新在前；secrets[0] 恒为当前 JWT Secret
}

// Keyring 记录「当前 + 历史」JWT Secret，用来解开用旧密钥加密的落库密文。
//
// 为什么需要：JWT Secret 同时是 AK/SK（api_keys.secret_enc）与备份凭据
// （backup_schedule 里的 secretEnc / passwordEnc）的 AES-GCM 派生源。
// 只要换过 JWT Secret（手改 config.yaml + 重启是最常见的姿势），
// 旧密文就再也解不开，只能让用户逐条重填。
//
// 有了 keyring：
//   - 每次启动把当前 JWT Secret 记进去（[0] 永远是当前，其后是历史）；
//   - 旧 secret 能解开的密文 → 启动自愈时用当前 secret 重写（见 CredMigration）；
//   - 全部重写成功后剪成只剩当前 secret（旧密钥不再留在磁盘上）。
//
// 文件权限 0600；它和 .jwt_secret 同级敏感，丢了不影响当前密钥加密的密文。
type Keyring struct {
	logger *zap.Logger
	path   string

	mu      sync.Mutex
	secrets []string // secrets[0] = 当前
}

// KeyringPath 返回 keyring 文件路径
func KeyringPath() string {
	if p := strings.TrimSpace(os.Getenv(keyringFileEnv)); p != "" {
		return p
	}
	return defaultKeyringFile
}

// LoadKeyring 读取 keyring 并把 current 放到首位（去重后落盘）。
//
// 文件不存在 → 用 current 新建；文件损坏 → 告警后以 current 重建（不阻断启动）。
func LoadKeyring(logger *zap.Logger, current string) (*Keyring, error) {
	current = strings.TrimSpace(current)
	if current == "" {
		return nil, fmt.Errorf("当前 JWT Secret 不能为空")
	}
	if logger == nil {
		logger = zap.NewNop()
	}

	path := KeyringPath()
	k := &Keyring{logger: logger, path: path}

	var f keyringFile
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &f); err != nil {
			logger.Warn("keyring 文件解析失败，将以当前 JWT Secret 重建", zap.String("path", path), zap.Error(err))
			f.Secrets = nil
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("读取 keyring 文件失败 %s: %w", path, err)
	}

	merged := make([]string, 0, len(f.Secrets)+1)
	seen := map[string]struct{}{current: {}}
	merged = append(merged, current)
	for _, s := range f.Secrets {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		merged = append(merged, s)
	}

	k.secrets = merged
	if err := k.persist(); err != nil {
		return nil, err
	}
	if len(merged) > 1 {
		logger.Warn("检测到历史 JWT Secret（keyring 有多个密钥），启动后会把旧密钥加密的凭据自动重加密为当前密钥",
			zap.Int("history_count", len(merged)-1), zap.String("path", path))
	}
	return k, nil
}

// Current 当前（最新）JWT Secret
func (k *Keyring) Current() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.secrets) == 0 {
		return ""
	}
	return k.secrets[0]
}

// Secrets 返回拷贝：[0] 当前，[1:] 历史。
func (k *Keyring) Secrets() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]string, len(k.secrets))
	copy(out, k.secrets)
	return out
}

// History 只返回历史密钥（不含当前），直接可传给 NewAPIKeyService / NewSecretBox 的可变参数。
func (k *Keyring) History() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.secrets) <= 1 {
		return nil
	}
	out := make([]string, len(k.secrets)-1)
	copy(out, k.secrets[1:])
	return out
}

// RetainOnlyCurrent 剪枝：只保留当前密钥（自愈迁移全部成功后调用）。
func (k *Keyring) RetainOnlyCurrent() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.secrets) <= 1 {
		return nil
	}
	cur := k.secrets[0]
	k.secrets = []string{cur}
	return k.persist()
}

// persist 落盘（0600）。调用方需持锁（init 阶段单线程除外）。
func (k *Keyring) persist() error {
	body, err := json.MarshalIndent(keyringFile{Secrets: k.secrets}, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化 keyring 失败: %w", err)
	}
	body = append(body, '\n')

	if dir := filepath.Dir(k.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("创建 keyring 目录失败 %s: %w", dir, err)
		}
	}
	if err := os.WriteFile(k.path, body, 0o600); err != nil {
		return fmt.Errorf("写入 keyring 文件失败 %s: %w", k.path, err)
	}
	// WriteFile 对已存在文件不改权限；显式收紧一次
	_ = os.Chmod(k.path, 0o600)
	return nil
}
