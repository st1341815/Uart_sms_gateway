package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/config"
	"go.bug.st/serial"
	"go.uber.org/zap"
)

// 串口自动发现（AutoDetect）
//
// 为什么需要它：AirM2M 模组热插拔后 ttyACM 编号必漂移，by-path 的 USB 端口号
// 也会因为「插的是哪个物理口」而变。过去这件事只能人手做：
//
//	1. 宿主机 ls -l /dev/serial/by-path/ 看新编号
//	2. 改 config.yaml 的 Port
//	3. 如果有新卡，还要改 docker-compose.yml 的 devices（写死 ttyACM 名）并重建容器
//
// 结果是：一次热插拔 = 一次人工介入 + 一次容器重启，期间三张卡全哑。
//
// 本服务把 1~2 步自动化，并且用「SIM 身份」而不是「物理端口」来认领设备：
//   - 每张卡的 IMSI / ICCID 是它真正的身份证（IMSI 前 5 位就带运营商）。
//   - config.yaml 里一旦记下 IMSI/ICCID，设备从此不怕换 USB 口、不怕换 ttyACM 号。
//   - 没记下来时用「上次跑通的 by-path」做兜底（同一物理口重插是稳定的）。
//
// 设计约束（都是踩过的坑）：
//   - 只探测「空闲」的 AT 口（:1.6）。正在被 SerialService 打开的口跳过，
//     否则会把在跑的卡从 13:23 那种「Port has been closed」里再踹一脚。
//   - 探测会往串口发一帧 CMD_START:get_status，和 autoDetectPort 用同一套协议，
//     已经有卡在收短信时不会误抓（只碰没人用的口）。
//   - 认领结果存内存 + properties(device_auto_ports)，不写 config.yaml
//     （容器里它是只读挂载，写不回去）。
const (
	// PropertyIDDeviceAutoPorts 自动认领结果的落库键：map[deviceID]byPath
	PropertyIDDeviceAutoPorts = "device_auto_ports"

	// autoDetectProbeTimeout 单次探测等待首帧的时间
	autoDetectProbeTimeout = 1200 * time.Millisecond
	// autoDetectScanInterval 没有待认领设备时的巡检间隔
	autoDetectScanInterval = 8 * time.Second
	// autoDetectClaimInterval 有设备待认领时的巡检间隔
	autoDetectClaimInterval = 3 * time.Second
	// autoDetectProbeCooldown 同一个口探测失败后的冷却时间（避免反复戳模组）
	autoDetectProbeCooldown = 20 * time.Second
)

// AutoClaim 一次自动认领的结果（供状态接口展示）
type AutoClaim struct {
	DeviceID string `json:"device_id"`
	Port     string `json:"port"`
	USBSerial string `json:"usb_serial,omitempty"`
	IMSI     string `json:"imsi,omitempty"`
	ICCID    string `json:"iccid,omitempty"`
	Operator string `json:"operator,omitempty"`
	Phone    string `json:"phone,omitempty"`
	// Reason 认领依据：imsi | iccid | bypath | ""
	Reason string `json:"reason"`
	// Confirmed 是否已把 IMSI/ICCID 写回配置（= 以后换口也能认出来）
	Confirmed bool   `json:"confirmed"`
	At        time.Time `json:"at"`
}

// AutoDetectState 自动发现的运行状态快照
type AutoDetectState struct {
	Enabled bool `json:"enabled"`
	Probe   bool `json:"probe"`
	// LastScanAt 最近一次巡检时间
	LastScanAt time.Time `json:"last_scan_at,omitempty"`
	// Modules 本次巡检看到的 AT 口（不含中间的 ttyACM 名字，避免误导）
	Modules []AutoDetectModule `json:"modules"`
	Claims  []AutoClaim        `json:"claims"`
	// IdleATPorts 看到但没人用的 AT 口（= 可能插了新卡）
	IdleATPorts []string `json:"idle_at_ports"`
	// Pending 还没找到串口的设备
	Pending []string `json:"pending"`
	// LastError 最近一次致命错误（读不到 by-path 目录等）
	LastError string `json:"last_error,omitempty"`
}

// AutoDetectModule 一次巡检看到的物理模组（按 USB 端口分组）
type AutoDetectModule struct {
	USBPort string `json:"usb_port"`
	// Serial udev 序列号；AirM2M 出厂不写（全是 000000000001），有写就用来认领
	Serial string `json:"serial,omitempty"`
	Vendor string `json:"vendor,omitempty"`
	Model  string `json:"model,omitempty"`
	// ATPort 该模组的 AT 口 by-path
	ATPort string `json:"at_port"`
	// InUse 是否已被某个 SerialService 占用
	InUse bool `json:"in_use"`
	// DeviceID 占用它的设备
	DeviceID string `json:"device_id,omitempty"`
}

