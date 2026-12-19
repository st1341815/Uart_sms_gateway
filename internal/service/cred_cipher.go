package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"

	"fmt"
)

// 两类落库密文的密钥派生前缀（历史沿用，不可更改）。
const (
	// apiKeySecretPrefix 派生 api_keys.secret_enc 的 AES-256 密钥
	apiKeySecretPrefix = "sms-api-secret-encryption:"
	// backupSecretPrefix 派生备份目标凭据（secretEnc / passwordEnc）的 AES-256 密钥
	backupSecretPrefix = "sms-backup-secret-encryption:"
)

// errCredDecrypt 密文在「当前 + 全部历史密钥」下都解不开。
//
// 文案保持不变：前端与历史日志里都按这句提示「请重新填写密钥」。
var errCredDecrypt = errors.New("凭据解密失败：JWT Secret 可能已更换，请重新填写密钥")

// CredCipher 把「前缀 + 一组 JWT Secret」变成可轮流试解的 AES-256-GCM 加解密器。
//
// 密文格式与改造前完全一致（12 字节 nonce || ciphertext，整体 base64），
// 因此历史密文不需要改格式：只要对应 JWT Secret 还在候选列表里就能解开。
//   - 加密永远用「当前」密钥（aeads[0]）；
//   - 解密先试当前密钥，失败再依次试历史密钥（keyring 提供）。
type CredCipher struct {
	prefix string
	aeads  []cipher.AEAD // aeads[0] = 当前密钥
}

// NewCredCipher 用 prefix + current（以及可选的历史 secret）构造加解密器。
// current 必须非空；空串或重复的历史 secret 会被跳过。
func NewCredCipher(prefix, current string, history ...string) (*CredCipher, error) {
	if prefix == "" {
		return nil, errors.New("密钥派生前缀不能为空")
	}
	if current == "" {
		return nil, errors.New("加密密钥不能为空")
	}

	secrets := make([]string, 0, 1+len(history))
	seen := map[string]struct{}{current: {}}
	secrets = append(secrets, current)
	for _, s := range history {
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		secrets = append(secrets, s)
	}

	c := &CredCipher{prefix: prefix, aeads: make([]cipher.AEAD, 0, len(secrets))}
	for _, s := range secrets {
		aead, err := newAESGCM(prefix, s)
		if err != nil {
			return nil, err
		}
		c.aeads = append(c.aeads, aead)
	}
	return c, nil
}

func newAESGCM(prefix, secret string) (cipher.AEAD, error) {
	sum := sha256.Sum256([]byte(prefix + secret))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, fmt.Errorf("初始化加密器失败: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("初始化 GCM 失败: %w", err)
	}
	return aead, nil
}

// Encrypt 用当前密钥加密，返回 base64（nonce 前置）。空串原样返回空串。
func (c *CredCipher) Encrypt(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	return c.encryptWith(c.aeads[0], plain)
}

func (c *CredCipher) encryptWith(aead cipher.AEAD, plain string) (string, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := aead.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(out), nil
}

// Decrypt 依次尝当前密钥与历史密钥。空串原样返回空串。
func (c *CredCipher) Decrypt(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	for _, aead := range c.aeads {
		if plain, ok := openWith(aead, raw); ok {
			return plain, nil
		}
	}
	return "", errCredDecrypt
}

// DecryptWithCurrent 只用当前密钥解（迁移时用来判断「是否已经是当前密钥的密文」）。
func (c *CredCipher) DecryptWithCurrent(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	if plain, ok := openWith(c.aeads[0], raw); ok {
		return plain, nil
	}
	return "", errCredDecrypt
}

// HasHistory 是否配置了历史密钥（没历史就没什么可迁移的）。
func (c *CredCipher) HasHistory() bool { return len(c.aeads) > 1 }

func openWith(aead cipher.AEAD, raw []byte) (string, bool) {
	ns := aead.NonceSize()
	if len(raw) < ns {
		return "", false
	}
	plain, err := aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", false
	}
	return string(plain), true
}
