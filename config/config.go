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

	// ExposeClientOnMainPort 是否在主端口（server.addr）上也挂 /client/v1。
	//
	// 历史行为：挂了，注释写的是「方便内网 curl 调试」。代价是主端口上同时有
	// 管理台 SPA、/api/* 的 JWT 管理接口和全部客户端接口——8081 的隔离就只剩
	// 网络层（只映射 8081）。一旦 8080 也从公网可达，两个入口一套权限。
	//
	// nil（未配置）= true，保持旧部署行为不变；显式 false 才关。
	// 用指针而不是 bool：`false` 与「配置里没写」必须能区分开，否则升级即断站。
	ExposeClientOnMainPort *bool `json:"ExposeClientOnMainPort"`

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
	// AutoDetect 串口自动发现：模组热插拔后 ttyACM/by-path 变了也能自动接回设备。
	// 零值 = 关闭，保证老部署升级后行为完全不变。
	AutoDetect AutoDetectConfig `json:"AutoDetect"`
}

// AutoDetectConfig 串口自动发现配置。
//
// 为什么需要：AirM2M 这类模组一热插拔就换 ttyACM 号，by-path 的 USB 端口号也会
// 因为「插的是哪个物理口」而变。过去只能人手改 config.yaml + 重建容器，
// 期间全部卡哑。开启后按「SIM 身份（IMSI/ICCID）→ udev 序列号 → by-path」
// 三级匹配自动把设备接回去，只碰空闲串口，不打扰在跑的卡。
type AutoDetectConfig struct {
	// Enabled 总开关
	Enabled bool `json:"Enabled"`
	// Probe 是否允许打开串口读 IMSI/ICCID。
	//
	// 关闭时退化为「只按 by-path 兜底」：不打开任何串口，但认不出换到其它
	// 物理口的卡。不写 = 开启。
	Probe *bool `json:"Probe"`
	// ScanIntervalSeconds 巡检间隔（秒），不写用内置默认（空闲 8s / 有待认领 3s）
	ScanIntervalSeconds int `json:"ScanIntervalSeconds"`
}

// DeviceConfig 单设备配置
type DeviceConfig struct {
	ID          string `json:"ID"`           // 设备唯一标识，如 "sms1", "sms2"
	Name        string `json:"Name"`         // 设备名称，如 "英国漫游卡", "联通151"
	Port        string `json:"Port"`         // 串口路径，如 "/dev/ttyACM2"
	Description string `json:"Description"`  // 可选描述
	Enabled     bool   `json:"Enabled"`      // 是否启用

	// 以下三项用于「串口自动发现」，全部可选。
	//
	// 填了 IMSI/ICCID 之后，这台设备从此与 USB 口、ttyACM 编号解耦：
	// 无论插到哪个口、编号变成多少，程序按 SIM 身份把设备接回去。
	// 没填则退化为「记住上次跑通的 by-path」，同一物理口重插仍能自动恢复。
	IMSI      string `json:"IMSI"`      // SIM 卡 IMSI（15 位，移动网络里的身份证）
	ICCID     string `json:"ICCID"`     // SIM 卡 ICCID（20 位，印在卡面上的串号）
	USBSerial string `json:"USBSerial"` // 模组 udev 序列号（AirM2M 出厂全是 000000000001，填了也认不出）
	// AutoDetect 该设备是否参与自动发现；不写 = 跟随全局开关
	AutoDetect *bool `json:"AutoDetect"`
}

// OIDCConfig OIDC认证配置
type OIDCConfig struct {
	Enabled      bool   `json:"Enabled"`      // 是否启用OIDC
	Issuer       string `json:"Issuer"`       // OIDC Provider的Issuer URL
	ClientID     string `json:"ClientID"`     // Client ID
	ClientSecret string `json:"ClientSecret"` // Client Secret
	RedirectURL  string `json:"RedirectURL"`  // 回调URL
}