// AutoDetectService 串口自动发现与自动认领
type AutoDetectService struct {
	logger *zap.Logger
	cfg    config.AutoDetectConfig

	// byPathDir / serialRoot / sysTTYDir 可覆盖（测试用），默认取容器内路径
	byPathDir  string
	serialRoot string
	sysTTYDir  string

	// probeFn 允许测试替换探测实现；nil 时走真实串口
	probeFn func(port string, timeout time.Duration) (*AutoDetectProbe, error)

	dm *DeviceManager

	mu       sync.RWMutex
	state    AutoDetectState
	claims   map[string]AutoClaim // deviceID -> 认领结果
	cooldown map[string]time.Time // port -> 冷却截止
}

// AutoDetectProbe 一次串口探测拿到的 SIM 身份
type AutoDetectProbe struct {
	IMSI     string
	ICCID    string
	Operator string
	Phone    string
}

// NewAutoDetectService 创建自动发现服务
func NewAutoDetectService(logger *zap.Logger, dm *DeviceManager, cfg config.AutoDetectConfig) *AutoDetectService {
	return &AutoDetectService{
		logger:     logger,
		cfg:        cfg,
		byPathDir:  DefaultByPathDir,
		serialRoot: "/dev/serial/by-id",
		sysTTYDir:  DefaultSysTTYDir,
		dm:         dm,
		claims:     make(map[string]AutoClaim),
		cooldown:   make(map[string]time.Time),
	}
}

// SetProbeFunc 测试注入用
func (s *AutoDetectService) SetProbeFunc(fn func(port string, timeout time.Duration) (*AutoDetectProbe, error)) {
	s.probeFn = fn
}

// State 当前状态快照（深拷贝，避免调用方读到半截）
func (s *AutoDetectService) State() AutoDetectState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.state
	out.Modules = append([]AutoDetectModule(nil), s.state.Modules...)
	out.Claims = append([]AutoClaim(nil), s.state.Claims...)
	out.IdleATPorts = append([]string(nil), s.state.IdleATPorts...)
	out.Pending = append([]string(nil), s.state.Pending...)
	return out
}

// Run 后台循环：启动即刻跑一次，之后按间隔巡检。
func (s *AutoDetectService) Run(ctx context.Context) {
	s.ScanOnce()

	for {
		pending := len(s.State().Pending)
		select {
		case <-ctx.Done():
			return
		case <-time.After(scanInterval(s.cfg, pending > 0)):
			s.ScanOnce()
		}
	}
}

// ScanOnce 执行一次「枚举 → 认领 → 应用」
//
// 幂等：可以随时被状态接口或后台循环调用。
func (s *AutoDetectService) ScanOnce() []AutoClaim {
	modules, err := s.scanModules()

	// 标记占用：谁在用这个 AT 口
	inUse := make(map[string]string) // port -> deviceID
	if s.dm != nil {
		for id, port := range s.dm.claimedPorts() {
			inUse[port] = id
		}
	}
	for i := range modules {
		if id, ok := inUse[modules[i].ATPort]; ok {
			modules[i].InUse = true
			modules[i].DeviceID = id
		}
	}

	// 端口清单 = 当前枚举到的模组 + 配置里声明的 Port（含上次跑通的口）。
	// 不能只用 modules：配置写死、宿主机暂时没这个口的情况必须也进候选，
	// 否则「卡拔了又插回同一个物理口」这条最常见路径直接失效。
	ports := s.collectPorts(modules)

	// 需要认领的设备 = 配置里启用、但当前没有可用串口的
	pending := s.pendingDevices(modules)

	var newClaims []AutoClaim
	if err == nil && len(pending) > 0 {
		newClaims = s.claim(pending, modules, ports, inUse)
	}

	// 应用认领结果（覆盖设备端口；新连上的会由 SerialService 自己在重试中接走）
	for _, c := range newClaims {
		if s.dm != nil {
			s.dm.ApplyAutoClaim(c)
		}
	}

	s.mu.Lock()
	s.state.Enabled = s.cfg.Enabled
	s.state.Probe = probeEnabled(s.cfg)
	s.state.LastScanAt = time.Now()
	s.state.Modules = modules
	s.state.Claims = s.claimsListLocked()
	s.state.IdleATPorts = s.idlePortsLocked(modules)
	if err != nil {
		s.state.LastError = err.Error()
	} else {
		s.state.LastError = ""
	}
	s.state.Pending = s.pendingIDsLocked(pending)
	s.mu.Unlock()

	return newClaims
}

