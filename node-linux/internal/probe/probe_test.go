// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fixtureEnv runs the probe against testdata/<name>: the tree is the root file system, cmd/<tool>[.<arg1>].txt
// are tool outputs, uname.txt is "release machine", access.txt lists the device nodes this user may open.
func fixtureEnv(t *testing.T, name string) Env {
	t.Helper()
	dir := filepath.Join("testdata", name)
	read := func(p string) string { b, _ := os.ReadFile(filepath.Join(dir, p)); return strings.TrimSpace(string(b)) }
	un := strings.Fields(read("uname.txt"))
	access := map[string]bool{}
	for _, l := range strings.Split(read("access.txt"), "\n") {
		access[strings.TrimSpace(l)] = true
	}
	return Env{
		FS: os.DirFS(dir),
		Run: func(tool string, args ...string) ([]byte, error) {
			if len(args) > 0 {
				if b, err := os.ReadFile(filepath.Join(dir, "cmd", tool+"."+args[0]+".txt")); err == nil {
					return b, nil
				}
			}
			b, err := os.ReadFile(filepath.Join(dir, "cmd", tool+".txt"))
			if err != nil {
				return nil, errors.New("not installed")
			}
			return b, nil
		},
		Uname:   func() (string, string) { return un[0], un[1] },
		Access:  func(p string) bool { return access[p] },
		Statfs:  func(string) (uint64, uint64, error) { return 50 << 30, 200 << 30, nil },
		DataDir: "/home/user/.local/share/aigw-node",
		Getenv:  func(string) string { return "" },
		Now:     func() time.Time { return time.Date(2026, 11, 18, 14, 37, 12, 0, time.UTC) },
	}
}

func collect(t *testing.T, name string) Probe {
	return Collect(context.Background(), fixtureEnv(t, name), Options{AgentName: "aigw-node-linux", AgentVersion: "test"})
}

