// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var kernelVerRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,3}`)

// parseOSRelease reads /etc/os-release KEY=value lines (values optionally quoted).
func parseOSRelease(text string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		if uq, err := strconv.Unquote(v); err == nil {
			v = uq
		} else {
			v = strings.Trim(v, `"'`)
		}
		m[k] = v
	}
	return m
}

func (e Env) probeOS() OS {
	if e.darwin() {
		return e.probeOSDarwin()
	}
	rel, mach := "", ""
	if e.Uname != nil {
		rel, mach = e.Uname()
	}
	o := OS{Family: "linux", Kernel: rel, KernelVersion: kernelVerRe.FindString(rel), Arch: mach}
	osr := e.read("/etc/os-release")
	if osr == "" {
		osr = e.read("/usr/lib/os-release")
	}
	m := parseOSRelease(osr)
	o.DistroID, o.DistroVersionID, o.DistroName = m["ID"], m["VERSION_ID"], m["PRETTY_NAME"]

	if out, ok := e.run("getconf", "GNU_LIBC_VERSION"); ok && strings.TrimSpace(out) != "" {
		o.Libc = strings.TrimSpace(out)
	} else if len(e.glob("/lib/ld-musl-*.so.1")) > 0 {
		o.Libc = "musl"
	}

	// container / virtualization: systemd-detect-virt when present (no root needed), else file heuristics
	if out, ok := e.run("systemd-detect-virt", "--container"); ok && clean(out) != "none" && clean(out) != "" {
		o.Container = clean(out)
	} else if e.exists("/.dockerenv") {
		o.Container = "docker"
	} else if e.exists("/run/.containerenv") {
		o.Container = "podman"
	} else if cg := e.read("/proc/1/cgroup"); strings.Contains(cg, "/docker/") || strings.Contains(cg, "/lxc/") {
		o.Container = map[bool]string{true: "docker", false: "lxc"}[strings.Contains(cg, "/docker/")]
	}
	if out, ok := e.run("systemd-detect-virt", "--vm"); ok && clean(out) != "none" && clean(out) != "" {
		o.Virtualization = clean(out)
	} else if strings.Contains(strings.ToLower(rel), "microsoft") {
		o.Virtualization = "wsl"
	} else {
		v := strings.ToLower(e.read("/sys/class/dmi/id/sys_vendor") + " " + e.read("/sys/class/dmi/id/product_name"))
		for _, s := range []struct{ k, n string }{{"qemu", "qemu"}, {"kvm", "kvm"}, {"vmware", "vmware"}, {"virtualbox", "oracle"},
			{"microsoft corporation virtual", "microsoft"}, {"xen", "xen"}, {"parallels", "parallels"}} {
			if strings.Contains(v, s.k) {
				o.Virtualization = s.n
				break
			}
		}
	}
	return o
}

func clean(s string) string { return strings.TrimSpace(s) }

// junkDMI are placeholder strings firmware vendors leave in DMI fields.
var junkDMI = []string{"to be filled", "default string", "system product name", "system manufacturer", "not specified",
	"not applicable", "o.e.m.", "none", "unknown", "type1productconfigid", "sku", "system version", "invalid"}

func junk(s string) bool {
	l := strings.ToLower(strings.TrimSpace(s))
	if l == "" || l == "0" || l == "1.0" || l == "x.x" {
		return true
	}
	for _, j := range junkDMI {
		if strings.Contains(l, j) {
			return true
		}
	}
	return false
}

// chassisTypes maps SMBIOS chassis type numbers to coarse classes.
func chassisClass(n int) string {
	switch n {
	case 8, 9, 10, 14, 31, 32:
		return "laptop"
	case 30:
		return "tablet"
	case 3, 4, 5, 6, 7, 13, 15, 16, 35, 36:
		return "desktop"
	case 17, 23, 25, 28, 29:
		return "server"
	case 33, 34:
		return "embedded"
	case 0:
		return ""
	}
	return "other"
}

func (e Env) probeDevice() Device {
	if e.darwin() {
		return e.probeDeviceDarwin()
	}
	var d Device
	vendor := e.read("/sys/class/dmi/id/sys_vendor")
	if !junk(vendor) {
		d.Vendor = vendor
		name := e.read("/sys/class/dmi/id/product_name")
		ver := e.read("/sys/class/dmi/id/product_version")
		fam := e.read("/sys/class/dmi/id/product_family")
		switch {
		case strings.EqualFold(vendor, "LENOVO") && !junk(ver): // product_name is the machine type ("21HM004GUS")
			d.Product = ver
		case !junk(name):
			d.Product = name
		case !junk(fam):
			d.Product = fam
		}
		if b := e.read("/sys/class/dmi/id/board_name"); !junk(b) {
			d.Board = b
		}
		if n, ok := e.readInt("/sys/class/dmi/id/chassis_type"); ok {
			d.Chassis = chassisClass(int(n))
		}
	}
	// device tree (ARM boards). serial-number and similar nodes are never read.
	model := e.read("/proc/device-tree/model")
	if model == "" {
		model = e.read("/sys/firmware/devicetree/base/model")
	}
	compat := e.read("/proc/device-tree/compatible")
	if compat == "" {
		compat = e.read("/sys/firmware/devicetree/base/compatible")
	}
	if model != "" && d.Product == "" {
		d.Product = model
		switch {
		case strings.HasPrefix(model, "Raspberry Pi"):
			d.Vendor = "Raspberry Pi"
		default:
			d.Vendor, _, _ = strings.Cut(model, " ")
		}
		if d.Chassis == "" {
			d.Chassis = "embedded"
		}
	}
	if compat != "" {
		parts := strings.FieldsFunc(compat, func(r rune) bool { return r == 0 || r == '\n' })
		if len(parts) > 0 {
			d.SoC = parts[len(parts)-1] // most generic entry: the SoC ("brcm,bcm2712")
		}
	}
	return d
}

