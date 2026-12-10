package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// clientTestDBSeq 每个测试一个独立内存库（同名 dsn 会共享，必须递增）
var clientTestDBSeq atomic.Int64

func newClientTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:clienttest_%d?mode=memory&cache=shared&_pragma=busy_timeout(10000)",
		clientTestDBSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	if err := db.AutoMigrate(&models.ClientDevice{}, &models.RegisterCode{}); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	return db
}

// newTestClientStack 组装一套客户端接入服务 + 一个真实 EC P-256 密钥对
func newTestClientStack(t *testing.T) (*ClientDeviceService, *RegisterCodeService, *ecdsa.PrivateKey, string) {
	t.Helper()
	db := newClientTestDB(t)
	logger := zap.NewNop()
	devices := repo.NewClientDeviceRepo(db)
	codes := repo.NewRegisterCodeRepo(db)
	priv, pubPEM := newTestECKey(t)
	return NewClientDeviceService(logger, db, devices, codes),
		NewRegisterCodeService(logger, codes),
		priv, pubPEM
}

func newTestECKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("序列化公钥失败: %v", err)
	}
	return priv, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// fixedFingerprint 生成一个合法的 64 位 sha256 指纹（对 seed 取真实哈希，
// 保证无论 seed 是什么都落在 [0-9a-f] 里）
func fixedFingerprint(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func assertAPICode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误码 %s，实际没有报错", wantCode)
	}
	e, ok := err.(*APIError)
	if !ok {
		t.Fatalf("期望 *APIError，实际 %T: %v", err, err)
	}
	if e.Code != wantCode {
		t.Fatalf("错误码不对：期望 %s，实际 %s（%s）", wantCode, e.Code, e.Message)
	}
}

func TestClientRegister_Success(t *testing.T) {
	ctx := context.Background()
	svc, codes, _, pubPEM := newTestClientStack(t)

	rc, err := codes.Generate(ctx, "alice", "测试机")
	if err != nil {
		t.Fatalf("生成注册码失败: %v", err)
	}

	res, err := svc.Register(ctx, RegisterRequest{
		Code:        rc.Code,
		Fingerprint: fixedFingerprint("a"),
		Model:       "Pixel 7",
		OSVersion:   "14",
		AppVersion:  "1.0.0",
		PublicKey:   pubPEM,
		ClientIP:    "192.168.1.10",
	})
	if err != nil {
		t.Fatalf("注册失败: %v", err)
	}
	if res.Username != "alice" || res.Reused {
		t.Fatalf("注册结果不对: %+v", res)
	}

	dev, err := svc.devices.FindByID(ctx, res.DeviceID)
	if err != nil || dev == nil {
		t.Fatalf("设备未落库: %v", err)
	}
	if dev.Status != models.ClientDeviceStatusActive || dev.Username != "alice" {
		t.Fatalf("设备字段不对: %+v", dev)
	}
	if dev.PublicKey != strings.TrimSpace(pubPEM) {
		t.Fatal("公钥没有按上传内容保存")
	}

	// 注册码必须被标记为已用，且记录是哪台设备用的
	used, err := svc.codes.FindByCode(ctx, rc.Code)
	if err != nil || used == nil {
		t.Fatalf("查注册码失败: %v", err)
	}
	if used.Status(time.Now().UnixMilli()) != models.RegisterCodeStatusUsed {
		t.Fatal("注册码没有被标记为已使用")
	}
	if used.UsedBy != res.DeviceID {
		t.Fatalf("注册码没有记录使用者: %q", used.UsedBy)
	}
}

