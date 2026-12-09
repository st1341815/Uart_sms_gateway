package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"go.uber.org/zap"
)

func newClientAuthStack(t *testing.T) (*ClientAuthService, *ClientDeviceService, *RegisterCodeService) {
	t.Helper()
	db := newClientTestDB(t)
	logger := zap.NewNop()
	devRepo := repo.NewClientDeviceRepo(db)
	codeRepo := repo.NewRegisterCodeRepo(db)
	return NewClientAuthService(logger, devRepo),
		NewClientDeviceService(logger, db, devRepo, codeRepo),
		NewRegisterCodeService(logger, codeRepo)
}

// signedInput 构造一次带合法签名的请求素材。
// 测试里唯一的「客户端」实现，签名串规则改动时这里会第一时间炸掉。
func signedInput(
	t *testing.T,
	priv *ecdsa.PrivateKey,
	deviceID, method, path, query string,
	body []byte,
	ts time.Time,
	nonce string,
) VerifyInput {
	t.Helper()
	in := VerifyInput{
		DeviceID:    deviceID,
		Timestamp:   strconv.FormatInt(ts.UnixMilli(), 10),
		Nonce:       nonce,
		Method:      method,
		Path:        path,
		SortedQuery: query,
		BodySHA256:  SHA256Hex(body),
		ClientIP:    "192.0.2.7",
	}
	sts := BuildClientStringToSign(in.Method, in.Path, in.SortedQuery,
		in.BodySHA256, in.Timestamp, in.Nonce, in.DeviceID)
	digest := sha256.Sum256([]byte(sts))
	sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatalf("签名失败: %v", err)
	}
	in.Signature = base64.StdEncoding.EncodeToString(sig)
	return in
}

// registerDevice 走真实注册流程拿一台可用设备
func registerDevice(t *testing.T, svc *ClientDeviceService, codes *RegisterCodeService, fp string) (*models.ClientDevice, *ecdsa.PrivateKey) {
	t.Helper()
	priv, pubPEM := newTestECKey(t)
	rc, err := codes.Generate(context.Background(), "alice", "")
	if err != nil {
		t.Fatalf("生成注册码失败: %v", err)
	}
	res, err := svc.Register(context.Background(), RegisterRequest{
		Code: rc.Code, Fingerprint: fp, PublicKey: pubPEM,
		Model: "Pixel 7", OSVersion: "14", AppVersion: "1.0.0",
		ClientIP: "192.0.2.7",
	})
	if err != nil {
		t.Fatalf("注册失败: %v", err)
	}
	dev, err := svc.devices.FindByID(context.Background(), res.DeviceID)
	if err != nil || dev == nil {
		t.Fatalf("查设备失败: %v", err)
	}
	return dev, priv
}

func TestClientAuth_VerifyOK(t *testing.T) {
	ctx := context.Background()
	auth, svc, codes := newClientAuthStack(t)
	dev, priv := registerDevice(t, svc, codes, fixedFingerprint("m"))

	before := time.Now().UnixMilli()
	got, err := auth.Verify(ctx, signedInput(t, priv, dev.ID, "POST", "/client/v1/messages",
		"a=1&b=2", []byte(`{"to":"10086"}`), time.Now(), "nonce-1"))
	if err != nil {
		t.Fatalf("验签应通过: %v", err)
	}
	if got.ID != dev.ID {
		t.Fatalf("返回的设备不对: %s", got.ID)
	}
	// LastSeenAt 应该被刷新（审计用）
	reloaded, _ := svc.devices.FindByID(ctx, dev.ID)
	if reloaded.LastSeenAt < before {
		t.Fatalf("LastSeenAt 没有更新: %d", reloaded.LastSeenAt)
	}
	if reloaded.LastIP != "192.0.2.7" {
		t.Fatalf("LastIP 没有记录: %q", reloaded.LastIP)
	}
}

func TestClientAuth_TamperedPayloadRejected(t *testing.T) {
	ctx := context.Background()
	auth, svc, codes := newClientAuthStack(t)
	dev, priv := registerDevice(t, svc, codes, fixedFingerprint("n"))

	in := signedInput(t, priv, dev.ID, "POST", "/client/v1/messages", "",
		[]byte(`{"to":"10086"}`), time.Now(), "nonce-2")
	// 改报文不改签名（中间人改短信收件人）
	in.BodySHA256 = SHA256Hex([]byte(`{"to":"13800138000"}`))

	_, err := auth.Verify(ctx, in)
	assertAPICode(t, err, "BAD_SIGNATURE")
}

func TestClientAuth_SwappedDeviceIDRejected(t *testing.T) {
	ctx := context.Background()
	auth, svc, codes := newClientAuthStack(t)
	devA, privA := registerDevice(t, svc, codes, fixedFingerprint("o"))
	devB, _ := registerDevice(t, svc, codes, fixedFingerprint("p"))

	// 用 A 的私钥签，但声称自己是 B
	in := signedInput(t, privA, devA.ID, "GET", "/client/v1/me", "", nil, time.Now(), "nonce-3")
	in.DeviceID = devB.ID
	// 签名串里含 deviceID，改了就必然验不过
	_, err := auth.Verify(ctx, in)
	assertAPICode(t, err, "BAD_SIGNATURE")
}