func TestX86Laptop(t *testing.T) {
	p := collect(t, "x86-laptop")
	if p.ProbeVersion != 1 || p.TakenAt != "2026-11-18T14:00Z" {
		t.Errorf("header: %d %s", p.ProbeVersion, p.TakenAt)
	}
	wantOS := OS{Family: "linux", Kernel: "6.8.0-49-generic", KernelVersion: "6.8.0", DistroID: "ubuntu", DistroVersionID: "24.04",
		DistroName: "Ubuntu 24.04.1 LTS", Arch: "x86_64", Libc: "glibc 2.39"}
	if p.OS != wantOS {
		t.Errorf("os = %+v", p.OS)
	}
	if p.Device != (Device{Vendor: "LENOVO", Product: "ThinkPad X1 Carbon Gen 11", Board: "21HM004GUS", Chassis: "laptop"}) {
		t.Errorf("device = %+v", p.Device)
	}
	c := p.CPU
	if c.Model != "12th Gen Intel(R) Core(TM) i7-1265U" || c.Vendor != "GenuineIntel" || c.Threads != 4 || c.Cores != 3 || c.Sockets != 1 {
		t.Errorf("cpu = %+v", c)
	}
	if c.MinMHz != 400 || c.MaxMHz != 4800 || c.Governor != "powersave" {
		t.Errorf("freq = %d..%d %s", c.MinMHz, c.MaxMHz, c.Governor)
	}
	wantCl := []CPUCluster{{Model: c.Model, Threads: 2, MaxMHz: 4800, Type: "performance"}, {Model: c.Model, Threads: 2, MaxMHz: 3600, Type: "efficiency"}}
	if !reflect.DeepEqual(c.Clusters, wantCl) {
		t.Errorf("clusters = %+v", c.Clusters)
	}
	if !reflect.DeepEqual(c.ISA, []string{"sse4.2", "avx", "avx2", "fma", "f16c", "avx-vnni"}) {
		t.Errorf("isa = %v", c.ISA)
	}
	if c.CacheKB == nil || *c.CacheKB != (CacheKB{L1d: 112, L2: 3328, L3: 12288}) {
		t.Errorf("cache = %+v", c.CacheKB)
	}
	if p.Memory != (Memory{TotalMB: 15668, AvailableMB: 9645, SwapTotalMB: 8191, SwapFreeMB: 8191, CgroupLimitMB: 2048}) {
		t.Errorf("memory = %+v", p.Memory)
	}
	if p.Storage != (Storage{DataDirFreeMB: 51200, DataDirTotalMB: 204800, FSType: "btrfs"}) {
		t.Errorf("storage = %+v", p.Storage)
	}
	if len(p.GPUs) != 1 {
		t.Fatalf("gpus = %+v", p.GPUs)
	}
	if g := p.GPUs[0]; g != (GPU{Vendor: "intel", VendorID: "0x8086", DeviceID: "0x46a6", Name: "Alder Lake-UP3 GT2 [Iris Xe Graphics]", Driver: "i915",
		Kind: "integrated", RenderNode: true, Accessible: true}) {
		t.Errorf("gpu = %+v", g)
	}
	if !reflect.DeepEqual(p.NPUs, []NPU{{Driver: "intel_vpu", VendorID: "0x8086", DeviceID: "0x7d1d", Accessible: false}}) {
		t.Errorf("npus = %+v", p.NPUs)
	}
	if !p.Compute.Vulkan.Usable || p.Compute.Vulkan.Via != "libvulkan" || !p.Compute.OpenCL.Usable || p.Compute.CUDA.Present || p.Compute.ROCm.Present {
		t.Errorf("compute = %+v", p.Compute)
	}
	if p.Compute.OpenVINO.Present || !strings.Contains(p.Compute.OpenVINO.Notes, "NPU") {
		t.Errorf("openvino = %+v", p.Compute.OpenVINO)
	}
	if p.Power.Source != "battery" || !p.Power.BatteryPresent || p.Power.BatteryPercent == nil || *p.Power.BatteryPercent != 64 || p.Power.Profile != "balanced" {
		t.Errorf("power = %+v", p.Power)
	}
	if p.Thermal.MaxTempC != 52.5 || len(p.Thermal.Zones) != 2 {
		t.Errorf("thermal = %+v", p.Thermal)
	}
	f := DeviceFacts(p, nil)
	want := Facts{Manufacturer: "LENOVO", Model: "ThinkPad X1 Carbon Gen 11", SoC: "12th Gen Intel(R) Core(TM) i7-1265U", OS: "Linux 6.8.0 (Ubuntu 24.04.1 LTS)",
		RAMMB: 15668, Accelerators: []string{"cpu"}, ABI: []string{"x86_64", "amd64"}, OSVersion: "6.8.0", CPUs: 4}
	if !reflect.DeepEqual(f, want) {
		t.Errorf("facts = %+v", f)
	}
}

func TestRaspberryPi5(t *testing.T) {
	p := collect(t, "rpi5")
	c := p.CPU
	if c.Model != "Cortex-A76" || c.Vendor != "ARM" || c.Cores != 4 || c.Threads != 4 || c.MaxMHz != 2400 || c.MinMHz != 1500 {
		t.Errorf("cpu = %+v", c)
	}
	if !reflect.DeepEqual(c.ISA, []string{"neon", "fp16", "dotprod"}) {
		t.Errorf("isa = %v", c.ISA)
	}
	if !reflect.DeepEqual(c.Clusters, []CPUCluster{{Model: "Cortex-A76", Threads: 4, MaxMHz: 2400}}) {
		t.Errorf("clusters = %+v", c.Clusters)
	}
	if c.CacheKB == nil || *c.CacheKB != (CacheKB{L1d: 256, L2: 2048, L3: 2048}) {
		t.Errorf("cache = %+v", c.CacheKB)
	}
	if p.Device != (Device{Vendor: "Raspberry Pi", Product: "Raspberry Pi 5 Model B Rev 1.0", Chassis: "embedded", SoC: "brcm,bcm2712"}) {
		t.Errorf("device = %+v", p.Device)
	}
	if p.OS.Arch != "aarch64" || p.OS.KernelVersion != "6.6.51" || p.OS.DistroID != "debian" || p.OS.DistroVersionID != "12" {
		t.Errorf("os = %+v", p.OS)
	}
	if len(p.GPUs) != 1 || p.GPUs[0] != (GPU{Vendor: "broadcom", Name: "brcm,2712-v3d", Driver: "v3d", Kind: "integrated", RenderNode: true, Accessible: true}) {
		t.Errorf("gpus = %+v", p.GPUs)
	}
	if p.Power.Source != "unknown" || p.Power.BatteryPresent {
		t.Errorf("power = %+v", p.Power)
	}
	if p.Thermal.MaxTempC != 48.8 {
		t.Errorf("thermal = %+v", p.Thermal)
	}
	if p.Memory.TotalMB != 8052 || p.Memory.AvailableMB != 7433 || p.Memory.CgroupLimitMB != 0 {
		t.Errorf("memory = %+v", p.Memory)
	}
	f := DeviceFacts(p, []string{"cpu"})
	if f.Manufacturer != "Raspberry Pi" || f.Model != "Raspberry Pi 5 Model B Rev 1.0" || f.SoC != "brcm,bcm2712 (Cortex-A76)" ||
		f.OS != "Linux 6.6.51 (Debian GNU/Linux 12 (bookworm))" || !reflect.DeepEqual(f.ABI, []string{"aarch64", "arm64"}) {
		t.Errorf("facts = %+v", f)
	}
}

