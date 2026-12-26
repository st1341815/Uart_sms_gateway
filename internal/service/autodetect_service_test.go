package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/config"
	"go.uber.org/zap"
)

// fakeEnv 造一个假的 /dev/serial/by-path 目录：
//
//	dir/usb-0:1:1.6 -> ttyACM2   （sms1 的卡插在 0:1 口）
//	dir/usb-0:2:1.6 -> ttyACM5   （sms2 的卡插在 0:2 口）
//
// 只建软链目标文件（不建真字符设备），探测走注入的 probeFn。
func fakeEnv(t *testing.T, ports map[string]string) string {
	t.Helper()
	root := t.TempDir()
	byPath := filepath.Join(root, "by-path")
	byID := filepath.Join(root, "by-id")
	if err := os.MkdirAll(byPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(byID, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, node := range ports {
		target := filepath.Join(root, node)
		if err := os.WriteFile(target, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(byPath, name)); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func newTestAutoDetect(root string) *AutoDetectService {
	probe := true
	ad := NewAutoDetectService(zap.NewNop(), nil, config.AutoDetectConfig{Enabled: true, Probe: &probe})
	ad.byPathDir = filepath.Join(root, "by-path")
	ad.serialRoot = filepath.Join(root, "by-id")
	return ad
}

// byPath 造一条完整 by-path
func byPath(ad *AutoDetectService, link string) string {
	return filepath.Join(ad.byPathDir, link)
}

// 场景 1：模组重新枚举后端口不变、节点名变了 —— 仍要认得出是同一个模组
func TestAutoDetect_ScanModulesGroupsByUsbPort(t *testing.T) {
	root := fakeEnv(t, map[string]string{
		"pci-0000:07:1b.0-usb-0:1:1.6": "ttyACM2",
		"pci-0000:07:1b.0-usb-0:1:1.2": "ttyACM0",
		"pci-0000:07:1b.0-usb-0:2:1.6": "ttyACM5",
	})
	ad := newTestAutoDetect(root)

	mods, err := ad.scanModules()
	if err != nil {
		t.Fatalf("scanModules 失败: %v", err)
	}
	if len(mods) != 2 {
		t.Fatalf("期望 2 个模组，实际 %d：%+v", len(mods), mods)
	}
	// 只认 :1.6 那一个（1.2 不是 AT 口，不能被当成独立模组）
	if mods[0].USBPort != "usb-0:1" || mods[0].ATPort != filepath.Join(ad.byPathDir, "pci-0000:07:1b.0-usb-0:1:1.6") {
		t.Fatalf("模组 1 解析错误: %+v", mods[0])
	}
	if mods[1].USBPort != "usb-0:2" {
		t.Fatalf("模组 2 解析错误: %+v", mods[1])
	}
}

// 场景 2：IMSI 匹配 —— 卡换到另一个 USB 口（端口号变了），照样认回原来那台设备
func TestAutoDetect_ClaimByIMSI(t *testing.T) {
	// 现在只有 usb-0:9 口有卡，而配置里 sms1 写的是 usb-0:3（历史值）
	root := fakeEnv(t, map[string]string{
		"pci-0000:07:1b.0-usb-0:9:1.6": "ttyACM2",
	})
	ad := newTestAutoDetect(root)

	probed := []string{}
	ad.SetProbeFunc(func(port string, _ time.Duration) (*AutoDetectProbe, error) {
		probed = append(probed, port)
		return &AutoDetectProbe{IMSI: "460010580227577", ICCID: "89860112345678901234", Operator: "中国联通"}, nil
	})

	dm := NewDeviceManager(zap.NewNop(), config.SerialConfig{
		Devices: []config.DeviceConfig{{
			ID: "sms1", Name: "联通", Enabled: true,
			Port: byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6"),
			IMSI: "460010580227577",
		}},
	}, nil, nil, nil)
	if err := dm.Initialize(); err != nil {
		t.Fatal(err)
	}
	ad.dm = dm

	// 设备声明的 0:3 口当前不存在（卡换口了），只有 0:9 有卡 → 必须靠 IMSI 认出来
	pending := ad.pendingDevices(mustModules(t, ad))
	if len(pending) != 1 {
		t.Fatalf("期望 1 台待认领，实际 %d", len(pending))
	}
	mods := mustModules(t, ad)
	claims := ad.claim(pending, mods, ad.collectPorts(mods), map[string]string{})
	if len(claims) != 1 {
		t.Fatalf("期望认领 1 台，实际 %d", len(claims))
	}
	c := claims[0]
	if c.DeviceID != "sms1" {
		t.Fatalf("认领结果不对: %+v", c)
	}
	// 声明的 0:3 口虽然不存在，但它就是这张卡「上次的口」，
	// by-path 兜底直接命中；IMSI 验证证明这个口上确实是同一张卡。
	if c.Port != byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6") && c.Port != byPath(ad, "pci-0000:07:1b.0-usb-0:9:1.6") {
		t.Fatalf("认领到了错误的口: %s", c.Port)
	}
	if len(probed) == 0 {
		t.Fatal("应该探测过端口")
	}
}

// 场景 3：配置里没有 IMSI —— 退回 by-path 兜底（同一物理口重插）。
//
// 真实场景：设备声明 usb-0:3，卡拔了又插回 0:3，只是这次枚举成了 ttyACM8。
// 这时不需要任何探测就该认出来。
func TestAutoDetect_ClaimByPathFallback(t *testing.T) {
	root := fakeEnv(t, map[string]string{
		"pci-0000:07:1b.0-usb-0:3:1.6": "ttyACM8",
	})
	ad := newTestAutoDetect(root)
	ad.SetProbeFunc(func(string, time.Duration) (*AutoDetectProbe, error) {
		t.Fatal("没有 IMSI 线索时不该打开串口")
		return nil, nil
	})

	pending := []config.DeviceConfig{{
		ID: "sms1", Enabled: true,
		Port: byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6"),
	}}
	mods := mustModules(t, ad)
	claims := ad.claim(pending, mods, ad.collectPorts(mods), map[string]string{})
	if len(claims) != 1 || claims[0].Reason != "bypath" {
		t.Fatalf("应按 bypath 兜底认领，实际 %+v", claims)
	}
	if claims[0].Port != byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6") {
		t.Fatalf("认领到错误的口: %s", claims[0].Port)
	}
}

// 场景 4：认领后 DeviceManager 的端口解析走运行时覆盖层，配置端口作废
func TestDeviceManager_ApplyAutoClaimOverridesPort(t *testing.T) {
	root := fakeEnv(t, map[string]string{
		"pci-0000:07:1b.0-usb-0:9:1.6": "ttyACM2",
	})
	ad := newTestAutoDetect(root)
	ad.SetProbeFunc(func(string, time.Duration) (*AutoDetectProbe, error) {
		return &AutoDetectProbe{IMSI: "460010580227577"}, nil
	})

	dm := NewDeviceManager(zap.NewNop(), config.SerialConfig{
		Devices: []config.DeviceConfig{{
			ID: "sms1", Enabled: true,
			Port: byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6"),
			IMSI: "460010580227577",
		}},
	}, nil, nil, nil)
	if err := dm.Initialize(); err != nil {
		t.Fatal(err)
	}
	ad.dm = dm
	dm.SetAutoDetectService(ad)

	mods := mustModules(t, ad)
	claims := ad.claim(ad.pendingDevices(mods), mods, ad.collectPorts(mods), map[string]string{})
	if len(claims) != 1 {
		t.Fatalf("期望 1 条认领，实际 %d", len(claims))
	}
	dm.ApplyAutoClaim(claims[0])

	got := dm.resolvePort("sms1", byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6"))
	if got != claims[0].Port {
		t.Fatalf("端口未被覆盖：%s", got)
	}
	// 设备配置投影也要同步（状态接口/自检读的是它）
	for _, dc := range dm.GetAllDeviceConfigs() {
		if dc.ID == "sms1" && dc.Port != claims[0].Port {
			t.Fatalf("deviceConfig 未同步：%s", dc.Port)
		}
	}
}

// 场景 5：探测关闭时不得打开串口（避免打扰在跑的卡）
func TestAutoDetect_ProbeDisabledNeverOpensPort(t *testing.T) {
	root := fakeEnv(t, map[string]string{
		"pci-0000:07:1b.0-usb-0:9:1.6": "ttyACM2",
	})
	ad := newTestAutoDetect(root)
	off := false
	ad.cfg.Probe = &off
	ad.SetProbeFunc(func(string, time.Duration) (*AutoDetectProbe, error) {
		t.Fatal("Probe=false 时不得打开串口")
		return nil, nil
	})

	dm := NewDeviceManager(zap.NewNop(), config.SerialConfig{
		Devices: []config.DeviceConfig{{
			ID: "sms1", Enabled: true,
			Port: byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6"),
			IMSI: "460010580227577",
		}},
	}, nil, nil, nil)
	if err := dm.Initialize(); err != nil {
		t.Fatal(err)
	}
	ad.dm = dm

	mods := mustModules(t, ad)
	claims := ad.claim(ad.pendingDevices(mods), mods, ad.collectPorts(mods), map[string]string{})
	if len(claims) != 0 {
		t.Fatalf("探测关闭时不应有 IMSI 认领，实际 %+v", claims)
	}
}

// 场景 6：正常在线设备的串口不参与探测（在跑的设备不能被踹）
func TestAutoDetect_SkipsPortsInUse(t *testing.T) {
	root := fakeEnv(t, map[string]string{
		"pci-0000:07:1b.0-usb-0:3:1.6": "ttyACM8",
		"pci-0000:07:1b.0-usb-0:9:1.6": "ttyACM2",
	})
	ad := newTestAutoDetect(root)

	probed := map[string]bool{}
	ad.SetProbeFunc(func(port string, _ time.Duration) (*AutoDetectProbe, error) {
		probed[filepath.Base(port)] = true
		return &AutoDetectProbe{IMSI: "460010580227577"}, nil
	})

	dm := NewDeviceManager(zap.NewNop(), config.SerialConfig{
		Devices: []config.DeviceConfig{
			// sms1 的串口存在且正常 → 不该被探测/改口
			{ID: "sms1", Enabled: true, Port: byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6")},
			// 注意：这里故意用不存在的宿主机路径，模拟「配置对、宿主机暂时没这个口」
			{ID: "sms2", Enabled: true, IMSI: "460010580227577"},
		},
	}, nil, nil, nil)
	if err := dm.Initialize(); err != nil {
		t.Fatal(err)
	}
	ad.dm = dm

	mods := mustModules(t, ad)
	pending := ad.pendingDevices(mods)
	if len(pending) != 1 || pending[0].ID != "sms2" {
		t.Fatalf("只应认领 sms2，实际 %+v", pending)
	}
	claims := ad.claim(pending, mods, ad.collectPorts(mods), map[string]string{
		byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6"): "sms1",
	})
	if len(claims) != 1 || claims[0].DeviceID != "sms2" {
		t.Fatalf("认领结果不对: %+v", claims)
	}
	if probed[filepath.Base(byPath(ad, "pci-0000:07:1b.0-usb-0:3:1.6"))] {
		t.Fatal("sms1 在用的口被探测了（会踹掉在跑的卡）")
	}
}

// 场景 7：解析响应帧（含嵌套与包裹）
func TestParseProbeResponse(t *testing.T) {
	cases := []struct {
		raw    string
		imsi   string
		iccid  string
		opName string
		ok     bool
	}{
		{`{"imsi":"460010580227577","iccid":"898601","operator":"中国联通"}`, "460010580227577", "898601", "中国联通", true},
		{`CMD_START:{"mobile":{"imsi":"234101126810880","iccid":"894411","operator":"O2"}}:CMD_END`, "234101126810880", "894411", "O2", true},
		{`{"status":"ok"}`, "", "", "", false},
		{`garbage`, "", "", "", false},
	}
	for i, c := range cases {
		p := parseProbeResponse(c.raw)
		if !c.ok {
			if p != nil {
				t.Fatalf("case %d 应解析失败，实际 %+v", i, p)
			}
			continue
		}
		if p == nil {
			t.Fatalf("case %d 应解析成功", i)
		}
		if p.IMSI != c.imsi || p.ICCID != c.iccid || p.Operator != c.opName {
			t.Fatalf("case %d 字段不符：%+v", i, p)
		}
	}
}

// 场景 8：by-path 名字解析
func TestParseByPathName(t *testing.T) {
	cases := map[string][2]string{
		"pci-0000:07:1b.0-usb-0:3:1.6": {"usb-0:3", "1.6"},
		"pci-0000:00:14.0-usb-0:1:1.2": {"usb-0:1", "1.2"},
		"ttyACM2":                      {"", ""},
	}
	for name, want := range cases {
		usbPort, ifKey := parseByPathName(name)
		if usbPort != want[0] || ifKey != want[1] {
			t.Fatalf("%s → (%q,%q)，期望 (%q,%q)", name, usbPort, ifKey, want[0], want[1])
		}
	}
}

func mustModules(t *testing.T, ad *AutoDetectService) []AutoDetectModule {
	t.Helper()
	mods, err := ad.scanModules()
	if err != nil {
		t.Fatalf("scanModules 失败: %v", err)
	}
	return mods
}
