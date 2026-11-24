// SPDX-License-Identifier: Apache-2.0

package probe

// The macOS probe. It has no build tag so its parsers run (and are tested) on every OS; only Env.GOOS == "darwin"
// routes the probe here. Everything comes from short helper-tool runs (sysctl, sw_vers, vm_stat, pmset,
// system_profiler) that Env.Run can fake. system_profiler output carries serial numbers and a hardware UUID: it
// is decoded into structs that name only the fields used here, and neither the raw output nor those fields are
// kept or logged.

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

func (e Env) darwin() bool { return e.GOOS == "darwin" }

// sysctlKeys is every key the macOS probe asks for in one `sysctl` call (unknown keys are skipped by sysctl).
var sysctlKeys = []string{
	"hw.model", "hw.machine", "machdep.cpu.brand_string", "machdep.cpu.vendor", "machdep.cpu.features",
	"machdep.cpu.leaf7_features", "hw.physicalcpu", "hw.logicalcpu", "hw.memsize", "hw.pagesize", "kern.osrelease",
	"kern.hv_vmm_present", "hw.nperflevels",
	"hw.perflevel0.name", "hw.perflevel0.physicalcpu", "hw.perflevel0.logicalcpu",
	"hw.perflevel1.name", "hw.perflevel1.physicalcpu", "hw.perflevel1.logicalcpu",
	"hw.optional.arm.AdvSIMD", "hw.optional.arm.FEAT_FP16", "hw.optional.arm.FEAT_DotProd", "hw.optional.arm.FEAT_I8MM",
	"hw.optional.arm.FEAT_BF16", "hw.optional.arm.FEAT_FHM", "hw.optional.arm.FEAT_SME", "hw.optional.arm.FEAT_SME2",
}