// scanModules 枚举 /dev/serial/by-path，按 USB 端口聚合成模组
func (s *AutoDetectService) scanModules() ([]AutoDetectModule, error) {
	entries, err := os.ReadDir(s.byPathDir)
	if err != nil {
		return nil, fmt.Errorf("读不到 %s：%w（请确认容器挂载了 /dev 或 /dev/serial）", s.byPathDir, err)
	}

	byPort := make(map[string]map[string]string) // usbPort -> ifKey -> byPath
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		usbPort, ifKey := parseByPathName(de.Name())
		if usbPort == "" {
			continue
		}
		if byPort[usbPort] == nil {
			byPort[usbPort] = make(map[string]string)
		}
		byPort[usbPort][ifKey] = filepath.Join(s.byPathDir, de.Name())
	}

	out := make([]AutoDetectModule, 0, len(byPort))
	for usbPort, ifs := range byPort {
		atPort, ok := ifs[AtInterfaceKey]
		if !ok {
			// 没有 1.6 口：不是 AirM2M 的 AT 口，跳过（宁可不动也不要瞎开）
			continue
		}
		m := AutoDetectModule{USBPort: usbPort, ATPort: atPort}
		m.Serial, m.Vendor, m.Model = s.usbIdentity(atPort)
		out = append(out, m)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].ATPort < out[j].ATPort })
	return out, nil
}

// usbIdentity 从 by-id 软链反查模组的 udev 序列号与型号。
//
// AirM2M 的序列号全是 000000000001，认不出个体；但换成有唯一序列号的模组时，
// 这个字段就是最硬的身份证（换 USB 口、换 ttyACM 号都不变）。
func (s *AutoDetectService) usbIdentity(atPort string) (serial, vendor, model string) {
	// by-path 里有名字，但没有型号信息；by-id 才有 ID_SERIAL / MODEL。
	// 两者指向同一个 ttyACM 节点，用 readlink 目标匹配。
	target, err := os.Readlink(atPort)
	if err != nil {
		return "", "", ""
	}
	node := filepath.Base(target)

	ents, err := os.ReadDir(s.serialRoot)
	if err != nil {
		return "", "", ""
	}
	for _, de := range ents {
		name := de.Name()
		link, err := os.Readlink(filepath.Join(s.serialRoot, name))
		if err != nil || filepath.Base(link) != node {
			continue
		}
		// usb-AirM2M_AirM2M_Compo_000000000001-if06 → 取前四段，末段 ifNN 是接口
		parts := strings.Split(name, "_")
		if len(parts) < 4 {
			break
		}
		// parts = [usb, 厂商, 型号, 序列号]（厂商/型号可能含下划线，保守取「倒数第二段=序列号」）
		if len(parts) >= 2 {
			serial = parts[len(parts)-1]
			if strings.HasPrefix(serial, "if") && len(parts) >= 3 {
				serial = parts[len(parts)-2]
			}
		}
		if len(parts) >= 3 {
			vendor = parts[1]
		}
		if len(parts) >= 4 {
			model = parts[2]
		}
		break
	}
	return serial, vendor, model
}

// pendingDevices 找出「配置里启用、但当前没有可用串口」的设备。
//
// 判定顺序：
//  1. 已经被认领（内存里有 claim）→ 不算待认领
//  2. 配置里写死的 Port 现在在宿主机上存在 → 不算（正常路径，不需要我们插手）
//  3. 其余都是待认领
// portHints 「待认领设备 → 它自己声明过的候选口」，按配置顺序。
//
// 为什么不把线索写回 dc.Port：dc 是配置结构体，被覆盖后
// 「设备声明的是哪个口」这条信息就永久丢了，后面既没法做 by-path 兜底，
// 也没法在状态接口里显示「配置写的口 vs 现在认领到的口」。
func (s *AutoDetectService) portHints(pending []config.DeviceConfig) map[string][]string {
	out := make(map[string][]string, len(pending))
	for _, dc := range pending {
		hints := make([]string, 0, 2)
		if dc.Port != "" {
			hints = append(hints, dc.Port)
		}
		if last, ok := s.rememberedPort(dc.ID); ok && last != dc.Port {
			hints = append(hints, last)
		}
		out[dc.ID] = hints
	}
	return out
}

