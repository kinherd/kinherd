// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// x86ISA maps /proc/cpuinfo flags to the ISA vocabulary (DEVICE_PROBE.md). Only AI-relevant extensions are kept.
var x86ISA = []struct{ flag, name string }{
	{"sse4_2", "sse4.2"}, {"avx", "avx"}, {"avx2", "avx2"}, {"fma", "fma"}, {"f16c", "f16c"},
	{"avx_vnni", "avx-vnni"}, {"avx_vnni_int8", "avx-vnni-int8"}, {"avx_ifma", "avx-ifma"},
	{"avx512f", "avx512f"}, {"avx512bw", "avx512bw"}, {"avx512dq", "avx512dq"}, {"avx512vl", "avx512vl"},
	{"avx512cd", "avx512cd"}, {"avx512vbmi", "avx512vbmi"}, {"avx512_vnni", "avx512-vnni"}, {"avx512_bf16", "avx512-bf16"},
	{"avx512_fp16", "avx512-fp16"}, {"avx10", "avx10"},
	{"amx_tile", "amx-tile"}, {"amx_int8", "amx-int8"}, {"amx_bf16", "amx-bf16"}, {"amx_fp16", "amx-fp16"},
}

// armISA maps arm64 hwcaps (/proc/cpuinfo "Features") to the vocabulary. armv7 "neon" is NEON too.
var armISA = []struct {
	flags []string
	name  string
}{
	{[]string{"asimd", "neon"}, "neon"},
	{[]string{"asimdhp"}, "fp16"}, // half-precision NEON arithmetic (fphp is scalar only)
	{[]string{"asimddp"}, "dotprod"},
	{[]string{"i8mm"}, "i8mm"},
	{[]string{"bf16"}, "bf16"},
	{[]string{"asimdfhm"}, "fhm"},
	{[]string{"sve"}, "sve"},
	{[]string{"sve2"}, "sve2"},
	{[]string{"sme"}, "sme"},
	{[]string{"sme2"}, "sme2"},
}

// armParts names ARM-designed cores by CPU part (implementer 0x41) and a few others.
var armParts = map[string]string{
	"0x41/0xd03": "Cortex-A53", "0x41/0xd04": "Cortex-A35", "0x41/0xd05": "Cortex-A55", "0x41/0xd07": "Cortex-A57",
	"0x41/0xd08": "Cortex-A72", "0x41/0xd09": "Cortex-A73", "0x41/0xd0a": "Cortex-A75", "0x41/0xd0b": "Cortex-A76",
	"0x41/0xd0c": "Neoverse-N1", "0x41/0xd0d": "Cortex-A77", "0x41/0xd40": "Neoverse-V1", "0x41/0xd41": "Cortex-A78",
	"0x41/0xd44": "Cortex-X1", "0x41/0xd46": "Cortex-A510", "0x41/0xd47": "Cortex-A710", "0x41/0xd48": "Cortex-X2",
	"0x41/0xd49": "Neoverse-N2", "0x41/0xd4b": "Cortex-A78C", "0x41/0xd4d": "Cortex-A715", "0x41/0xd4e": "Cortex-X3",
	"0x41/0xd4f": "Neoverse-V2", "0x41/0xd80": "Cortex-A520", "0x41/0xd81": "Cortex-A720", "0x41/0xd82": "Cortex-X4",
	"0x41/0xd87": "Cortex-A725", "0x41/0xd85": "Cortex-X925", "0x41/0xc07": "Cortex-A7", "0x41/0xc0d": "Cortex-A12",
	"0x41/0xc0f": "Cortex-A15", "0x41/0xc0e": "Cortex-A17", "0x41/0xc09": "Cortex-A9",
	"0x61/0x022": "Apple Icestorm (M1)", "0x61/0x023": "Apple Firestorm (M1)", "0x61/0x032": "Apple Blizzard (M2)",
	"0x61/0x033": "Apple Avalanche (M2)", "0x51/0x001": "Qualcomm Oryon", "0xc0/0xac3": "Ampere-1",
}

var armVendors = map[string]string{"0x41": "ARM", "0x42": "Broadcom", "0x43": "Cavium", "0x48": "HiSilicon", "0x4e": "NVIDIA",
	"0x51": "Qualcomm", "0x53": "Samsung", "0x61": "Apple", "0x6d": "Microsoft", "0xc0": "Ampere"}

type cpuinfoEntry struct {
	proc                             int
	vendor, model, implementer, part string
	physID, coreID                   string
	flags                            map[string]bool
}

