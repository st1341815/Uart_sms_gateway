package service

// SecretBox 对称加密小工具：AES-256-GCM，密钥由 JWT Secret 派生。
//
// 为什么单独抽一个：S3 的 SecretKey、WebDAV 的密码要落库保存，
// 不能明文写进 properties 表 —— 那张表会随备份包一起导出，
// 明文等于把对象存储的钥匙塞进备份文件里。
//
// 派生方式与 APIKey 的 SecretEnc 保持一致（SHA-256(固定前缀 + JWT Secret)），
// 好处是同一套密钥生命周期：JWT Secret 变了，AK/SK 与远端存储凭据一起失效，
// 不会出现「一半能解开、一半不能」的怪异状态。
//
// 从 v1.13.0 起支持「当前 + 历史」密钥（见 CredCipher / Keyring）：
// 换过 JWT Secret 后，旧密文仍能在启动迁移里用历史密钥解开、再用当前密钥重写。
type SecretBox struct {
	cipher *CredCipher
}

// NewSecretBox 用 JWT Secret（以及可选的历史 secret）派生密钥。
func NewSecretBox(jwtSecret string, history ...string) (*SecretBox, error) {
	c, err := NewCredCipher(backupSecretPrefix, jwtSecret, history...)
	if err != nil {
		return nil, err
	}
	return &SecretBox{cipher: c}, nil
}

// Encrypt 加密，返回 base64（nonce 前置）
func (b *SecretBox) Encrypt(plain string) (string, error) {
	return b.cipher.Encrypt(plain)
}

// Decrypt 解密（当前密钥优先，其次历史密钥）
func (b *SecretBox) Decrypt(enc string) (string, error) {
	return b.cipher.Decrypt(enc)
}

// DecryptWithCurrent 只用当前密钥解密（迁移时判断「是否已经是当前密钥的密文」）
func (b *SecretBox) DecryptWithCurrent(enc string) (string, error) {
	return b.cipher.DecryptWithCurrent(enc)
}