// parseMeminfo returns /proc/meminfo values in kB.
func parseMeminfo(text string) map[string]int64 {
	m := map[string]int64{}
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		if err == nil {
			m[strings.TrimSpace(k)] = n
		}
	}
	return m
}

func (e Env) probeMemory() Memory {
	if e.darwin() {
		return e.probeMemoryDarwin()
	}
	m := parseMeminfo(e.read("/proc/meminfo"))
	mem := Memory{TotalMB: int(m["MemTotal"] / 1024), AvailableMB: int(m["MemAvailable"] / 1024),
		SwapTotalMB: int(m["SwapTotal"] / 1024), SwapFreeMB: int(m["SwapFree"] / 1024)}
	if _, ok := m["MemAvailable"]; !ok { // kernels before 3.14
		mem.AvailableMB = int((m["MemFree"] + m["Buffers"] + m["Cached"]) / 1024)
	}
	mem.CgroupLimitMB = e.cgroupLimitMB()
	return mem
}

// cgroupLimitMB is the tightest memory.max on the path from this process's cgroup (v2) to the root, 0 = none.
func (e Env) cgroupLimitMB() int {
	cg := ""
	for _, line := range strings.Split(e.read("/proc/self/cgroup"), "\n") {
		if strings.HasPrefix(line, "0::") {
			cg = strings.TrimPrefix(line, "0::")
		}
	}
	if cg == "" {
		return 0
	}
	best := 0
	for p := cg; ; p = filepath.Dir(p) {
		if v := e.read(filepath.Join("/sys/fs/cgroup", p, "memory.max")); v != "" && v != "max" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				if mb := int(n / (1 << 20)); best == 0 || mb < best {
					best = mb
				}
			}
		}
		if p == "/" || p == "." || p == "" {
			break
		}
	}
	return best
}

func (e Env) probeStorage() (Storage, string) {
	var s Storage
	if e.Statfs == nil || e.DataDir == "" {
		return s, "storage: no data directory"
	}
	free, total, err := e.Statfs(e.DataDir)
	if err != nil {
		return s, "storage: " + err.Error()
	}
	s.DataDirFreeMB, s.DataDirTotalMB = int(free>>20), int(total>>20)
	if e.darwin() { // no /proc/self/mountinfo
		return s, ""
	}
	s.FSType = fsTypeFor(e.read("/proc/self/mountinfo"), e.DataDir)
	return s, ""
}

// fsTypeFor finds the file system type of the longest mount point containing dir in /proc/self/mountinfo.
func fsTypeFor(mountinfo, dir string) string {
	best, typ := -1, ""
	for _, line := range strings.Split(mountinfo, "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		f := strings.Fields(pre)
		g := strings.Fields(post)
		if len(f) < 5 || len(g) < 1 {
			continue
		}
		mp := unescapeMount(f[4])
		if (dir == mp || strings.HasPrefix(dir, strings.TrimSuffix(mp, "/")+"/") || mp == "/") && len(mp) > best {
			best, typ = len(mp), g[0]
		}
	}
	return typ
}

func unescapeMount(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

func (e Env) probePower() Power {
	if e.darwin() {
		return e.probePowerDarwin()
	}
	p := Power{Source: "unknown"}
	ac, sawMains := false, false
	var pct []int
	discharging := false
	for _, dir := range e.glob("/sys/class/power_supply/*") {
		typ := e.read(dir + "/type")
		if strings.EqualFold(e.read(dir+"/scope"), "device") { // a mouse or headset battery
			continue
		}
		switch typ {
		case "Mains", "USB", "USB_C", "USB_PD", "USB_PD_DRP", "Wireless":
			sawMains = true
			if n, ok := e.readInt(dir + "/online"); ok && n == 1 {
				ac = true
			}
		case "Battery":
			if n, ok := e.readInt(dir + "/present"); ok && n == 0 {
				continue
			}
			p.BatteryPresent = true
			if n, ok := e.readInt(dir + "/capacity"); ok && n >= 0 && n <= 100 {
				pct = append(pct, int(n))
			}
			if strings.EqualFold(e.read(dir+"/status"), "Discharging") {
				discharging = true
			}
		}
	}
	switch {
	case ac:
		p.Source = "ac"
	case p.BatteryPresent && (discharging || sawMains):
		p.Source = "battery"
	case p.BatteryPresent:
		p.Source = "ac" // no mains supply reported, but the battery is charging, full or held ("Not charging")
	case sawMains:
		p.Source = "battery" // a mains supply that is offline and no battery: odd, but not AC
	}
	if len(pct) > 0 {
		sum := 0
		for _, v := range pct {
			sum += v
		}
		v := sum / len(pct)
		p.BatteryPercent = &v
	}
	p.Profile = e.read("/sys/firmware/acpi/platform_profile")
	return p
}

func (e Env) probeThermal() Thermal {
	if e.darwin() {
		return Thermal{} // no unprivileged temperature source
	}
	var t Thermal
	for _, z := range e.glob("/sys/class/thermal/thermal_zone*") {
		milli, ok := e.readInt(z + "/temp")
		if !ok {
			continue
		}
		c := float64(milli) / 1000
		if c < -40 || c > 150 {
			continue
		}
		typ := e.read(z + "/type")
		t.Zones = append(t.Zones, ThermalZone{Type: typ, TempC: math.Round(c*10) / 10})
		if c > t.MaxTempC {
			t.MaxTempC = math.Round(c*10) / 10
		}
	}
	sort.SliceStable(t.Zones, func(i, j int) bool { return t.Zones[i].Type < t.Zones[j].Type })
	return t
}
