// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// Recorded on an Apple-silicon laptop. The system_profiler fixtures keep the identifying fields (serial, hardware
// UUID, provisioning UDID, monitor names) with fake values so the tests can assert they never reach the output.
const (
	fakeSysctlM3 = `hw.model: Mac15,6
hw.machine: arm64
machdep.cpu.brand_string: Apple M3 Pro
hw.physicalcpu: 11
hw.logicalcpu: 11
hw.memsize: 38654705664
hw.pagesize: 16384
kern.osrelease: 25.6.0
hw.nperflevels: 2
hw.perflevel0.name: Performance
hw.perflevel0.physicalcpu: 5
hw.perflevel0.logicalcpu: 5
hw.perflevel1.name: Efficiency
hw.perflevel1.physicalcpu: 6
hw.perflevel1.logicalcpu: 6
hw.optional.arm.AdvSIMD: 1
hw.optional.arm.FEAT_FP16: 1
hw.optional.arm.FEAT_DotProd: 1
hw.optional.arm.FEAT_I8MM: 1
hw.optional.arm.FEAT_BF16: 1
hw.optional.arm.FEAT_FHM: 1
hw.optional.arm.FEAT_SME: 0
hw.optional.arm.FEAT_SME2: 0
`
	fakeMemSysctl = `hw.memsize: 38654705664
hw.pagesize: 16384
vm.swapusage: total = 14336.00M  used = 12798.25M  free = 1537.75M  (encrypted)
`
	fakeVMStat = `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                                    41127.
Pages active:                                 848913.
Pages inactive:                               846211.
Pages speculative:                              1391.
Pages throttled:                                   0.
Pages wired down:                             280684.
`
	fakeSPHardware = `{"SPHardwareDataType":[{"_name":"hardware_overview","chip_type":"Apple M3 Pro","machine_model":"Mac15,6",
"machine_name":"MacBook Pro","model_number":"Z1AU000YLSM/A","number_processors":"proc 11:5:6:0","physical_memory":"36 GB",
"platform_UUID":"11111111-2222-3333-4444-555555555555","provisioning_UDID":"FAKEUDID-0001","serial_number":"FAKESERIAL01"}]}`
	fakeSPDisplays = `{"SPDisplaysDataType":[{"_name":"Apple M3 Pro","spdisplays_mtlgpufamilysupport":"spdisplays_metal4",
"spdisplays_ndrvs":[{"_name":"FAKE MONITOR","_spdisplays_displayID":"2f","spdisplays_main":"spdisplays_yes"}],
"spdisplays_vendor":"sppci_vendor_Apple","sppci_bus":"spdisplays_builtin","sppci_cores":"14","sppci_device_type":"spdisplays_gpu",
"sppci_model":"Apple M3 Pro"}]}`
	fakePmsetAC = "Now drawing from 'AC Power'\n -InternalBattery-0 (id=23199843)\t100%; charged; 0:00 remaining present: true\n"
)

func fakeDarwinEnv(run func(string, ...string) (string, error)) Env {
	return Env{
		GOOS: "darwin",
		Run: func(name string, args ...string) ([]byte, error) {
			s, err := run(name, args...)
			return []byte(s), err
		},
		Statfs:  func(string) (uint64, uint64, error) { return 50 << 30, 200 << 30, nil },
		DataDir: "/Users/someone/Library/Application Support/kinherd",
		Now:     func() time.Time { return time.Date(2026, 11, 18, 14, 37, 12, 0, time.UTC) },
	}
}

func m3Env() Env {
	return fakeDarwinEnv(func(name string, args ...string) (string, error) {
		switch {
		case name == "sysctl" && len(args) > 0 && args[0] == "hw.memsize":
			return fakeMemSysctl, nil
		case name == "sysctl":
			return fakeSysctlM3, nil
		case name == "sw_vers":
			return "15.3.1\n", nil
		case name == "vm_stat":
			return fakeVMStat, nil
		case name == "pmset":
			return fakePmsetAC, nil
		case name == "system_profiler" && args[len(args)-1] == "SPHardwareDataType":
			return fakeSPHardware, nil
		case name == "system_profiler" && args[len(args)-1] == "SPDisplaysDataType":
			return fakeSPDisplays, nil
		}
		return "", errors.New("not installed")
	})
}

