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

// SecretBox 对称加密小工具：AES-256-GCM，密钥由 JWT Secret 派生。
//
// 为什么单独抽一个：S3 的 SecretKey、WebDAV 的密码要落库保存，
// 不能明文写进 properties 表 —— 那张表会随备份包一起导出，
// 明文等于把对象存储的钥匙塞进备份文件里。
//
// 派生方式与 APIKey 的 SecretEnc 保持一致（SHA-256(固定前缀 + JWT Secret)），
// 好处是同一套密钥生命周期：JWT Secret 变了，AK/SK 与远端存储凭据一起失效，
// 不会出现「一半能解开、一半不能」的怪异状态。
type SecretBox struct {
	aead cipher.AEAD
}

// NewSecretBox 用 JWT Secret 派生密钥
func NewSecretBox(jwtSecret string) (*SecretBox, error) {
	if jwtSecret == "" {
		return nil, errors.New("加密密钥不能为空")
	}
	sum := sha256.Sum256([]byte("sms-backup-secret-encryption:" + jwtSecret))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, fmt.Errorf("初始化加密器失败: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("初始化 GCM 失败: %w", err)
	}
	return &SecretBox{aead: aead}, nil
}

// Encrypt 加密，返回 base64（nonce 前置）
func (b *SecretBox) Encrypt(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := b.aead.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(out), nil
}

// Decrypt 解密
func (b *SecretBox) Decrypt(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	ns := b.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("密文长度非法")
	}
	plain, err := b.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		// 换过 JWT Secret（例如从别的机器恢复数据库但没带 .jwt_secret）时会走到这里
		return "", errors.New("凭据解密失败：JWT Secret 可能已更换，请重新填写密钥")
	}
	return string(plain), nil
}