func TestClientRegister_CodeErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("不存在的码", func(t *testing.T) {
		svc, _, _, pubPEM := newTestClientStack(t)
		_, err := svc.Register(ctx, RegisterRequest{
			Code: "rc_deadbeefdeadbeefdeadbeef", Fingerprint: fixedFingerprint("b"),
			PublicKey: pubPEM, ClientIP: "10.0.0.1",
		})
		assertAPICode(t, err, "CODE_INVALID")
	})

	t.Run("过期的码", func(t *testing.T) {
		svc, codes, _, pubPEM := newTestClientStack(t)
		rc, err := codes.Generate(ctx, "alice", "")
		if err != nil {
			t.Fatalf("生成失败: %v", err)
		}
		// 手工把过期时间推到过去（直接写库，绕过服务层）
		if err := svc.db.WithContext(ctx).Model(&models.RegisterCode{}).
			Where("code = ?", rc.Code).
			Update("expires_at", time.Now().Add(-time.Minute).UnixMilli()).Error; err != nil {
			t.Fatalf("改过期时间失败: %v", err)
		}
		_, err = svc.Register(ctx, RegisterRequest{
			Code: rc.Code, Fingerprint: fixedFingerprint("c"),
			PublicKey: pubPEM, ClientIP: "10.0.0.2",
		})
		assertAPICode(t, err, "CODE_INVALID")
	})

	t.Run("重复使用同一张码", func(t *testing.T) {
		svc, codes, _, pubPEM := newTestClientStack(t)
		rc, err := codes.Generate(ctx, "alice", "")
		if err != nil {
			t.Fatalf("生成失败: %v", err)
		}
		req := RegisterRequest{
			Code: rc.Code, Fingerprint: fixedFingerprint("d"),
			PublicKey: pubPEM, ClientIP: "10.0.0.3",
		}
		if _, err := svc.Register(ctx, req); err != nil {
			t.Fatalf("首次注册失败: %v", err)
		}
		// 换一台「手机」用同一张码
		req.Fingerprint = fixedFingerprint("e")
		_, err = svc.Register(ctx, req)
		assertAPICode(t, err, "CODE_INVALID")
	})
}

func TestClientRegister_BadInputDoesNotBurnCode(t *testing.T) {
	ctx := context.Background()
	svc, codes, _, pubPEM := newTestClientStack(t)

	rc, err := codes.Generate(ctx, "alice", "")
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}

	// 公钥不合法的请求应该 400，且**不能**烧掉注册码——
	// 否则客户端一个 bug 就要重新找管理员要码。
	_, err = svc.Register(ctx, RegisterRequest{
		Code: rc.Code, Fingerprint: fixedFingerprint("f"),
		PublicKey: "-----BEGIN PUBLIC KEY-----\nnot base64\n-----END PUBLIC KEY-----",
		ClientIP:  "10.0.0.4",
	})
	assertAPICode(t, err, "INVALID_PUBLIC_KEY")

	still, err := svc.codes.FindByCode(ctx, rc.Code)
	if err != nil || still == nil {
		t.Fatalf("查注册码失败: %v", err)
	}
	if still.Status(time.Now().UnixMilli()) != models.RegisterCodeStatusUnused {
		t.Fatal("校验失败不该消耗注册码")
	}

	// 换成合法公钥后应该能用同一张码注册成功
	if _, err := svc.Register(ctx, RegisterRequest{
		Code: rc.Code, Fingerprint: fixedFingerprint("f"),
		PublicKey: pubPEM, ClientIP: "10.0.0.4",
	}); err != nil {
		t.Fatalf("修正后注册失败: %v", err)
	}
}

func TestClientRegister_InvalidFingerprint(t *testing.T) {
	ctx := context.Background()
	svc, codes, _, pubPEM := newTestClientStack(t)
	rc, _ := codes.Generate(ctx, "alice", "")

	// 空指纹是「没填」，与「填错了」分开报码，方便客户端区分
	_, err := svc.Register(ctx, RegisterRequest{
		Code: rc.Code, Fingerprint: "", PublicKey: pubPEM, ClientIP: "10.0.0.5",
	})
	assertAPICode(t, err, "MISSING_FINGERPRINT")

	for _, fp := range []string{"abc", fixedFingerprint("g")[:63], "ZZ" + fixedFingerprint("h")[2:]} {
		_, err := svc.Register(ctx, RegisterRequest{
			Code: rc.Code, Fingerprint: fp, PublicKey: pubPEM, ClientIP: "10.0.0.5",
		})
		assertAPICode(t, err, "INVALID_FINGERPRINT")
	}
}

