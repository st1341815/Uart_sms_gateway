package config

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

// OIDCConfig OIDC认证配置
type OIDCConfig struct {
	Enabled      bool   `json:"Enabled"`      // 是否启用OIDC
	Issuer       string `json:"Issuer"`       // OIDC Provider的Issuer URL
	ClientID     string `json:"ClientID"`     // Client ID
	ClientSecret string `json:"ClientSecret"` // Client Secret
	RedirectURL  string `json:"RedirectURL"`  // 回调URL
}