// parseSysctl parses `sysctl key1 key2 …` output ("key: value" per line).
func parseSysctl(text string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		m[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return m
}

func (e Env) sysctl() map[string]string {
	out, ok := e.run("sysctl", sysctlKeys...)
	if !ok {
		return map[string]string{}
	}
	return parseSysctl(out)
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func (e Env) probeOSDarwin() OS {
	sc := e.sysctl()
	rel, mach := sc["kern.osrelease"], sc["hw.machine"]
	if (rel == "" || mach == "") && e.Uname != nil {
		r, m := e.Uname()
		if rel == "" {
			rel = r
		}
		if mach == "" {
			mach = m
		}
	}
	o := OS{Family: "macos", Kernel: rel, KernelVersion: kernelVerRe.FindString(rel), Arch: mach, DistroID: "macos"}
	if out, ok := e.run("sw_vers", "-productVersion"); ok {
		if v := strings.TrimSpace(out); v != "" {
			o.DistroVersionID, o.DistroName = v, "macOS "+v
		}
	}
	if sc["kern.hv_vmm_present"] == "1" {
		o.Virtualization = "apple"
	}
	return o
}

// ---- system_profiler ----

type spHardware struct {
	SPHardwareDataType []struct {
		ChipType     string `json:"chip_type"`
		CPUType      string `json:"cpu_type"`
		MachineModel string `json:"machine_model"`
		MachineName  string `json:"machine_name"`
	} `json:"SPHardwareDataType"`
}

type spDisplays struct {
	SPDisplaysDataType []struct {
		Name   string `json:"_name"`
		Model  string `json:"sppci_model"`
		Vendor string `json:"spdisplays_vendor"`
		Bus    string `json:"sppci_bus"`
		Cores  string `json:"sppci_cores"`
		VRAM   string `json:"spdisplays_vram"`
		Metal  string `json:"spdisplays_mtlgpufamilysupport"`
	} `json:"SPDisplaysDataType"`
}

type macHardware struct{ Chip, ModelName, ModelID string }

func parseSPHardware(text string) macHardware {
	var v spHardware
	if json.Unmarshal([]byte(text), &v) != nil || len(v.SPHardwareDataType) == 0 {
		return macHardware{}
	}
	h := v.SPHardwareDataType[0]
	return macHardware{Chip: h.ChipType, ModelName: h.MachineName, ModelID: h.MachineModel}
}

// macChassis classes a Mac by its marketing name ("MacBook Pro", "Mac mini", "iMac"); empty when unknown.
func macChassis(name string) string {
	n := strings.ToLower(name)
	switch {
	case n == "":
		return ""
	case strings.Contains(n, "macbook"):
		return "laptop"
	case strings.Contains(n, "imac"), strings.HasPrefix(n, "mac"):
		return "desktop"
	}
	return ""
}

func (e Env) probeDeviceDarwin() Device {
	sc := e.sysctl()
	d := Device{Vendor: "Apple", Board: sc["hw.model"]}
	if out, ok := e.run("system_profiler", "-json", "SPHardwareDataType"); ok {
		h := parseSPHardware(out)
		d.Product = h.ModelName
		if d.Board == "" {
			d.Board = h.ModelID
		}
		if strings.HasPrefix(h.Chip, "Apple") { // Intel Macs have no chip_type
			d.SoC = h.Chip
		}
	}
	d.Chassis = macChassis(d.Product)
	if d.Chassis == "" && strings.HasPrefix(d.Board, "MacBook") { // Intel model identifiers: "MacBookPro16,1"
		d.Chassis = "laptop"
	}
	if d.SoC == "" && strings.HasPrefix(sc["machdep.cpu.brand_string"], "Apple") {
		d.SoC = sc["machdep.cpu.brand_string"]
	}
	return d
}

// ---- CPU ----

// armDarwinISA maps hw.optional.arm.* keys to the vocabulary (DEVICE_PROBE.md).
var armDarwinISA = []struct{ key, name string }{
	{"AdvSIMD", "neon"}, {"FEAT_FP16", "fp16"}, {"FEAT_DotProd", "dotprod"}, {"FEAT_I8MM", "i8mm"},
	{"FEAT_BF16", "bf16"}, {"FEAT_FHM", "fhm"}, {"FEAT_SME", "sme"}, {"FEAT_SME2", "sme2"},
}

// x86DarwinISA maps machdep.cpu.features / leaf7_features words to the vocabulary.
var x86DarwinISA = []struct{ word, name string }{
	{"SSE4.2", "sse4.2"}, {"AVX1.0", "avx"}, {"AVX2", "avx2"}, {"FMA", "fma"}, {"F16C", "f16c"},
	{"AVX512F", "avx512f"}, {"AVX512BW", "avx512bw"}, {"AVX512DQ", "avx512dq"}, {"AVX512VL", "avx512vl"},
	{"AVX512CD", "avx512cd"}, {"AVX512VBMI", "avx512vbmi"},
}

func darwinISA(sc map[string]string) []string {
	isa := []string{}
	for _, a := range armDarwinISA {
		if sc["hw.optional.arm."+a.key] == "1" {
			isa = append(isa, a.name)
		}
	}
	if len(isa) > 0 {
		return isa
	}
	words := map[string]bool{}
	for _, w := range strings.Fields(sc["machdep.cpu.features"] + " " + sc["machdep.cpu.leaf7_features"]) {
		words[w] = true
	}
	for _, x := range x86DarwinISA {
		if words[x.word] {
			isa = append(isa, x.name)
		}
	}
	return isa
}

func (e Env) probeCPUDarwin(arch string) CPU {
	sc := e.sysctl()
	c := CPU{Arch: arch, Model: sc["machdep.cpu.brand_string"], Cores: atoi(sc["hw.physicalcpu"]), Threads: atoi(sc["hw.logicalcpu"]),
		ISA: darwinISA(sc)}
	switch {
	case strings.HasPrefix(c.Model, "Apple"):
		c.Vendor = "Apple"
	case sc["machdep.cpu.vendor"] != "":
		c.Vendor = sc["machdep.cpu.vendor"]
	}
	if c.Cores > 0 {
		c.Sockets = 1
	}
	// Apple silicon performance levels: perflevel0 is the fastest ("Performance"), perflevel1 the next ("Efficiency").
	if atoi(sc["hw.nperflevels"]) > 1 {
		for _, l := range []string{"hw.perflevel0", "hw.perflevel1"} {
			cl := CPUCluster{Model: c.Model, Threads: atoi(sc[l+".logicalcpu"])}
			switch strings.ToLower(sc[l+".name"]) {
			case "performance", "super":
				cl.Type = "performance"
			case "efficiency":
				cl.Type = "efficiency"
			}
			if cl.Threads > 0 {
				c.Clusters = append(c.Clusters, cl)
			}
		}
	}
	return c
}

// ---- memory ----

var vmStatPage = regexp.MustCompile(`page size of (\d+) bytes`)

// parseVMStat returns the page size and the page counters of `vm_stat` ("Pages free:   41127.").
func parseVMStat(text string) (pageSize int64, pages map[string]int64) {
	pages = map[string]int64{}
	if m := vmStatPage.FindStringSubmatch(text); m != nil {
		pageSize, _ = strconv.ParseInt(m[1], 10, 64)
	}
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || !strings.HasPrefix(k, "Pages ") {
			continue
		}
		if n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), "."), 10, 64); err == nil {
			pages[strings.TrimPrefix(k, "Pages ")] = n
		}
	}
	return pageSize, pages
}

var swapRe = regexp.MustCompile(`(total|free) = ([0-9.]+)([MG])`)

// parseSwapUsage reads `sysctl vm.swapusage` ("total = 2048.00M  used = 1024.00M  free = 1024.00M  (encrypted)").
func parseSwapUsage(text string) (totalMB, freeMB int) {
	for _, m := range swapRe.FindAllStringSubmatch(text, -1) {
		f, _ := strconv.ParseFloat(m[2], 64)
		if m[3] == "G" {
			f *= 1024
		}
		if m[1] == "total" {
			totalMB = int(f)
		} else {
			freeMB = int(f)
		}
	}
	return totalMB, freeMB
}