func TestClientRegister_ReinstallReusesRow(t *testing.T) {
	ctx := context.Background()
	svc, codes, _, pubPEM := newTestClientStack(t)

	fp := fixedFingerprint("i")
	rc1, _ := codes.Generate(ctx, "alice", "")
	first, err := svc.Register(ctx, RegisterRequest{
		Code: rc1.Code, Fingerprint: fp, PublicKey: pubPEM, ClientIP: "10.0.0.6",
	})
	if err != nil {
		t.Fatalf("首次注册失败: %v", err)
	}

	// 重装 App：Keystore 密钥随卸载销毁，指纹不变、公钥变了
	rc2, _ := codes.Generate(ctx, "alice", "")
	_, newPubPEM := newTestECKey(t)
	second, err := svc.Register(ctx, RegisterRequest{
		Code: rc2.Code, Fingerprint: fp, PublicKey: newPubPEM, ClientIP: "10.0.0.6",
	})
	if err != nil {
		t.Fatalf("重新注册失败: %v", err)
	}
	if !second.Reused || second.DeviceID != first.DeviceID {
		t.Fatalf("同指纹应复用同一行: first=%+v second=%+v", first, second)
	}

	dev, _ := svc.devices.FindByID(ctx, first.DeviceID)
	if dev.PublicKey != strings.TrimSpace(newPubPEM) {
		t.Fatal("重新注册后公钥没有更新")
	}

	all, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("列表失败: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("重装不该产生第二行，实际 %d 行", len(all))
	}
}

func TestClientRegister_RateLimited(t *testing.T) {
	ctx := context.Background()
	svc, _, _, pubPEM := newTestClientStack(t)

	var lastErr error
	for i := 0; i < registerAttemptLimit+2; i++ {
		_, lastErr = svc.Register(ctx, RegisterRequest{
			Code: "rc_000000000000000000000000", Fingerprint: fixedFingerprint("j"),
			PublicKey: pubPEM, ClientIP: "203.0.113.9",
		})
	}
	assertAPICode(t, lastErr, "TOO_MANY_ATTEMPTS")

	// 换一个 IP 不受影响（限流按来源 IP 分桶）
	_, err := svc.Register(ctx, RegisterRequest{
		Code: "rc_000000000000000000000000", Fingerprint: fixedFingerprint("j"),
		PublicKey: pubPEM, ClientIP: "203.0.113.10",
	})
	assertAPICode(t, err, "CODE_INVALID")
}

func TestClientDevice_RevokeAndDelete(t *testing.T) {
	ctx := context.Background()
	svc, codes, _, pubPEM := newTestClientStack(t)

	rc, _ := codes.Generate(ctx, "alice", "")
	res, err := svc.Register(ctx, RegisterRequest{
		Code: rc.Code, Fingerprint: fixedFingerprint("k"), PublicKey: pubPEM, ClientIP: "10.0.0.7",
	})
	if err != nil {
		t.Fatalf("注册失败: %v", err)
	}

	if err := svc.Revoke(ctx, res.DeviceID); err != nil {
		t.Fatalf("吊销失败: %v", err)
	}
	dev, _ := svc.devices.FindByID(ctx, res.DeviceID)
	if dev.Status != models.ClientDeviceStatusRevoked {
		t.Fatal("状态没有改为 revoked")
	}
	// 幂等：再吊销一次不报错
	if err := svc.Revoke(ctx, res.DeviceID); err != nil {
		t.Fatalf("重复吊销应幂等: %v", err)
	}
	// 不存在的设备 → 404 语义
	assertAPICode(t, svc.Revoke(ctx, "dev_missing"), "DEVICE_NOT_FOUND")

	if err := svc.Delete(ctx, res.DeviceID); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	if dev, _ := svc.devices.FindByID(ctx, res.DeviceID); dev != nil {
		t.Fatal("删除后还能查到")
	}
}