// parseCPUInfo reads /proc/cpuinfo blocks (x86 and ARM layouts).
func parseCPUInfo(text string) (entries []cpuinfoEntry, global map[string]string) {
	global = map[string]string{}
	var cur *cpuinfoEntry
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch strings.ToLower(k) {
		case "processor":
			n, err := strconv.Atoi(v)
			if err != nil { // armv7 "Processor : ARMv7 Processor rev 3 (v7l)"
				global["processor"] = v
				continue
			}
			entries = append(entries, cpuinfoEntry{proc: n, flags: map[string]bool{}})
			cur = &entries[len(entries)-1]
			continue
		}
		if cur == nil {
			global[strings.ToLower(k)] = v
			continue
		}
		switch strings.ToLower(k) {
		case "vendor_id":
			cur.vendor = v
		case "model name":
			cur.model = v
		case "cpu implementer":
			cur.implementer = strings.ToLower(v)
		case "cpu part":
			cur.part = strings.ToLower(v)
		case "physical id":
			cur.physID = v
		case "core id":
			cur.coreID = v
		case "flags", "features":
			for _, f := range strings.Fields(v) {
				cur.flags[f] = true
			}
		case "hardware", "revision", "serial", "model":
			// Raspberry Pi style trailer lines; "Serial" is never kept.
			if strings.ToLower(k) == "hardware" || strings.ToLower(k) == "model" {
				global[strings.ToLower(k)] = v
			}
		}
	}
	return entries, global
}

// parseLscpu reads `lscpu` "Key: value" output.
func parseLscpu(text string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if _, dup := m[k]; !dup { // first occurrence (hybrid CPUs repeat "Model name" per core type)
			m[k] = strings.TrimSpace(v)
		}
	}
	return m
}

// parseCPUList parses "0-3,8,10-11".
func parseCPUList(s string) []int {
	var out []int
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		if part == "" {
			continue
		}
		a, b, isRange := strings.Cut(part, "-")
		lo, err1 := strconv.Atoi(strings.TrimSpace(a))
		hi := lo
		var err2 error
		if isRange {
			hi, err2 = strconv.Atoi(strings.TrimSpace(b))
		}
		if err1 != nil || err2 != nil || hi < lo || hi-lo > 4096 {
			continue
		}
		for i := lo; i <= hi; i++ {
			out = append(out, i)
		}
	}
	return out
}

func isaOf(arch string, flags map[string]bool) []string {
	out := []string{}
	if isX86(arch) {
		for _, f := range x86ISA {
			if flags[f.flag] {
				out = append(out, f.name)
			}
		}
		return out
	}
	for _, f := range armISA {
		for _, fl := range f.flags {
			if flags[fl] {
				out = append(out, f.name)
				break
			}
		}
	}
	return out
}

func isX86(arch string) bool {
	return arch == "x86_64" || arch == "amd64" || arch == "i686" || arch == "i386"
}

func armName(impl, part string) string {
	if n, ok := armParts[impl+"/"+part]; ok {
		return n
	}
	if impl == "" && part == "" {
		return ""
	}
	v := armVendors[impl]
	if v == "" {
		v = "implementer " + impl
	}
	return fmt.Sprintf("%s part %s", v, part)
}

