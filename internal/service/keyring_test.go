package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestKeyringKeepsCurrentAndHistory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".keyring")
	t.Setenv(keyringFileEnv, path)

	// 第一次启动：只有当前密钥
	k1, err := LoadKeyring(zap.NewNop(), "secret-A")
	if err != nil {
		t.Fatalf("LoadKeyring 失败: %v", err)
	}
	if got := k1.Secrets(); len(got) != 1 || got[0] != "secret-A" {
		t.Fatalf("首次加载应为 [secret-A]，实际 %v", got)
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatalf("keyring 文件没落盘: %v", err)
	} else if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("keyring 权限应为 0600，实际 %o", mode)
	}

	// 改 JWT Secret 后重启：旧密钥应留作历史
	k2, err := LoadKeyring(zap.NewNop(), "secret-B")
	if err != nil {
		t.Fatalf("第二次 LoadKeyring 失败: %v", err)
	}
	got := k2.Secrets()
	if len(got) != 2 || got[0] != "secret-B" || got[1] != "secret-A" {
		t.Fatalf("应为 [secret-B, secret-A]，实际 %v", got)
	}
	if h := k2.History(); len(h) != 1 || h[0] != "secret-A" {
		t.Fatalf("History 应为 [secret-A]，实际 %v", h)
	}

	// 重复加载不产生重复项
	k3, err := LoadKeyring(zap.NewNop(), "secret-B")
	if err != nil {
		t.Fatalf("第三次 LoadKeyring 失败: %v", err)
	}
	if got := k3.Secrets(); len(got) != 2 {
		t.Fatalf("重复加载不应去重失败，实际 %v", got)
	}

	// 剪枝后只剩当前密钥，磁盘上也只剩一条
	if err := k3.RetainOnlyCurrent(); err != nil {
		t.Fatalf("RetainOnlyCurrent 失败: %v", err)
	}
	if got := k3.Secrets(); len(got) != 1 || got[0] != "secret-B" {
		t.Fatalf("剪枝后应为 [secret-B]，实际 %v", got)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回 keyring 失败: %v", err)
	}
	var f keyringFile
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("keyring 文件 JSON 解析失败: %v", err)
	}
	if len(f.Secrets) != 1 || f.Secrets[0] != "secret-B" || strings.Contains(string(b), "secret-A") {
		t.Fatalf("磁盘上不应残留旧密钥: %s", string(b))
	}
}

func TestCredCipherDecryptsWithHistory(t *testing.T) {
	// 用旧密钥加密（模拟改造前的密文）
	oldCipher, err := NewCredCipher(apiKeySecretPrefix, "secret-old")
	if err != nil {
		t.Fatalf("初始化旧加密器失败: %v", err)
	}
	enc, err := oldCipher.Encrypt("sk_plain")
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}

	// 换成新密钥 + 历史 = 旧密钥
	newCipher, err := NewCredCipher(apiKeySecretPrefix, "secret-new", "secret-old")
	if err != nil {
		t.Fatalf("初始化新加密器失败: %v", err)
	}
	if _, err := newCipher.DecryptWithCurrent(enc); err == nil {
		t.Fatal("旧密钥的密文不应能被当前密钥解开")
	}
	plain, err := newCipher.Decrypt(enc)
	if err != nil {
		t.Fatalf("应能用历史密钥解开旧密文: %v", err)
	}
	if plain != "sk_plain" {
		t.Fatalf("明文不对: %q", plain)
	}

	// 重加密后，当前密钥可直接解，旧密钥解不开
	reenc, err := newCipher.Encrypt(plain)
	if err != nil {
		t.Fatalf("重加密失败: %v", err)
	}
	if p2, err := newCipher.DecryptWithCurrent(reenc); err != nil || p2 != "sk_plain" {
		t.Fatalf("重加密后的密文当前密钥应能解开: p=%q err=%v", p2, err)
	}
	if _, err := oldCipher.Decrypt(reenc); err == nil {
		t.Fatal("当前密钥的密文不应能被旧密钥解开")
	}

	// 都不匹配时给出「请重新填写密钥」的文案
	_, err = newCipher.Decrypt("bm90LWEtcmVhbC1jaXBoZXJ0ZXh0")
	if err == nil || !strings.Contains(err.Error(), "重新填写密钥") {
		t.Fatalf("解密失败文案应提示重新填写密钥，实际: %v", err)
	}
}

