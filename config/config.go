package config

import "strings"

type AppConfig struct {
	JWT     JWTConfig         `json:"JWT"`
	Users   map[string]string `json:"Users"`   // 用户名 -> bcrypt加密的密码
	Serial  SerialConfig      `json:"Serial"`  // 串口配置（支持多设备）
	OIDC    *OIDCConfig       `json:"OIDC"`    // OIDC配置（可选）
	OpenAPI OpenAPIConfig     `json:"OpenAPI"` // 开放接口独立端口（可选，留空则不启用）
}

// OpenAPIConfig 开放接口独立端口配置。
//
// 留空 ListenAddr 时行为与旧版本完全一致（只有一个监听端口），
// 升级即可用、不强制改部署。这是有意的安全默认值。
//
// 该端口同时承载两类对外接口：`/openapi/*`（服务端对服务端，AK/SK 签名）
// 和 `/client/v1/*`（安卓客户端，ECDSA 设备签名）。
// 配置键沿用 OpenAPI 不改名——改名会破坏已有部署的 config.yaml。
type OpenAPIConfig struct {
	// ListenAddr 独立端口监听地址，如 "0.0.0.0:18080"；留空不启用
	ListenAddr string `json:"ListenAddr"`
	// TrustedProxy 可信反代的来源 IP（通常是 "127.0.0.1"）。
	// 只有来自该 IP 的连接才允许读 X-Real-IP / X-Forwarded-For；
	// 留空则完全忽略这些头，一律用 TCP 对端地址。
	TrustedProxy string `json:"TrustedProxy"`

	// ExposeClientOnMainPort 是否在主端口（server.addr）上也挂 /client/v1。
	//
	// 历史行为：挂了，注释写的是「方便内网 curl 调试」。代价是主端口上同时有
	// 管理台 SPA、/api/* 的 JWT 管理接口和全部客户端接口——8081 的隔离就只剩
	// 网络层（只映射 8081）。一旦 8080 也从公网可达，两个入口一套权限。
	//
	// nil（未配置）= true，保持旧部署行为不变；显式 false 才关。
	// 用指针而不是 bool：`false` 与「配置里没写」必须能区分开，否则升级即断站。
	ExposeClientOnMainPort *bool `json:"ExposeClientOnMainPort"`

	// TLS 独立端口的传输层配置。
	//
	// 三项全空 = 纯 HTTP（旧行为）。CertFile+KeyFile 齐全 = HTTPS。
	// 再加 ClientCAFile = mTLS：TLS 握手阶段就要客户端证书，
	// 拿不到证书的客户端连协议都握不上，根本走不到 /client/v1 的鉴权层。
	//
	// ⚠️ 客户端证书是「打进 APK 的共享凭据」，不是硬件绑定：能反编译 APK
	// 的人可以把它挖出来。它挡的是扫描器、浏览器、随手 curl 的脚本，
	// 不是有备而来的逆向者。真正的 App 完整性证明需要 Play Integrity，
	// 国内设备没有 GMS，此路不通——这一层做到头就是这里，别再往上加复杂度。
	TLS TLSConfig `json:"TLS"`

	// RequireLogin 业务接口（短信 / 会话 / 发送）是否强制要求「账号登录态」。
	//
	// 两层闸门的默认值刻意分开：
	//   设备签名（ClientAuth）永远强制 —— 没有它，任何抓包者都能冒充客户端；
	//   账号登录（JWT）默认不强制 —— 老版本 App 没有登录页，一上来就 401 会让
	//   已部署的机器直接不能用。App 更新到带登录页的版本后，把它改成 true。
	//
	// 设 true 后，除 /register 与 /login 外，客户端接口都要求
	// Authorization: Bearer <token>；token 无效不会降级放行，而是 401。
	RequireLogin bool `json:"RequireLogin"`
}

// JWTConfig JWT配置
type JWTConfig struct {
	Secret       string `json:"Secret"`
	ExpiresHours int    `json:"ExpiresHours"`
}

// SerialConfig 串口配置（多设备支持）
type SerialConfig struct {
	Devices []DeviceConfig `json:"Devices"` // 多设备列表
	// 保留旧字段兼容性（可选）
	Port string `json:"Port"` // 旧配置：单个串口路径，为空则自动检测
}

// DeviceConfig 单设备配置
type DeviceConfig struct {
	ID          string `json:"ID"`           // 设备唯一标识，如 "sms1", "sms2"
	Name        string `json:"Name"`         // 设备名称，如 "英国漫游卡", "联通151"
	Port        string `json:"Port"`         // 串口路径，如 "/dev/ttyACM2"
	Description string `json:"Description"`  // 可选描述
	Enabled     bool   `json:"Enabled"`      // 是否启用
}

// TLSConfig 独立端口的 TLS / mTLS 配置。
//
// 相对路径按进程工作目录（容器里是 /app）解析，与 config.yaml 里 data/logs
// 的既有写法保持一致——部署时证书放 ./certs/，bind mount 进容器即可。
type TLSConfig struct {
	// CertFile 服务端证书链（PEM，可含中间证书）
	CertFile string `json:"CertFile"`
	// KeyFile 服务端私钥（PEM，PKCS#8 / EC / RSA 均可）
	KeyFile string `json:"KeyFile"`
	// ClientCAFile 客户端证书的签发 CA（PEM）。非空即启用 mTLS：
	// 连接必须出示由该 CA 签发的、未过期的客户端证书。
	ClientCAFile string `json:"ClientCAFile"`
}

// Enabled 是否配置了服务端证书。
func (c TLSConfig) Enabled() bool {
	return strings.TrimSpace(c.CertFile) != "" && strings.TrimSpace(c.KeyFile) != ""
}

// MTLS 是否要求客户端证书。
func (c TLSConfig) MTLS() bool {
	return c.Enabled() && strings.TrimSpace(c.ClientCAFile) != ""
}

// OIDCConfig OIDC认证配置
type OIDCConfig struct {
	Enabled      bool   `json:"Enabled"`      // 是否启用OIDC
	Issuer       string `json:"Issuer"`       // OIDC Provider的Issuer URL
	ClientID     string `json:"ClientID"`     // Client ID
	ClientSecret string `json:"ClientSecret"` // Client Secret
	RedirectURL  string `json:"RedirectURL"`  // 回调URL
}