func (e Env) probeCPU(arch string) CPU {
	if e.darwin() {
		return e.probeCPUDarwin(arch)
	}
	c := CPU{Arch: arch, ISA: []string{}}
	entries, global := parseCPUInfo(e.read("/proc/cpuinfo"))
	lscpu := map[string]string{}
	if out, ok := e.run("lscpu"); ok {
		lscpu = parseLscpu(out)
	}

	online := parseCPUList(e.read("/sys/devices/system/cpu/online"))
	if len(online) == 0 {
		for _, en := range entries {
			online = append(online, en.proc)
		}
	}
	c.Threads = len(online)

	byProc := map[int]cpuinfoEntry{}
	flags := map[string]bool{}
	for i, en := range entries {
		byProc[en.proc] = en
		if i == 0 {
			for f := range en.flags {
				flags[f] = true
			}
		} else { // intersection: an extension counts only if every core has it
			for f := range flags {
				if !en.flags[f] {
					delete(flags, f)
				}
			}
		}
	}
	c.ISA = isaOf(arch, flags)

	// identity
	if len(entries) > 0 {
		c.Vendor = entries[0].vendor
		c.Model = entries[0].model
		if c.Vendor == "" && entries[0].implementer != "" {
			c.Vendor = armVendors[entries[0].implementer]
		}
	}
	if m := lscpu["Model name"]; c.Model == "" && m != "-" { // lscpu prints "-" for unknown parts
		c.Model = m
	}
	if c.Model == "" && len(entries) > 0 {
		c.Model = armName(entries[0].implementer, entries[0].part)
	}
	if c.Model == "" {
		c.Model = global["processor"] // armv7 without parts
	}
	if c.Vendor == "" {
		c.Vendor = lscpu["Vendor ID"]
	}

	// topology
	type coreKey struct{ pkg, core string }
	cores := map[coreKey]bool{}
	pkgs := map[string]bool{}
	for _, n := range online {
		base := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/", n)
		pkg := e.read(base + "physical_package_id")
		core := e.read(base + "core_id")
		if pkg == "" && core == "" {
			en := byProc[n]
			pkg, core = en.physID, en.coreID
		}
		if pkg == "" && core == "" {
			core = strconv.Itoa(n)
		}
		cl := e.read(base + "cluster_id")
		cores[coreKey{pkg, cl + "/" + core}] = true
		pkgs[pkg] = true
	}
	c.Cores = len(cores)
	c.Sockets = len(pkgs)
	if s, err := strconv.Atoi(lscpu["Socket(s)"]); err == nil && s > 0 {
		c.Sockets = s
	}

	// clusters and frequencies
	perf := map[int]bool{}
	eff := map[int]bool{}
	for _, n := range parseCPUList(e.read("/sys/devices/cpu_core/cpus")) {
		perf[n] = true
	}
	for _, n := range parseCPUList(e.read("/sys/devices/cpu_atom/cpus")) {
		eff[n] = true
	}
	type clKey struct {
		model, typ string
		max        int
	}
	groups := map[clKey]int{}
	var order []clKey
	for _, n := range online {
		base := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cpufreq/", n)
		maxK, _ := e.readInt(base + "cpuinfo_max_freq")
		minK, okMin := e.readInt(base + "cpuinfo_min_freq")
		mx := int(maxK / 1000)
		if mx > c.MaxMHz {
			c.MaxMHz = mx
		}
		if okMin && minK > 0 && (c.MinMHz == 0 || int(minK/1000) < c.MinMHz) {
			c.MinMHz = int(minK / 1000)
		}
		en := byProc[n]
		model := en.model
		if model == "" {
			model = armName(en.implementer, en.part)
		}
		if model == "" {
			model = c.Model
		}
		typ := ""
		if perf[n] {
			typ = "performance"
		} else if eff[n] {
			typ = "efficiency"
		}
		k := clKey{model, typ, mx}
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k]++
	}
	if len(order) > 1 || (len(order) == 1 && (order[0].max > 0 || order[0].typ != "")) {
		sort.SliceStable(order, func(i, j int) bool { return order[i].max > order[j].max })
		for _, k := range order {
			c.Clusters = append(c.Clusters, CPUCluster{Model: k.model, Threads: groups[k], MaxMHz: k.max, Type: k.typ})
		}
	}
	if c.MaxMHz == 0 {
		if f, err := strconv.ParseFloat(lscpu["CPU max MHz"], 64); err == nil {
			c.MaxMHz = int(f)
		}
		if f, err := strconv.ParseFloat(lscpu["CPU min MHz"], 64); err == nil {
			c.MinMHz = int(f)
		}
	}
	c.Governor = e.read("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor")
	c.CacheKB = e.probeCaches(online)
	return c
}

func (e Env) probeCaches(online []int) *CacheKB {
	seen := map[string]bool{}
	var ck CacheKB
	for _, n := range online {
		for _, idx := range e.glob(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cache/index*", n)) {
			level := e.read(idx + "/level")
			typ := e.read(idx + "/type")
			shared := e.read(idx + "/shared_cpu_list")
			if shared == "" {
				shared = strconv.Itoa(n)
			}
			key := level + "/" + typ + "/" + shared
			if seen[key] {
				continue
			}
			seen[key] = true
			kb := parseSizeKB(e.read(idx + "/size"))
			switch {
			case level == "1" && typ == "Data":
				ck.L1d += kb
			case level == "2":
				ck.L2 += kb
			case level == "3":
				ck.L3 += kb
			}
		}
	}
	if ck == (CacheKB{}) {
		return nil
	}
	return &ck
}

// parseSizeKB parses "48K", "2048K", "12M".
func parseSizeKB(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	mul := 1
	switch s[len(s)-1] {
	case 'K', 'k':
		s = s[:len(s)-1]
	case 'M', 'm':
		mul, s = 1024, s[:len(s)-1]
	case 'G', 'g':
		mul, s = 1024*1024, s[:len(s)-1]
	default:
		n, err := strconv.Atoi(s) // bytes
		if err != nil {
			return 0
		}
		return n / 1024
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n * mul
}