func TestClientAuth_ClockSkewRejected(t *testing.T) {
	ctx := context.Background()
	auth, svc, codes := newClientAuthStack(t)
	dev, priv := registerDevice(t, svc, codes, fixedFingerprint("q"))

	// 太旧
	old := time.Now().Add(-2 * ClientSignatureTTL)
	_, err := auth.Verify(ctx, signedInput(t, priv, dev.ID, "GET", "/client/v1/me",
		"", nil, old, "nonce-old"))
	assertAPICode(t, err, "CLOCK_SKEW")

	// 超前（手机时间调快了）
	future := time.Now().Add(2 * ClientSignatureTTL)
	_, err = auth.Verify(ctx, signedInput(t, priv, dev.ID, "GET", "/client/v1/me",
		"", nil, future, "nonce-future"))
	assertAPICode(t, err, "CLOCK_SKEW")
}

func TestClientAuth_ReplayRejected(t *testing.T) {
	ctx := context.Background()
	auth, svc, codes := newClientAuthStack(t)
	dev, priv := registerDevice(t, svc, codes, fixedFingerprint("r"))

	now := time.Now()
	in := signedInput(t, priv, dev.ID, "GET", "/client/v1/me", "", nil, now, "nonce-same")
	if _, err := auth.Verify(ctx, in); err != nil {
		t.Fatalf("首次应通过: %v", err)
	}
	// 原封不动重放
	_, err := auth.Verify(ctx, in)
	assertAPICode(t, err, "REPLAY")
}

func TestClientAuth_NonceIsScopedPerDevice(t *testing.T) {
	ctx := context.Background()
	auth, svc, codes := newClientAuthStack(t)
	devA, privA := registerDevice(t, svc, codes, fixedFingerprint("s"))
	devB, privB := registerDevice(t, svc, codes, fixedFingerprint("t"))

	// 两台设备用了同一个 nonce 字符串，不应该互相影响
	// （缓存 key 是 deviceID|nonce，否则任何人可以拿别人的 nonce 制造误判）
	now := time.Now()
	if _, err := auth.Verify(ctx, signedInput(t, privA, devA.ID, "GET", "/client/v1/me", "", nil, now, "shared")); err != nil {
		t.Fatalf("设备 A 应通过: %v", err)
	}
	if _, err := auth.Verify(ctx, signedInput(t, privB, devB.ID, "GET", "/client/v1/me", "", nil, now, "shared")); err != nil {
		t.Fatalf("设备 B 应通过: %v", err)
	}
}

func TestClientAuth_RevokedDeviceRejected(t *testing.T) {
	ctx := context.Background()
	auth, svc, codes := newClientAuthStack(t)
	dev, priv := registerDevice(t, svc, codes, fixedFingerprint("u"))

	if err := svc.Revoke(ctx, dev.ID); err != nil {
		t.Fatalf("吊销失败: %v", err)
	}
	_, err := auth.Verify(ctx, signedInput(t, priv, dev.ID, "GET", "/client/v1/me",
		"", nil, time.Now(), "nonce-revoked"))
	assertAPICode(t, err, "DEVICE_REVOKED")
}

func TestClientAuth_UnknownDeviceAndMissingHeaders(t *testing.T) {
	ctx := context.Background()
	auth, _, _ := newClientAuthStack(t)

	_, err := auth.Verify(ctx, VerifyInput{
		DeviceID: "dev_ghost", Timestamp: strconv.FormatInt(time.Now().UnixMilli(), 10),
		Nonce: "n", Signature: "sig", Method: "GET", Path: "/client/v1/me",
	})
	assertAPICode(t, err, "DEVICE_UNKNOWN")

	_, err = auth.Verify(ctx, VerifyInput{Method: "GET", Path: "/client/v1/me"})
	assertAPICode(t, err, "MISSING_AUTH")

	_, err = auth.Verify(ctx, VerifyInput{
		DeviceID: "dev_x", Timestamp: "not-a-number", Nonce: "n", Signature: "sig",
	})
	assertAPICode(t, err, "TIMESTAMP_INVALID")
}

func TestParseClientPublicKey_RejectsNonP256(t *testing.T) {
	// RSA：能解析，但不是 ECDSA，必须拒
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成 RSA 失败: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	rsaPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	if _, err := ParseClientPublicKey(rsaPEM); err == nil {
		t.Fatal("RSA 公钥应该被拒绝")
	}

	// P-384：是 ECDSA 但不是 P-256，也必须拒
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("生成 P-384 失败: %v", err)
	}
	der384, _ := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	p384PEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der384}))
	if _, err := ParseClientPublicKey(p384PEM); err == nil {
		t.Fatal("P-384 公钥应该被拒绝")
	}

	// 正常 P-256 应通过
	_, okPEM := newTestECKey(t)
	if _, err := ParseClientPublicKey(okPEM); err != nil {
		t.Fatalf("P-256 公钥应通过: %v", err)
	}

	// 私钥 PEM 冒充公钥 → 类型不对
	priv, _ := newTestECKey(t)
	privDER, _ := x509.MarshalECPrivateKey(priv)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: privDER}))
	if _, err := ParseClientPublicKey(privPEM); err == nil {
		t.Fatal("私钥 PEM 应该被拒绝")
	}
}

func TestBuildClientStringToSign_IsStable(t *testing.T) {
	// 这个测试是「协议文档的活版本」：安卓端实现必须与它逐字节一致。
	got := BuildClientStringToSign("post", "/client/v1/messages", "a=1&b=2",
		"deadbeef", "1700000000000", "n-1", "dev_1")
	want := strings.Join([]string{
		"POST", "/client/v1/messages", "a=1&b=2", "deadbeef", "1700000000000", "n-1", "dev_1",
	}, "\n")
	if got != want {
		t.Fatalf("签名串不对：\n got=%q\nwant=%q", got, want)
	}
}