func TestSecretBoxDecryptsWithHistory(t *testing.T) {
	oldBox, err := NewSecretBox("jwt-old")
	if err != nil {
		t.Fatalf("初始化旧 SecretBox 失败: %v", err)
	}
	enc, err := oldBox.Encrypt("oss-secret-key")
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}

	newBox, err := NewSecretBox("jwt-new", "jwt-old")
	if err != nil {
		t.Fatalf("初始化新 SecretBox 失败: %v", err)
	}
	if _, err := newBox.DecryptWithCurrent(enc); err == nil {
		t.Fatal("旧密文不应被当前密钥解开")
	}
	plain, err := newBox.Decrypt(enc)
	if err != nil {
		t.Fatalf("应能用历史密钥解开: %v", err)
	}
	if plain != "oss-secret-key" {
		t.Fatalf("明文不对: %q", plain)
	}
}

func newCredMigrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&models.Property{}, &models.APIKey{}); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	return db
}

func TestCredMigrationReencryptsAndPrunesKeyring(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(keyringFileEnv, filepath.Join(dir, ".keyring"))

	const oldSecret = "jwt-old-secret"
	const newSecret = "jwt-new-secret"

	db := newCredMigrationDB(t)
	ctx := context.Background()

	// 旧服务（旧密钥）造数据：一条 api_key + 一个带 S3 SecretKey 的备份目标
	oldKeySvc, err := NewAPIKeyService(zap.NewNop(), db, oldSecret)
	if err != nil {
		t.Fatalf("初始化旧 APIKeyService 失败: %v", err)
	}
	key, sk, err := oldKeySvc.CreateAPIKey(ctx, "测试 Key", "sms1", "", 0)
	if err != nil {
		t.Fatalf("创建 Key 失败: %v", err)
	}

	oldBox, err := NewSecretBox(oldSecret)
	if err != nil {
		t.Fatalf("初始化旧 SecretBox 失败: %v", err)
	}
	ossSecretEnc, err := oldBox.Encrypt("oss-secret-key")
	if err != nil {
		t.Fatalf("加密 OSS SecretKey 失败: %v", err)
	}
	cfg := BackupScheduleConfig{
		Enabled: true, Cron: "0 3 * * *", Keep: 30,
		Targets: []BackupTarget{{
			ID: "t1", Name: "oneoss", Type: RemoteTypeS3, Enabled: true,
			Endpoint: "https://oss.example.com", Region: "us-east-1", Bucket: "b",
			AccessKey: "ak", SecretEnc: ossSecretEnc,
		}},
	}
	raw, _ := json.Marshal(cfg)
	if err := db.Create(&models.Property{ID: PropertyIDBackupSchedule, Name: "定时备份配置", Value: string(raw)}).Error; err != nil {
		t.Fatalf("写入备份配置失败: %v", err)
	}

	propertySvc := NewPropertyService(zap.NewNop(), db)
	// 手工把旧密钥塞进 keyring（真实场景：它在上一次启动时被记入过）
	if err := os.WriteFile(filepath.Join(dir, ".keyring"),
		[]byte(`{"secrets":["`+oldSecret+`"]}`), 0o600); err != nil {
		t.Fatalf("准备 keyring 失败: %v", err)
	}
	keyring, err := LoadKeyring(zap.NewNop(), newSecret)
	if err != nil {
		t.Fatalf("LoadKeyring 失败: %v", err)
	}
	if h := keyring.History(); len(h) != 1 || h[0] != oldSecret {
		t.Fatalf("keyring 历史应为旧密钥，实际 %v", h)
	}

	newKeySvc, err := NewAPIKeyService(zap.NewNop(), db, newSecret, keyring.History()...)
	if err != nil {
		t.Fatalf("初始化新 APIKeyService 失败: %v", err)
	}
	newBox, err := NewSecretBox(newSecret, keyring.History()...)
	if err != nil {
		t.Fatalf("初始化新 SecretBox 失败: %v", err)
	}

	m := NewCredMigration(zap.NewNop(), db, propertySvc, newKeySvc, newBox, keyring)
	if err := m.Run(ctx); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}

	// 1) api_keys 密文已可用当前密钥解，明文不变
	var after models.APIKey
	if err := db.First(&after, "id = ?", key.ID).Error; err != nil {
		t.Fatalf("读回 APIKey 失败: %v", err)
	}
	if after.SecretEnc == key.SecretEnc {
		t.Fatal("api_keys.secret_enc 应该被重写")
	}
	currentOnlyKeySvc, err := NewAPIKeyService(zap.NewNop(), db, newSecret) // 不带历史
	if err != nil {
		t.Fatalf("初始化仅当前密钥的 APIKeyService 失败: %v", err)
	}
	plain, err := currentOnlyKeySvc.decryptSecretWithCurrent(after.SecretEnc)
	if err != nil || plain != sk {
		t.Fatalf("重写后的 api_keys 密文应能被当前密钥解开: plain=%q err=%v", plain, err)
	}

	// 2) 备份目标密文已可用当前密钥解，明文不变
	prop, err := propertySvc.Get(ctx, PropertyIDBackupSchedule)
	if err != nil {
		t.Fatalf("读回备份配置失败: %v", err)
	}
	var afterCfg BackupScheduleConfig
	if err := json.Unmarshal([]byte(prop.Value), &afterCfg); err != nil {
		t.Fatalf("解析备份配置失败: %v", err)
	}
	if len(afterCfg.Targets) != 1 || afterCfg.Targets[0].SecretEnc == ossSecretEnc {
		t.Fatal("备份目标 secretEnc 应该被重写")
	}
	ossPlain, err := newBox.DecryptWithCurrent(afterCfg.Targets[0].SecretEnc)
	if err != nil || ossPlain != "oss-secret-key" {
		t.Fatalf("重写后的备份凭据应能被当前密钥解开: plain=%q err=%v", ossPlain, err)
	}

	// 3) keyring 被剪枝：只剩当前密钥
	if got := keyring.Secrets(); len(got) != 1 || got[0] != newSecret {
		t.Fatalf("迁移成功后 keyring 应只剩当前密钥，实际 %v", got)
	}
}