func TestMacAppleSilicon(t *testing.T) {
	p := Collect(context.Background(), m3Env(), Options{AgentName: "kinherd-node", AgentVersion: "test"})
	if p.OS.Family != "macos" || p.OS.Kernel != "25.6.0" || p.OS.KernelVersion != "25.6.0" || p.OS.Arch != "arm64" ||
		p.OS.DistroName != "macOS 15.3.1" || p.OS.DistroVersionID != "15.3.1" {
		t.Errorf("os: %+v", p.OS)
	}
	if want := (Device{Vendor: "Apple", Product: "MacBook Pro", Board: "Mac15,6", Chassis: "laptop", SoC: "Apple M3 Pro"}); p.Device != want {
		t.Errorf("device: %+v", p.Device)
	}
	c := p.CPU
	if c.Model != "Apple M3 Pro" || c.Vendor != "Apple" || c.Cores != 11 || c.Threads != 11 || len(c.Clusters) != 2 ||
		c.Clusters[0].Type != "performance" || c.Clusters[0].Threads != 5 || c.Clusters[1].Type != "efficiency" || c.Clusters[1].Threads != 6 {
		t.Errorf("cpu: %+v", c)
	}
	if got := strings.Join(c.ISA, " "); got != "neon fp16 dotprod i8mm bf16 fhm" {
		t.Errorf("isa: %s", got)
	}
	// (41127 + 846211 + 1391) pages × 16 KiB = 13886 MiB
	if p.Memory.TotalMB != 36864 || p.Memory.AvailableMB != 13886 || p.Memory.SwapTotalMB != 14336 || p.Memory.SwapFreeMB != 1537 {
		t.Errorf("memory: %+v", p.Memory)
	}
	if p.Storage.DataDirFreeMB != 51200 || p.Storage.DataDirTotalMB != 204800 || p.Storage.FSType != "" {
		t.Errorf("storage: %+v", p.Storage)
	}
	if len(p.GPUs) != 1 || p.GPUs[0].Vendor != "apple" || p.GPUs[0].Name != "Apple M3 Pro" || p.GPUs[0].Cores != 14 ||
		!p.GPUs[0].Unified || p.GPUs[0].Kind != "integrated" || p.GPUs[0].Metal != "metal4" {
		t.Errorf("gpus: %+v", p.GPUs)
	}
	if s := Summary(p); !strings.Contains(s, "usable compute APIs: metal") {
		t.Errorf("summary leaves out Metal:\n%s", s)
	}
	if m := p.Compute.Metal; m == nil || !m.Usable || m.Version != "metal4" || len(m.Devices) != 1 {
		t.Errorf("metal: %+v", m)
	}
	if p.Power.Source != "ac" || !p.Power.BatteryPresent || p.Power.BatteryPercent == nil || *p.Power.BatteryPercent != 100 {
		t.Errorf("power: %+v", p.Power)
	}
	if got := MemoryNow(m3Env()); got.AvailableMB != 13886 {
		t.Errorf("MemoryNow: %+v", got)
	}

	f := DeviceFacts(p, nil)
	if f.Manufacturer != "Apple" || f.Model != "MacBook Pro" || f.SoC != "Apple M3 Pro" || f.RAMMB != 36864 || f.OS != "macOS 15.3.1" ||
		f.OSVersion != "15.3.1" || f.CPUs != 11 || strings.Join(f.ABI, ",") != "arm64" {
		t.Errorf("facts: %+v", f)
	}

	b, _ := json.Marshal(p)
	for _, secret := range []string{"FAKESERIAL01", "FAKEUDID", "11111111-2222", "FAKE MONITOR", "someone", "Z1AU000YLSM", "23199843"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("probe leaks %q", secret)
		}
	}
}