func TestX86ServerAVX512AMXNvidia(t *testing.T) {
	p := collect(t, "x86-server")
	want := []string{"sse4.2", "avx", "avx2", "fma", "f16c", "avx-vnni", "avx512f", "avx512bw", "avx512dq", "avx512vl", "avx512cd", "avx512vbmi",
		"avx512-vnni", "avx512-bf16", "avx512-fp16", "amx-tile", "amx-int8", "amx-bf16"}
	if !reflect.DeepEqual(p.CPU.ISA, want) {
		t.Errorf("isa = %v", p.CPU.ISA)
	}
	if p.CPU.Cores != 2 || p.CPU.Threads != 4 {
		t.Errorf("topology from cpuinfo: cores %d threads %d", p.CPU.Cores, p.CPU.Threads)
	}
	if p.OS.Virtualization != "amazon" || p.OS.Container != "" {
		t.Errorf("virt = %q container = %q", p.OS.Virtualization, p.OS.Container)
	}
	cu := p.Compute.CUDA
	if !cu.Usable || cu.Via != "nvidia-smi" || cu.Version != "driver 550.90.07" ||
		!reflect.DeepEqual(cu.Devices, []APIDevice{{Name: "NVIDIA A10G", Type: "discrete-gpu", MemoryMB: 23028, Compute: "8.6"}}) {
		t.Errorf("cuda = %+v", cu)
	}
	if len(p.GPUs) != 1 || p.GPUs[0].Kind != "discrete" || p.GPUs[0].Vendor != "nvidia" {
		t.Errorf("gpus = %+v", p.GPUs)
	}
	if p.Device.Vendor != "Amazon EC2" || p.Device.Product != "g5.xlarge" {
		t.Errorf("device = %+v", p.Device)
	}
}

// The probe must never carry identifying data: serial numbers (cpuinfo "Serial", device-tree serial-number),
// the data directory path or the user name.
func TestNoPersonalData(t *testing.T) {
	for _, m := range []string{"x86-laptop", "rpi5", "x86-server"} {
		b, _ := json.Marshal(collect(t, m))
		s := string(b)
		for _, bad := range []string{"1234567890abcdef", "deadbeefcafebabe", "/home", "user", "Serial", "serial"} {
			if strings.Contains(s, bad) {
				t.Errorf("%s: probe contains %q: %s", m, bad, s)
			}
		}
	}
}

func TestISAMapping(t *testing.T) {
	// AWS Graviton3 (Neoverse-V1) hwcaps
	feats := "fp asimd evtstrm aes pmull sha1 sha2 crc32 atomics fphp asimdhp cpuid asimdrdm jscvt fcma lrcpc dcpop sha3 sm3 sm4 asimddp sha512 sve asimdfhm dit uscat ilrcpc flagm ssbs paca pacg dcpodp svei8mm svebf16 i8mm bf16 dgh rng"
	fl := map[string]bool{}
	for _, f := range strings.Fields(feats) {
		fl[f] = true
	}
	if got := isaOf("aarch64", fl); !reflect.DeepEqual(got, []string{"neon", "fp16", "dotprod", "i8mm", "bf16", "fhm", "sve"}) {
		t.Errorf("graviton3 = %v", got)
	}
	if got := isaOf("armv7l", map[string]bool{"half": true, "thumb": true, "neon": true, "vfpv4": true}); !reflect.DeepEqual(got, []string{"neon"}) {
		t.Errorf("armv7 = %v", got)
	}
	if armName("0x41", "0xd0b") != "Cortex-A76" || armName("0x51", "0x999") != "Qualcomm part 0x999" {
		t.Error("armName")
	}
}