func (e Env) probeMemoryDarwin() Memory {
	var mem Memory
	out, _ := e.run("sysctl", "hw.memsize", "hw.pagesize", "vm.swapusage")
	sc := parseSysctl(out)
	if n, err := strconv.ParseInt(sc["hw.memsize"], 10, 64); err == nil {
		mem.TotalMB = int(n >> 20)
	}
	mem.SwapTotalMB, mem.SwapFreeMB = parseSwapUsage(sc["vm.swapusage"])
	if out, ok := e.run("vm_stat"); ok {
		ps, pages := parseVMStat(out)
		if ps == 0 {
			ps, _ = strconv.ParseInt(sc["hw.pagesize"], 10, 64)
		}
		// free + inactive + speculative: what can be handed out without swapping
		mem.AvailableMB = int((pages["free"] + pages["inactive"] + pages["speculative"]) * ps >> 20)
	}
	return mem
}

// ---- GPU / Metal ----

func gpuVendorDarwin(v string) string {
	l := strings.ToLower(v)
	for _, n := range []string{"apple", "amd", "intel", "nvidia"} {
		if strings.Contains(l, n) {
			return n
		}
	}
	return "other"
}

// parseVRAM reads "8 GB" / "1536 MB".
func parseVRAM(s string) int {
	f := strings.Fields(s)
	if len(f) != 2 {
		return 0
	}
	n, err := strconv.Atoi(f[0])
	if err != nil {
		return 0
	}
	if strings.EqualFold(f[1], "GB") {
		return n * 1024
	}
	return n
}

// parseSPDisplays returns the GPUs of SPDisplaysDataType.
// Attached monitors (names, ids) are deliberately not decoded.
func parseSPDisplays(text string) []GPU {
	var v spDisplays
	if json.Unmarshal([]byte(text), &v) != nil {
		return nil
	}
	var gpus []GPU
	for _, d := range v.SPDisplaysDataType {
		name := d.Model
		if name == "" {
			name = d.Name
		}
		g := GPU{Vendor: gpuVendorDarwin(d.Vendor), Name: name, Kind: "unknown", Accessible: true, Cores: atoi(d.Cores),
			VRAMMB: parseVRAM(d.VRAM)}
		switch d.Bus {
		case "spdisplays_builtin":
			g.Kind = "integrated"
		case "spdisplays_pcie", "spdisplays_egpu":
			g.Kind = "discrete"
		}
		if g.Vendor == "apple" {
			g.Kind, g.Unified = "integrated", true
		}
		g.Metal = strings.TrimPrefix(d.Metal, "spdisplays_")
		gpus = append(gpus, g)
	}
	return gpus
}

func (e Env) probeGPUsDarwin() []GPU {
	out, ok := e.run("system_profiler", "-json", "SPDisplaysDataType")
	if !ok {
		return []GPU{}
	}
	g := parseSPDisplays(out)
	if g == nil {
		g = []GPU{}
	}
	return g
}

func (e Env) probeComputeDarwin(gpus []GPU) Compute {
	var c Compute
	if len(gpus) == 0 {
		return c
	}
	m := &API{Present: true, Usable: true, Via: "system_profiler", Version: gpus[0].Metal}
	for _, g := range gpus {
		ad := APIDevice{Name: g.Name, Type: "integrated-gpu"}
		if g.Kind == "discrete" {
			ad.Type = "discrete-gpu"
		}
		m.Devices = append(m.Devices, ad)
		if g.Unified {
			m.Notes = "unified memory: the GPU shares system RAM"
		}
	}
	c.Metal = m
	return c
}

// ---- power ----

var pctRe = regexp.MustCompile(`(\d+)%`)

// parsePmsetBatt reads `pmset -g batt`: "Now drawing from 'AC Power'" and " -InternalBattery-0 (id=…) 100%; charged; …".
// The battery id is not kept.
func parsePmsetBatt(text string) Power {
	p := Power{Source: "unknown"}
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.Contains(line, "'AC Power'"):
			p.Source = "ac"
		case strings.Contains(line, "'Battery Power'"), strings.Contains(line, "'UPS Power'"):
			p.Source = "battery"
		case strings.Contains(line, "InternalBattery"):
			p.BatteryPresent = true
			if m := pctRe.FindStringSubmatch(line); m != nil {
				if v, _ := strconv.Atoi(m[1]); v >= 0 && v <= 100 {
					p.BatteryPercent = &v
				}
			}
		}
	}
	return p
}

func (e Env) probePowerDarwin() Power {
	out, ok := e.run("pmset", "-g", "batt")
	if !ok {
		return Power{Source: "unknown"}
	}
	return parsePmsetBatt(out)
}