func TestMacIntelDesktopNoTools(t *testing.T) {
	// Only sysctl answers: the device, GPU and power sections must degrade, not guess.
	env := fakeDarwinEnv(func(name string, args ...string) (string, error) {
		if name == "sysctl" {
			return `hw.model: Macmini8,1
hw.machine: x86_64
machdep.cpu.brand_string: Intel(R) Core(TM) i7-8700B CPU @ 3.20GHz
machdep.cpu.vendor: GenuineIntel
machdep.cpu.features: FPU VME SSE4.2 AVX1.0 FMA F16C
machdep.cpu.leaf7_features: AVX2 BMI1
hw.physicalcpu: 6
hw.logicalcpu: 12
kern.osrelease: 24.3.0
`, nil
		}
		return "", errors.New("not installed")
	})
	p := Collect(context.Background(), env, Options{})
	if p.Device.Vendor != "Apple" || p.Device.Board != "Macmini8,1" || p.Device.Product != "" || p.Device.SoC != "" || p.Device.Chassis != "" {
		t.Errorf("device: %+v", p.Device)
	}
	if p.CPU.Vendor != "GenuineIntel" || p.CPU.Cores != 6 || p.CPU.Threads != 12 || strings.Join(p.CPU.ISA, " ") != "sse4.2 avx avx2 fma f16c" || len(p.CPU.Clusters) != 0 {
		t.Errorf("cpu: %+v", p.CPU)
	}
	if len(p.GPUs) != 0 || p.Compute.Metal != nil || p.Power.Source != "unknown" || p.Memory.TotalMB != 0 {
		t.Errorf("degraded sections: %+v %+v %+v", p.GPUs, p.Compute.Metal, p.Power)
	}
	if f := DeviceFacts(p, nil); f.Manufacturer != "Apple" || f.Model != "Mac x86_64" || f.OS != "macOS" {
		t.Errorf("facts: %+v", f)
	}
}

func TestMacParsers(t *testing.T) {
	if ps, pages := parseVMStat(fakeVMStat); ps != 16384 || pages["free"] != 41127 || pages["wired down"] != 280684 {
		t.Errorf("vm_stat: %d %v", ps, pages)
	}
	if tot, free := parseSwapUsage("total = 2.00G  used = 1.00G  free = 1.00G  (encrypted)"); tot != 2048 || free != 1024 {
		t.Errorf("swap: %d %d", tot, free)
	}
	pw := parsePmsetBatt("Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1)\t64%; discharging; 3:10 remaining present: true\n")
	if pw.Source != "battery" || !pw.BatteryPresent || pw.BatteryPercent == nil || *pw.BatteryPercent != 64 {
		t.Errorf("pmset battery: %+v", pw)
	}
	if pw := parsePmsetBatt("Now drawing from 'AC Power'\n"); pw.Source != "ac" || pw.BatteryPresent {
		t.Errorf("pmset desktop: %+v", pw)
	}
	for in, want := range map[string]string{"MacBook Air": "laptop", "Mac mini": "desktop", "iMac": "desktop", "Mac Studio": "desktop", "": "", "Widget": ""} {
		if got := macChassis(in); got != want {
			t.Errorf("chassis %q = %q, want %q", in, got, want)
		}
	}
	gpus := parseSPDisplays(`{"SPDisplaysDataType":[{"sppci_model":"AMD Radeon Pro 5500M","spdisplays_vendor":"sppci_vendor_amd","sppci_bus":"spdisplays_pcie","spdisplays_vram":"8 GB"}]}`)
	if len(gpus) != 1 || gpus[0].Vendor != "amd" || gpus[0].Kind != "discrete" || gpus[0].VRAMMB != 8192 {
		t.Errorf("discrete gpu: %+v", gpus)
	}
	if parseSPDisplays("not json") != nil || parseSPHardware("not json") != (macHardware{}) {
		t.Error("garbage must parse to nothing")
	}
}