func (s *AutoDetectService) pendingDevices(modules []AutoDetectModule) []config.DeviceConfig {
	if s.dm == nil {
		return nil
	}
	out := make([]config.DeviceConfig, 0, 4)
	inUsePorts := make(map[string]bool)
	for _, m := range modules {
		inUsePorts[m.ATPort] = true
	}

	for _, dc := range s.dm.GetAllDeviceConfigs() {
		if !dc.Enabled {
			continue
		}
		if dc.AutoDetect != nil && !*dc.AutoDetect {
			continue // 明确要求不自动发现
		}
		s.mu.RLock()
		_, claimed := s.claims[dc.ID]
		s.mu.RUnlock()
		if claimed {
			continue
		}
		if dc.Port != "" && fileExists(dc.Port) {
			continue
		}

		// 配置里没写 IMSI/ICCID 的设备，只有「上次自动认领过的那个口」能救。
		// 没有这个兜底，重启一次（内存 claim 清空）自动发现就彻底失业了——
		// 而 by-path 区域内核对依然有效：同一物理口重插，端口号是不变的。
		if dc.IMSI == "" && dc.ICCID == "" && dc.USBSerial == "" {
			if _, ok := s.rememberedPort(dc.ID); !ok && dc.Port == "" {
				continue
			}
		}

		out = append(out, dc)
	}
	return out
}

// claim 给待认领设备找串口。
//
// 优先级从硬到软：
//
//	① IMSI 精确匹配（配置里记了 IMSI，探测对上了）
//	② ICCID 精确匹配
//	③ udev 序列号匹配（模组序列号唯一时）
//	④ by-path 兜底（配置里的旧 Port 与当前某个模组的 USB 端口号相同）
//
// ①②③ 需要探测；④ 不需要。probe 关闭时只剩 ④。
func (s *AutoDetectService) claim(pending []config.DeviceConfig, modules []AutoDetectModule, ports []string, inUse map[string]string) []AutoClaim {
	probed := make(map[string]*AutoDetectProbe) // port -> 探测结果（含失败 nil）
	claimedPorts := make(map[string]string)     // port -> deviceID（本轮已分配）
	for p, id := range inUse {
		claimedPorts[p] = id
	}

	// 探测范畴：没有任何配置引用、且没被占用的口（可能是新插的卡）
	hints := s.portHints(pending)
	freePorts := make([]string, 0, len(ports))
	referenced := make(map[string]bool, len(pending))
	for _, hs := range hints {
		for _, p := range hs {
			referenced[p] = true
		}
	}
	for _, p := range ports {
		if claimedPorts[p] != "" || referenced[p] || s.inCooldown(p) {
			continue
		}
		freePorts = append(freePorts, p)
	}

	var out []AutoClaim

	// ① IMSI / ② ICCID / ③ 序列号
	if probeEnabled(s.cfg) {
		for _, dc := range pending {
			if dc.IMSI == "" && dc.ICCID == "" && dc.USBSerial == "" {
				continue
			}
			// 先试该设备自己声明过的口（含上次跑通的口），再试其余空闲口。
			// 顺序很重要：同一张卡插回原口时，绝不能先被别的空闲口抢走——
			// AirM2M 三张卡端口长一样，抢错了就是把通知发到别人卡上。
			ownHints := append([]string{}, hints[dc.ID]...)
			candidates := append(ownHints, freePorts...)
			for _, port := range candidates {
				if claimedPorts[port] != "" {
					continue
				}
				p, done := probed[port]
				if !done {
					p = s.probe(port)
					probed[port] = p
					if p == nil {
						s.markCooldown(port)
					}
				}
				if p == nil {
					continue
				}
				reason := ""
				switch {
				case dc.IMSI != "" && p.IMSI == dc.IMSI:
					reason = "imsi"
				case dc.ICCID != "" && p.ICCID == dc.ICCID:
					reason = "iccid"
				case dc.USBSerial != "" && moduleSerial(modules, port) == dc.USBSerial:
					reason = "usbserial"
				}
				if reason == "" {
					continue
				}
				c := AutoClaim{
					DeviceID:  dc.ID,
					Port:      port,
					USBSerial: moduleSerial(modules, port),
					IMSI:      p.IMSI,
					ICCID:     p.ICCID,
					Operator:  p.Operator,
					Phone:     p.Phone,
					Reason:    reason,
					Confirmed: true,
					At:        time.Now(),
				}
				claimedPorts[port] = dc.ID
				out = append(out, c)
				s.record(c, true)
				s.logger.Info("自动认领成功（按 SIM 身份）",
					zap.String("device_id", dc.ID),
					zap.String("port", port),
					zap.String("reason", reason),
					zap.String("imsi", maskTail(p.IMSI)),
					zap.String("operator", p.Operator))
				break
			}
		}
	}

	// ④ by-path 兜底：端口号没变（同一 USB 口重插），只是之前判断文件不存在
	for _, dc := range pending {
		for _, port := range hints[dc.ID] {
			if port == "" || claimedPorts[port] != "" || s.inCooldown(port) {
				continue
			}
			if !fileExists(port) {
				continue
			}
			c := AutoClaim{
				DeviceID: dc.ID,
				Port:     port,
				Reason:   "bypath",
				At:       time.Now(),
			}
			claimedPorts[port] = dc.ID
			out = append(out, c)
			s.record(c, false)
			s.logger.Info("自动认领成功（按 by-path 兜底，建议给设备补上 IMSI 锁定）",
				zap.String("device_id", dc.ID),
				zap.String("port", port))
			break
		}
	}

	return out
}