func TestRegisterCode_GenerateAndRevoke(t *testing.T) {
	ctx := context.Background()
	_, codes, _, _ := newTestClientStack(t)

	rc, err := codes.Generate(ctx, "alice", "给测试机")
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	if len(rc.Code) != 3+24 {
		t.Fatalf("注册码长度不对: %q", rc.Code)
	}
	if rc.Status(time.Now().UnixMilli()) != models.RegisterCodeStatusUnused {
		t.Fatal("新生成的码应处于未使用状态")
	}
	// 有效期必须接近 5 分钟（允许几秒误差）
	if d := time.Until(time.UnixMilli(rc.ExpiresAt)); d < 4*time.Minute || d > 6*time.Minute {
		t.Fatalf("有效期异常: %s", d)
	}

	if err := codes.Revoke(ctx, rc.Code); err != nil {
		t.Fatalf("撤回失败: %v", err)
	}
	if got, _ := codes.repo.FindByCode(ctx, rc.Code); got != nil {
		t.Fatal("撤回后还能查到")
	}
	// 再撤回一次应该报错（码已经不在了）
	if err := codes.Revoke(ctx, rc.Code); err == nil {
		t.Fatal("重复撤回应报错")
	}

	if _, err := codes.Generate(ctx, "  ", ""); err == nil {
		t.Fatal("账号为空时应拒绝生成")
	}
}

// TestClientRegister_CodeErrorsIndistinguishable 锁住「注册码失败对外不可区分」。
//
// 三种真实原因（不存在 / 已用 / 过期）必须返回完全相同的 code 和 message，
// 否则就是给攻击者一个判别器：能测出某个码是否存在过。
// 这条约束很容易在后续维护中被「为了提示友好」改回去，所以用测试钉住。
func TestClientRegister_CodeErrorsIndistinguishable(t *testing.T) {
	ctx := context.Background()

	collect := func(t *testing.T, svc *ClientDeviceService, code, fpIP string, pubPEM string) *APIError {
		t.Helper()
		_, err := svc.Register(ctx, RegisterRequest{
			Code: code, Fingerprint: fixedFingerprint(fpIP),
			PublicKey: pubPEM, ClientIP: "10.1.0." + fpIP,
		})
		if err == nil {
			t.Fatalf("期望失败，实际成功")
		}
		return AsAPIError(err)
	}

	// 1) 不存在
	svc1, _, _, pub1 := newTestClientStack(t)
	notFound := collect(t, svc1, "rc_deadbeefdeadbeefdeadbeef", "1", pub1)

	// 2) 过期
	svc2, codes2, _, pub2 := newTestClientStack(t)
	rcExp, err := codes2.Generate(ctx, "alice", "")
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	if err := svc2.db.WithContext(ctx).Model(&models.RegisterCode{}).
		Where("code = ?", rcExp.Code).
		Update("expires_at", time.Now().Add(-time.Minute).UnixMilli()).Error; err != nil {
		t.Fatalf("改过期时间失败: %v", err)
	}
	expired := collect(t, svc2, rcExp.Code, "2", pub2)

	// 3) 已使用
	svc3, codes3, _, pub3 := newTestClientStack(t)
	rcUsed, err := codes3.Generate(ctx, "alice", "")
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	if _, err := svc3.Register(ctx, RegisterRequest{
		Code: rcUsed.Code, Fingerprint: fixedFingerprint("3"), PublicKey: pub3, ClientIP: "10.1.0.3",
	}); err != nil {
		t.Fatalf("首次注册失败: %v", err)
	}
	used := collect(t, svc3, rcUsed.Code, "4", pub3)

	for name, e := range map[string]*APIError{"过期": expired, "已用": used} {
		if e.Code != notFound.Code || e.Message != notFound.Message {
			t.Fatalf("%s 的对外错误与「不存在」不同：got (%s, %q) want (%s, %q)",
				name, e.Code, e.Message, notFound.Code, notFound.Message)
		}
		if e.HTTPStatus != notFound.HTTPStatus {
			t.Fatalf("%s 的 HTTP 状态码不同：got %d want %d", name, e.HTTPStatus, notFound.HTTPStatus)
		}
	}
}