func TestParsers(t *testing.T) {
	if got := parseCPUList("0-3,8,10-11"); !reflect.DeepEqual(got, []int{0, 1, 2, 3, 8, 10, 11}) {
		t.Errorf("cpulist = %v", got)
	}
	for in, want := range map[string]int{"48K": 48, "2M": 2048, "1G": 1 << 20, "65536": 64, "": 0, "x": 0} {
		if got := parseSizeKB(in); got != want {
			t.Errorf("size %q = %d", in, got)
		}
	}
	vk := `==========
VULKANINFO
==========

Vulkan Instance Version: 1.3.275

Devices:
========
GPU0:
	apiVersion         = 1.3.274
	driverVersion      = 24.0.9
	vendorID           = 0x8086
	deviceID           = 0x46a6
	deviceType         = PHYSICAL_DEVICE_TYPE_INTEGRATED_GPU
	deviceName         = Intel(R) Graphics (ADL GT2)
GPU1:
	apiVersion         = 1.3.274
	deviceType         = PHYSICAL_DEVICE_TYPE_CPU
	deviceName         = llvmpipe (LLVM 17.0.6, 256 bits)
`
	v, devs := parseVulkanSummary(vk)
	if v != "1.3.275" || !reflect.DeepEqual(devs, []APIDevice{{Name: "Intel(R) Graphics (ADL GT2)", Type: "integrated-gpu", APIVersion: "1.3.274"},
		{Name: "llvmpipe (LLVM 17.0.6, 256 bits)", Type: "cpu", APIVersion: "1.3.274"}}) {
		t.Errorf("vulkan = %s %+v", v, devs)
	}
	plats, cl := parseClinfoList("Platform #0: Intel(R) OpenCL Graphics\n `-- Device #0: Intel(R) Iris(R) Xe Graphics\nPlatform #1: Portable Computing Language\n `-- Device #0: cpu-haswell-12th Gen Intel(R) Core(TM) i7-1265U\n")
	if len(plats) != 2 || len(cl) != 2 || cl[0].Name != "Intel(R) Iris(R) Xe Graphics" {
		t.Errorf("clinfo = %v %+v", plats, cl)
	}
	ro := parseRocminfo("Agent 1\n  Name:                    AMD Ryzen 7 7840U\n  Marketing Name:          AMD Ryzen 7 7840U\nAgent 2\n  Name:                    gfx1103\n  Marketing Name:          AMD Radeon 780M\n")
	if !reflect.DeepEqual(ro, []APIDevice{{Name: "AMD Radeon 780M", Type: "gpu", Compute: "gfx1103"}}) {
		t.Errorf("rocm = %+v", ro)
	}
	if got := fsTypeFor("22 1 0:1 / / rw - ext4 /dev/x rw\n31 22 0:2 / /home/a\\040b rw - xfs /dev/y rw\n", "/home/a b/data"); got != "xfs" {
		t.Errorf("fstype = %s", got)
	}
}

func TestBenchShort(t *testing.T) {
	b := RunBench(context.Background(), BenchOptions{Budget: 600 * time.Millisecond, Threads: 2})
	if b.GoFP32MatmulGflops1T <= 0 || b.GoInt8MatmulGops <= 0 || b.MemCopyGBps <= 0 {
		t.Errorf("bench = %+v", b)
	}
	// the budget is checked between kernel runs; under -race one run alone can take seconds on a CI runner
	if b.ElapsedSec > 2 && !raceEnabled {
		t.Errorf("bench overran its budget: %v s", b.ElapsedSec)
	}
	if len(b.Skipped) == 0 {
		t.Error("missing runtime skip note")
	}
}