func TestCredMigrationKeepsKeyringWhenDecryptFails(t *testing.T) {
	dir := t.TempDir()
	ringPath := filepath.Join(dir, ".keyring")
	t.Setenv(keyringFileEnv, ringPath)

	const oldSecret = "jwt-old-secret"
	const newSecret = "jwt-new-secret"

	db := newCredMigrationDB(t)
	ctx := context.Background()

	// 一条用「更早的、已经丢失的密钥」加密的密文：当前与历史都解不开
	lostCipher, err := NewCredCipher(apiKeySecretPrefix, "jwt-lost-secret")
	if err != nil {
		t.Fatalf("初始化丢失密钥的加密器失败: %v", err)
	}
	lostEnc, err := lostCipher.Encrypt("sk_lost")
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if err := db.Create(&models.APIKey{
		ID: "k-lost", Name: "解不开的 Key", AccessKey: "ak_lost", SecretEnc: lostEnc, DeviceID: "sms1", Enabled: true,
	}).Error; err != nil {
		t.Fatalf("写入 APIKey 失败: %v", err)
	}

	if err := os.WriteFile(ringPath, []byte(`{"secrets":["`+oldSecret+`"]}`), 0o600); err != nil {
		t.Fatalf("准备 keyring 失败: %v", err)
	}
	keyring, err := LoadKeyring(zap.NewNop(), newSecret)
	if err != nil {
		t.Fatalf("LoadKeyring 失败: %v", err)
	}

	propertySvc := NewPropertyService(zap.NewNop(), db)
	keySvc, err := NewAPIKeyService(zap.NewNop(), db, newSecret, keyring.History()...)
	if err != nil {
		t.Fatalf("初始化 APIKeyService 失败: %v", err)
	}
	box, err := NewSecretBox(newSecret, keyring.History()...)
	if err != nil {
		t.Fatalf("初始化 SecretBox 失败: %v", err)
	}

	if err := NewCredMigration(zap.NewNop(), db, propertySvc, keySvc, box, keyring).Run(ctx); err != nil {
		t.Fatalf("迁移流程不应返回 error: %v", err)
	}

	// 有解不开的密文 → keyring 保留历史密钥，等下次启动继续尝试
	if got := keyring.Secrets(); len(got) != 2 {
		t.Fatalf("解密失败时不应剪枝 keyring，实际 %v", got)
	}
}