// record 记一笔认领结果（内存 + 落库）
func (s *AutoDetectService) record(c AutoClaim, simConfirmed bool) {
	s.mu.Lock()
	s.claims[c.DeviceID] = c
	claims := s.claimsListLocked()
	s.mu.Unlock()

	if s.dm == nil || s.dm.propertyService == nil {
		return
	}
	// 落库：map[deviceID]port，重启后能直接用上一次的口（省一次探测）
	ports := make(map[string]string, len(claims))
	for _, cl := range claims {
		ports[cl.DeviceID] = cl.Port
	}
	if err := s.dm.propertyService.Set(context.Background(), PropertyIDDeviceAutoPorts, "设备自动认领串口", ports); err != nil {
		s.logger.Warn("保存自动认领结果失败（不影响本次运行）", zap.Error(err))
	}
}

// Restore 启动时恢复上次认领结果（默认不直接用，只用于日志与「无探测」场景）
func (s *AutoDetectService) Restore() {
	if s.dm == nil || s.dm.propertyService == nil {
		return
	}
	ports := make(map[string]string)
	if err := s.dm.propertyService.GetValue(context.Background(), PropertyIDDeviceAutoPorts, &ports); err != nil {
		return
	}
	for id, port := range ports {
		s.mu.Lock()
		s.claims[id] = AutoClaim{DeviceID: id, Port: port, Reason: "restored", At: time.Now()}
		s.mu.Unlock()
	}
}

// probe 打开串口发一帧 get_status，解析出 IMSI/ICCID/运营商
func (s *AutoDetectService) probe(port string) *AutoDetectProbe {
	if s.probeFn != nil {
		p, err := s.probeFn(port, autoDetectProbeTimeout)
		if err != nil {
			s.logger.Debug("串口探测失败", zap.String("port", port), zap.Error(err))
			return nil
		}
		return p
	}

	mode := &serial.Mode{BaudRate: 115200, DataBits: 8, StopBits: serial.OneStopBit, Parity: serial.NoParity}
	sp, err := serial.Open(port, mode)
	if err != nil {
		s.logger.Debug("探测：打开串口失败（可能被占用）", zap.String("port", port), zap.Error(err))
		return nil
	}
	defer sp.Close()

	_ = sp.SetReadTimeout(autoDetectProbeTimeout)

	msg, _, err := buildCommandMessage(map[string]string{"action": "get_status"})
	if err != nil {
		return nil
	}
	if _, err := sp.Write(msg); err != nil {
		return nil
	}

	// 读多轮：模组可能先吐一帧无关的日志，攒到超时为止
	var buf strings.Builder
	deadline := time.Now().Add(autoDetectProbeTimeout)
	chunk := make([]byte, 4096)
	for time.Now().Before(deadline) {
		n, err := sp.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
			if p := parseProbeResponse(buf.String()); p != nil {
				return p
			}
		}
		if err != nil {
			break
		}
	}
	return parseProbeResponse(buf.String())
}

