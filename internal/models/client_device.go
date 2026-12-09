package models

import "time"

// ClientDeviceStatus 安卓客户端设备的注册状态。
type ClientDeviceStatus string

const (
	// ClientDeviceStatusActive 已注册且可用，签名请求会通过
	ClientDeviceStatusActive ClientDeviceStatus = "active"
	// ClientDeviceStatusRevoked 已吊销：下一次请求即 401，可重新注册（复用同一行）
	ClientDeviceStatusRevoked ClientDeviceStatus = "revoked"
)

// ClientDevice 一台注册过的安卓客户端。
//
// 这是「一机一密」的载体：注册时客户端生成 EC P-256 密钥对（私钥留在
// Android Keystore / StrongBox 里，永不导出），只上传公钥；之后每次请求
// 用私钥签名，服务端用 PublicKey 验签。因此本表的秘密部分不在客户端、
// 也不在本库——库里只有公钥，泄漏它不产生风险。
//
// Fingerprint 只用于「识别是不是同一台设备」和审计，不作为认证依据：
// 它是客户端自报的哈希，可被 root/改机工具伪造。
type ClientDevice struct {
	ID string `gorm:"primaryKey;size:64" json:"id"` // dev_<uuid>
	// Fingerprint sha256("uart-sms-v1|ANDROID_ID|packageName|APK证书SHA256")
	Fingerprint string `gorm:"size:128;uniqueIndex;not null" json:"fingerprint"`

	Model      string `gorm:"size:64" json:"model"`      // Build.MODEL
	OSVersion  string `gorm:"size:32" json:"osVersion"`  // Build.VERSION.RELEASE
	AppVersion string `gorm:"size:32" json:"appVersion"` // 客户端版本号

	// 注意：这里刻意**没有** APIKeyID。
	// 客户端认证只认 ECDSA 设备签名，不再发 AK/SK —— 多一套凭证只会多一个
	// 可被 root 提取的秘密（SK 存在 App 私有目录里），而 Keystore 私钥提不出来。
	// api_keys 表仍然只服务 /openapi 的服务端调用。

	// PublicKey X.509 SubjectPublicKeyInfo（PEM）。客户端公钥，可公开。
	PublicKey string `gorm:"type:text" json:"-"`

	// Username 注册码绑定的账号，登录时用于校验「设备属于该账号」。
	Username string `gorm:"size:64;index" json:"username"`

	Status ClientDeviceStatus `gorm:"size:16;index;not null;default:active" json:"status"`

	CreatedAt  int64  `gorm:"autoCreateTime:milli" json:"createdAt"`
	UpdatedAt  int64  `gorm:"autoUpdateTime:milli" json:"updatedAt"`
	LastSeenAt int64  `json:"lastSeenAt"` // 最近一次验签通过的时间
	LastIP     string `gorm:"size:64" json:"lastIp"`
}

func (ClientDevice) TableName() string { return "client_devices" }

// RegisterCodeStatus 注册码的可用状态（由 UsedAt / ExpiresAt 推导，不落库）。
type RegisterCodeStatus string

const (
	RegisterCodeStatusUnused  RegisterCodeStatus = "unused"
	RegisterCodeStatusUsed    RegisterCodeStatus = "used"
	RegisterCodeStatusExpired RegisterCodeStatus = "expired"
)

// Status 推导当前状态。now 用毫秒时间戳传入，便于测试。
func (rc *RegisterCode) Status(nowMillis int64) RegisterCodeStatus {
	switch {
	case rc.UsedAt > 0:
		return RegisterCodeStatusUsed
	case rc.ExpiresAt > 0 && nowMillis >= rc.ExpiresAt:
		return RegisterCodeStatusExpired
	default:
		return RegisterCodeStatusUnused
	}
}

// RegisterCode 一次性设备注册码。
//
// 由管理员在管理台生成，5 分钟有效、用后即焚。它是整个系统里唯一
// 「无需凭证即可访问」的入口的准入门槛，因此必须短时效 + 一次性。
type RegisterCode struct {
	Code     string `gorm:"primaryKey;size:32" json:"code"`   // 形如 rc_<24hex>
	Username string `gorm:"size:64;not null" json:"username"` // 注册后设备归属该账号
	Note     string `gorm:"size:128" json:"note"`             // 备注：给哪台手机用

	ExpiresAt int64  `gorm:"index" json:"expiresAt"` // 毫秒
	UsedAt    int64  `json:"usedAt"`                 // 0 = 未使用
	UsedBy    string `gorm:"size:64" json:"usedBy"`  // 使用它的 device id
	CreatedAt int64  `gorm:"autoCreateTime:milli" json:"createdAt"`
}

func (RegisterCode) TableName() string { return "register_codes" }

// NewRegisterCode 构造注册码（validity 为有效期）。uid 由调用方传入，便于测试。
func NewRegisterCode(code, username, note string, now time.Time, validity time.Duration) *RegisterCode {
	return &RegisterCode{
		Code:      code,
		Username:  username,
		Note:      note,
		ExpiresAt: now.Add(validity).UnixMilli(),
		CreatedAt: now.UnixMilli(),
	}
}
