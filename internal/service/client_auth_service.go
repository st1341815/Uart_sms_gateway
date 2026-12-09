package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"go.uber.org/zap"
)

const (
	// ClientSignatureTTL 客户端签名时间窗。与开放接口保持一致（5 分钟）。
	ClientSignatureTTL = 5 * time.Minute

	// clientNonceTTL nonce 缓存时长，必须 >= ClientSignatureTTL，
	// 否则窗口边缘的请求能在缓存过期后被重放。
	clientNonceTTL = 10 * time.Minute
)

// ClientAuthService 安卓客户端的签名校验（ECDSA P-256）。
//
// 与开放接口的 AK/SK（HMAC）是两套体系，刻意不合并：
//   - AK/SK 的 secret 必须存在于服务端（要能算 HMAC），泄漏即冒充；
//   - 客户端的私钥留在 Android Keystore，服务端只有公钥，库被拖走也冒充不了。
//
// 代价是客户端不能离线自证身份，必须每次请求带签名 —— 对手机端无所谓。
type ClientAuthService struct {
	logger *zap.Logger
	repo   *repo.ClientDeviceRepo
	nonces *NonceCache
}

func NewClientAuthService(logger *zap.Logger, r *repo.ClientDeviceRepo) *ClientAuthService {
	return &ClientAuthService{
		logger: logger,
		repo:   r,
		nonces: NewNonceCache(clientNonceTTL),
	}
}

// VerifyInput 一次待校验请求的全部素材。
type VerifyInput struct {
	DeviceID    string // X-Device-Id
	Timestamp   string // X-Timestamp，毫秒时间戳
	Nonce       string // X-Nonce
	Signature   string // X-Signature，ECDSA(ASN.1 DER) 的 base64
	Method      string
	Path        string // 原始路径，不含 query
	SortedQuery string // a=1&b=2，按 key 升序
	BodySHA256  string // body 的 sha256 十六进制；无 body 时为空串的 sha256
	ClientIP    string
}

// BuildClientStringToSign 拼出待签名串（换行分隔，7 段）：
//
//	METHOD
//	PATH
//	SORTED_QUERY
//	BODY_SHA256
//	TIMESTAMP
//	NONCE
//	DEVICE_ID
//
// DEVICE_ID 必须进签名串：否则把一个合法请求的 X-Device-Id 换成另一台设备，
// 签名本身仍然「格式正确」，服务端会拿错误的公钥去校验——虽然验不过，
// 但只有进了签名串，才能保证「身份与签名强绑定」而不是「靠运气」。
func BuildClientStringToSign(method, path, sortedQuery, bodySHA256, timestamp, nonce, deviceID string) string {
	return strings.Join([]string{
		strings.ToUpper(method),
		path,
		sortedQuery,
		bodySHA256,
		timestamp,
		nonce,
		deviceID,
	}, "\n")
}

// ParseClientPublicKey 解析客户端上传的公钥（X.509 SubjectPublicKeyInfo PEM）。
//
// 只接受 ECDSA + P-256：
//   - RSA 在 Android Keystore 里能生成，但只支持签名不支持加解密，
//     且密钥生成慢得多、签名长度也大；
//   - P-256 是 Keystore/StrongBox 硬件支持最普遍、签名最短的选择。
//
// 曲线也必须是 P-256，否则签名校验会静默走软件实现，失去硬件保护的意义。
func ParseClientPublicKey(pemText string) (*ecdsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(pemText)))
	if block == nil {
		return nil, errDeviceKey("公钥不是合法的 PEM 格式")
	}
	if block.Type != "PUBLIC KEY" {
		return nil, errDeviceKey("公钥 PEM 类型必须是 PUBLIC KEY（当前 " + block.Type + "）")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, errDeviceKey("解析公钥失败: " + err.Error())
	}
	pub, ok := key.(*ecdsa.PublicKey)
	if !ok {
		return nil, errDeviceKey("公钥必须是 ECDSA")
	}
	if pub.Curve != elliptic.P256() {
		return nil, errDeviceKey("公钥曲线必须是 P-256")
	}
	return pub, nil
}