// parseProbeResponse 从状态帧里抠出 SIM 身份字段。
//
// 模组的响应格式在不同固件版本间有差异，这里不追求严格结构，
// 而是「只要出现 imsi/iccid 字段就用」——用于认领，宁可多认一次也不要认错人。
func parseProbeResponse(raw string) *AutoDetectProbe {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	// 尝试作为 JSON 解析（可能带 CMD_START:/CMD_END 包裹）
	payload := raw
	if i := strings.Index(payload, "{"); i >= 0 {
		if j := strings.LastIndex(payload, "}"); j > i {
			payload = payload[i : j+1]
		}
	}

	var data map[string]interface{}
	if err := json.Unmarshal([]byte(payload), &data); err != nil {
		// 非 JSON：至少能认出「有响应」但不认领（没有身份信息没法绑定）
		return nil
	}

	// 常见嵌套：{"mobile": {...}} 或 {"data": {...}}
	nested := []map[string]interface{}{data}
	for _, k := range []string{"mobile", "data", "status", "payload"} {
		if m, ok := data[k].(map[string]interface{}); ok {
			nested = append(nested, m)
		}
	}

	p := &AutoDetectProbe{}
	for _, m := range nested {
		if p.IMSI == "" {
			p.IMSI = strField(m, "imsi", "IMSI", "Imsi")
		}
		if p.ICCID == "" {
			p.ICCID = strField(m, "iccid", "ICCID", "Iccid")
		}
		if p.Operator == "" {
			p.Operator = strField(m, "operator", "Operator", "carrier", "carrier_name")
		}
		if p.Phone == "" {
			p.Phone = strField(m, "number", "phone", "phone_number", "msisdn")
		}
	}

	if p.IMSI == "" && p.ICCID == "" {
		return nil
	}
	return p
}

func strField(m map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// collectPorts 汇总所有值得尝试的口：当前枚举到的模组 + 配置里声明的 Port。
func (s *AutoDetectService) collectPorts(modules []AutoDetectModule) []string {
	seen := make(map[string]bool)
	ports := make([]string, 0, len(modules)+4)
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		ports = append(ports, p)
	}
	for _, m := range modules {
		add(m.ATPort)
	}
	if s.dm != nil {
		for _, dc := range s.dm.GetAllDeviceConfigs() {
			if dc.Port != "" {
				add(dc.Port)
			}
		}
	}
	return ports
}

// rememberedPort 上次自动认领（或启动时恢复）到的口
func (s *AutoDetectService) rememberedPort(deviceID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.claims[deviceID]
	if !ok || c.Port == "" {
		return "", false
	}
	return c.Port, true
}

// ---- 小工具 ----

func (s *AutoDetectService) inCooldown(port string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	until, ok := s.cooldown[port]
	return ok && time.Now().Before(until)
}

func (s *AutoDetectService) markCooldown(port string) {
	s.mu.Lock()
	s.cooldown[port] = time.Now().Add(autoDetectProbeCooldown)
	s.mu.Unlock()
}

func (s *AutoDetectService) claimsListLocked() []AutoClaim {
	out := make([]AutoClaim, 0, len(s.claims))
	for _, c := range s.claims {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	return out
}

// idlePortsLocked 没人占用的 AT 口 —— 界面上的「可能是新卡」
func (s *AutoDetectService) idlePortsLocked(modules []AutoDetectModule) []string {
	out := make([]string, 0, len(modules))
	for _, m := range modules {
		if !m.InUse {
			out = append(out, m.ATPort)
		}
	}
	return out
}

func (s *AutoDetectService) pendingIDsLocked(pending []config.DeviceConfig) []string {
	out := make([]string, 0, len(pending))
	for _, dc := range pending {
		if s.dm != nil && s.dm.HasUsablePort(dc.ID) {
			continue
		}
		out = append(out, dc.ID)
	}
	return out
}

func moduleSerial(modules []AutoDetectModule, port string) string {
	for _, m := range modules {
		if m.ATPort == port {
			return m.Serial
		}
	}
	return ""
}

// maskTail 日志里只留 IMSI 尾号，避免把整串身份信息写进日志
func maskTail(v string) string {
	if len(v) <= 4 {
		return v
	}
	return "***" + v[len(v)-4:]
}

// --- config.AutoDetectConfig 的辅助方法（放在 service 侧，避免 config 包反向依赖） ---

// probeEnabled 探测开关（未配置视为开启）
func probeEnabled(c config.AutoDetectConfig) bool {
	return c.Probe == nil || *c.Probe
}

// scanInterval 实际巡检间隔
func scanInterval(c config.AutoDetectConfig, claiming bool) time.Duration {
	if c.ScanIntervalSeconds > 0 {
		return time.Duration(c.ScanIntervalSeconds) * time.Second
	}
	if claiming {
		return autoDetectClaimInterval
	}
	return autoDetectScanInterval
}