// Verify 校验一次客户端请求，通过则返回设备。
//
// 每个失败分支都返回带业务码的 401/500，而不是统一「认证失败」：
// 安卓端在真机上调试时，分不清「签名算错」和「设备被吊销」会浪费整晚，
// 而这些码本身不泄漏任何秘密（deviceID 是调用方自己发上来的）。
func (s *ClientAuthService) Verify(ctx context.Context, in VerifyInput) (*models.ClientDevice, error) {
	deviceID := strings.TrimSpace(in.DeviceID)
	if deviceID == "" || in.Signature == "" || in.Timestamp == "" || in.Nonce == "" {
		return nil, clientAuthErr("MISSING_AUTH",
			"缺少认证头（X-Device-Id / X-Timestamp / X-Nonce / X-Signature）")
	}

	// 1. 时间窗：挡住「录下整个请求过几天重放」
	ts, err := strconv.ParseInt(strings.TrimSpace(in.Timestamp), 10, 64)
	if err != nil {
		return nil, clientAuthErr("TIMESTAMP_INVALID", "X-Timestamp 必须是毫秒时间戳")
	}
	now := time.Now()
	skew := now.Sub(time.UnixMilli(ts))
	if skew < 0 {
		skew = -skew
	}
	if skew > ClientSignatureTTL {
		return nil, clientAuthErr("CLOCK_SKEW",
			"请求时间与服务器偏差超过 "+ClientSignatureTTL.String()+"，请校准手机时间")
	}

	// 2. 设备与状态
	dev, err := s.repo.FindByID(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	if dev == nil {
		return nil, clientAuthErr("DEVICE_UNKNOWN", "设备未注册，请先用注册码完成注册")
	}
	if dev.Status != models.ClientDeviceStatusActive {
		return nil, clientAuthErr("DEVICE_REVOKED", "设备已被吊销，请重新注册")
	}

	// 3. 公钥可用性（库里的数据坏了 = 服务端问题，用 500 区分开）
	pub, err := ParseClientPublicKey(dev.PublicKey)
	if err != nil {
		s.logger.Error("设备公钥不可用",
			zap.String("device_id", dev.ID), zap.Error(err))
		return nil, NewAPIError(http.StatusInternalServerError, "DEVICE_KEY_INVALID",
			"设备公钥不可用，请重新注册")
	}

	// 4. 验签
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.Signature))
	if err != nil {
		return nil, clientAuthErr("BAD_SIGNATURE", "X-Signature 必须是 base64 编码的 DER 签名")
	}
	sts := BuildClientStringToSign(in.Method, in.Path, in.SortedQuery,
		in.BodySHA256, in.Timestamp, in.Nonce, deviceID)
	digest := sha256.Sum256([]byte(sts))
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		s.logger.Warn("客户端签名校验失败",
			zap.String("device_id", deviceID),
			zap.String("method", in.Method),
			zap.String("path", in.Path),
			zap.String("ip", in.ClientIP))
		return nil, clientAuthErr("BAD_SIGNATURE", "签名校验失败")
	}

	// 5. 防重放。放在验签之后：让未通过认证的请求无法污染 nonce 缓存
	//    （否则任何人拿别人的 deviceID 随便塞 nonce，就能把对方正常的请求判成重放）。
	if !s.nonces.Use(deviceID + "|" + strings.TrimSpace(in.Nonce)) {
		return nil, clientAuthErr("REPLAY", "请求重复（nonce 已使用）")
	}

	s.touch(ctx, dev, in.ClientIP, now.UnixMilli())
	return dev, nil
}

// touch 记录最近活跃时间。纯审计信息，写失败不影响请求。
func (s *ClientAuthService) touch(ctx context.Context, dev *models.ClientDevice, ip string, nowMillis int64) {
	if err := s.repo.TouchLastSeen(ctx, dev.ID, ip, nowMillis); err != nil {
		s.logger.Warn("更新设备活跃时间失败", zap.String("device_id", dev.ID), zap.Error(err))
		return
	}
	dev.LastSeenAt = nowMillis
	if ip != "" {
		dev.LastIP = ip
	}
}

// errDeviceKey / clientAuthErr 只是构造带码的 APIError，方便测试按码断言。
func errDeviceKey(msg string) error {
	return NewAPIError(http.StatusBadRequest, "INVALID_PUBLIC_KEY", msg)
}

func clientAuthErr(code, msg string) error {
	return NewAPIError(http.StatusUnauthorized, code, msg)
}
