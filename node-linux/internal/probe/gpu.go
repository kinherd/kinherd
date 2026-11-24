// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"path"
	"regexp"
	"strconv"
	"strings"
)

var pciVendors = map[string]string{"0x8086": "intel", "0x1002": "amd", "0x1022": "amd", "0x10de": "nvidia", "0x13b5": "arm",
	"0x5143": "qualcomm", "0x14e4": "broadcom", "0x106b": "apple", "0x1af4": "virtio", "0x15ad": "vmware", "0x1234": "qemu", "0x1414": "microsoft"}

var platformDrivers = map[string]string{"v3d": "broadcom", "vc4": "broadcom", "panfrost": "arm", "panthor": "arm", "lima": "arm",
	"msm": "qualcomm", "msm_drm": "qualcomm", "etnaviv": "vivante", "asahi": "apple", "tegra": "nvidia", "nouveau": "nvidia",
	"mali": "arm", "pvrsrvkm": "imagination", "powervr": "imagination", "virtio_gpu": "virtio", "virtio-pci": "virtio"}

func uevent(text string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			m[k] = v
		}
	}
	return m
}

// lspciEntry is one line of `lspci -mm -nn`.
type lspciEntry struct{ class, vendor, device string }

var bracketID = regexp.MustCompile(`\s*\[([0-9a-fA-F]{4})\]$`)

// parseLspci parses `lspci -mm -nn` output: slot "Class [0300]" "Vendor [8086]" "Device [46a6]" … keyed by slot
// ("00:02.0", also with the domain "0000:00:02.0").
func parseLspci(text string) map[string]lspciEntry {
	out := map[string]lspciEntry{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		slot, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		var q []string
		for {
			i := strings.IndexByte(rest, '"')
			if i < 0 {
				break
			}
			j := strings.IndexByte(rest[i+1:], '"')
			if j < 0 {
				break
			}
			q = append(q, rest[i+1:i+1+j])
			rest = rest[i+1+j+1:]
		}
		if len(q) < 3 {
			continue
		}
		strip := func(s string) string { return strings.TrimSpace(bracketID.ReplaceAllString(s, "")) }
		e := lspciEntry{class: strip(q[0]), vendor: strip(q[1]), device: strip(q[2])}
		out[slot] = e
		if strings.Count(slot, ":") == 1 {
			out["0000:"+slot] = e
		}
	}
	return out
}

var vkGPURe = regexp.MustCompile(`^GPU[0-9]+:$`)

var cardRe = regexp.MustCompile(`^card[0-9]+$`)

func (e Env) probeGPUs() []GPU {
	if e.darwin() {
		return e.probeGPUsDarwin()
	}
	var lspci map[string]lspciEntry
	gpus := []GPU{}
	for _, card := range e.list("/sys/class/drm") {
		if !cardRe.MatchString(card) {
			continue
		}
		dev := "/sys/class/drm/" + card + "/device"
		ue := uevent(e.read(dev + "/uevent"))
		g := GPU{Kind: "unknown", Driver: ue["DRIVER"]}
		g.VendorID, g.DeviceID = strings.ToLower(e.read(dev+"/vendor")), strings.ToLower(e.read(dev+"/device"))
		slot := ue["PCI_SLOT_NAME"]
		if g.VendorID != "" {
			g.Vendor = pciVendors[g.VendorID]
		} else if v := platformDrivers[g.Driver]; v != "" {
			g.Vendor = v
		}
		if g.Vendor == "" {
			g.Vendor = "other"
		}
		if slot != "" {
			if lspci == nil {
				lspci = map[string]lspciEntry{}
				if out, ok := e.run("lspci", "-mm", "-nn"); ok {
					lspci = parseLspci(out)
				}
			}
			if le, ok := lspci[slot]; ok {
				g.Name = le.device
			}
			// integrated GPUs sit on the root bus 00 (Intel iGPU, AMD APU); a discrete card is behind a bridge
			bus := slot
			if strings.Count(bus, ":") == 2 {
				bus = bus[strings.IndexByte(bus, ':')+1:]
			}
			switch {
			case g.Vendor == "nvidia":
				g.Kind = "discrete"
			case strings.HasPrefix(bus, "00:"):
				g.Kind = "integrated"
			case g.Vendor == "intel" || g.Vendor == "amd":
				g.Kind = "discrete"
			}
		} else {
			if g.Vendor != "other" && g.Vendor != "virtio" {
				g.Kind = "integrated" // SoC GPU on a platform bus
			}
			if g.Name == "" {
				if c := strings.FieldsFunc(e.read(dev+"/of_node/compatible"), func(r rune) bool { return r == 0 }); len(c) > 0 {
					g.Name = c[0]
				}
			}
		}
		if g.Name == "" {
			g.Name = g.Driver
		}
		if n, ok := e.readInt(dev + "/mem_info_vram_total"); ok && n > 0 { // amdgpu
			g.VRAMMB = int(n >> 20)
			if g.VRAMMB >= 2048 && g.Kind == "unknown" {
				g.Kind = "discrete"
			}
		}
		for _, r := range e.list(dev + "/drm") {
			if strings.HasPrefix(r, "renderD") {
				g.RenderNode = true
				if e.access("/dev/dri/" + r) {
					g.Accessible = true
				}
			}
		}
		// display-only KMS devices (vc4 display controller, simpledrm, efifb) have no render node: not compute
		if !g.RenderNode {
			continue
		}
		gpus = append(gpus, g)
	}
	return gpus
}

func (e Env) probeNPUs() []NPU {
	if e.darwin() {
		return []NPU{}
	}
	npus := []NPU{}
	for _, a := range e.list("/sys/class/accel") {
		if !strings.HasPrefix(a, "accel") {
			continue
		}
		dev := "/sys/class/accel/" + a + "/device"
		ue := uevent(e.read(dev + "/uevent"))
		n := NPU{Driver: ue["DRIVER"], VendorID: strings.ToLower(e.read(dev + "/vendor")), DeviceID: strings.ToLower(e.read(dev + "/device"))}
		n.Accessible = e.access("/dev/accel/" + a)
		npus = append(npus, n)
	}
	return npus
}

// ---- compute APIs ----

// parseVulkanSummary parses `vulkaninfo --summary` (GPU0: … deviceName = …).
func parseVulkanSummary(text string) (version string, devs []APIDevice) {
	var cur *APIDevice
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "Vulkan Instance Version:") {
			version = strings.TrimSpace(strings.TrimPrefix(t, "Vulkan Instance Version:"))
		}
		if vkGPURe.MatchString(t) {
			devs = append(devs, APIDevice{})
			cur = &devs[len(devs)-1]
			continue
		}
		if cur == nil {
			continue
		}
		k, v, ok := strings.Cut(t, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "deviceName":
			cur.Name = v
		case "apiVersion":
			cur.APIVersion = strings.Fields(v + " ")[0]
		case "deviceType":
			cur.Type = map[string]string{"PHYSICAL_DEVICE_TYPE_INTEGRATED_GPU": "integrated-gpu", "PHYSICAL_DEVICE_TYPE_DISCRETE_GPU": "discrete-gpu",
				"PHYSICAL_DEVICE_TYPE_CPU": "cpu", "PHYSICAL_DEVICE_TYPE_VIRTUAL_GPU": "virtual-gpu"}[v]
			if cur.Type == "" {
				cur.Type = "other"
			}
		}
	}
	return version, devs
}

// parseClinfoList parses `clinfo -l`: "Platform #0: Intel(R) OpenCL Graphics" / " `-- Device #0: Intel(R) Graphics".
func parseClinfoList(text string) (platforms []string, devs []APIDevice) {
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "Platform #") {
			if _, v, ok := strings.Cut(t, ": "); ok {
				platforms = append(platforms, v)
			}
		} else if i := strings.Index(t, "Device #"); i >= 0 {
			if _, v, ok := strings.Cut(t[i:], ": "); ok {
				devs = append(devs, APIDevice{Name: v})
			}
		}
	}
	return platforms, devs
}

// parseNvidiaSmi parses `nvidia-smi --query-gpu=name,memory.total,driver_version,compute_cap --format=csv,noheader,nounits`.
func parseNvidiaSmi(text string) (driver string, devs []APIDevice) {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Split(line, ",")
		if len(f) < 3 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		d := APIDevice{Name: f[0], Type: "discrete-gpu"}
		if n, err := strconv.Atoi(f[1]); err == nil {
			d.MemoryMB = n
		}
		driver = f[2]
		if len(f) > 3 && f[3] != "[N/A]" {
			d.Compute = f[3]
		}
		devs = append(devs, d)
	}
	return driver, devs
}

// parseRocminfo parses `rocminfo` agents with a gfx name.
func parseRocminfo(text string) []APIDevice {
	var devs []APIDevice
	var name, market string
	flush := func() {
		if strings.HasPrefix(name, "gfx") {
			devs = append(devs, APIDevice{Name: market, Type: "gpu", Compute: name})
		}
		name, market = "", ""
	}
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "Agent "):
			flush()
		case strings.HasPrefix(t, "Name:") && name == "":
			name = strings.TrimSpace(strings.TrimPrefix(t, "Name:"))
		case strings.HasPrefix(t, "Marketing Name:"):
			market = strings.TrimSpace(strings.TrimPrefix(t, "Marketing Name:"))
		}
	}
	flush()
	return devs
}

func (e Env) probeCompute(gpus []GPU, npus []NPU) Compute {
	if e.darwin() {
		return e.probeComputeDarwin(gpus)
	}
	var c Compute
	anyRender := false
	for _, g := range gpus {
		if g.Accessible {
			anyRender = true
		}
	}

	// Vulkan
	if out, ok := e.run("vulkaninfo", "--summary"); ok && strings.Contains(out, "GPU") {
		c.Vulkan.Present, c.Vulkan.Via = true, "vulkaninfo"
		c.Vulkan.Version, c.Vulkan.Devices = parseVulkanSummary(out)
		for _, d := range c.Vulkan.Devices {
			if d.Type != "cpu" {
				c.Vulkan.Usable = true
			}
		}
		if !c.Vulkan.Usable && len(c.Vulkan.Devices) > 0 {
			c.Vulkan.Notes = "only a CPU (software) Vulkan device"
		}
	} else if lib := e.findLib("libvulkan.so.1", "libvulkan.so"); lib != "" {
		c.Vulkan.Present, c.Vulkan.Via = true, "libvulkan"
		icds := append(e.glob("/usr/share/vulkan/icd.d/*.json"), e.glob("/etc/vulkan/icd.d/*.json")...)
		for _, i := range icds {
			c.Vulkan.Devices = append(c.Vulkan.Devices, APIDevice{Name: strings.TrimSuffix(path.Base(i), ".json"), Type: "icd"})
		}
		c.Vulkan.Usable = len(icds) > 0 && anyRender
		c.Vulkan.Notes = "vulkaninfo not installed: inferred from the loader, ICD files and an accessible render node"
	}

	// OpenCL
	icds := e.glob("/etc/OpenCL/vendors/*.icd")
	if out, ok := e.run("clinfo", "-l"); ok && strings.Contains(out, "Platform") {
		plats, devs := parseClinfoList(out)
		c.OpenCL = API{Present: true, Via: "clinfo", Devices: devs, Usable: len(devs) > 0}
		if len(plats) > 0 {
			c.OpenCL.Version = strings.Join(plats, "; ")
		}
	} else if len(icds) > 0 {
		c.OpenCL.Present, c.OpenCL.Via = true, "icd"
		for _, i := range icds {
			n := strings.TrimSuffix(path.Base(i), ".icd")
			c.OpenCL.Devices = append(c.OpenCL.Devices, APIDevice{Name: n, Type: "icd"})
			if strings.Contains(n, "pocl") || anyRender {
				c.OpenCL.Usable = true
			}
		}
		c.OpenCL.Notes = "clinfo not installed: inferred from ICD files"
	}

	// CUDA
	if out, ok := e.run("nvidia-smi", "--query-gpu=name,memory.total,driver_version,compute_cap", "--format=csv,noheader,nounits"); ok {
		drv, devs := parseNvidiaSmi(out)
		if len(devs) > 0 {
			c.CUDA = API{Present: true, Usable: true, Via: "nvidia-smi", Version: "driver " + drv, Devices: devs}
		}
	}
	if !c.CUDA.Present {
		if lib := e.findLib("libcuda.so.1", "libcuda.so"); lib != "" || e.exists("/dev/nvidiactl") {
			c.CUDA.Present, c.CUDA.Via = true, "libcuda"
			c.CUDA.Usable = e.access("/dev/nvidiactl") && lib != ""
			c.CUDA.Notes = "nvidia-smi not available"
		}
	}

	// ROCm
	if e.exists("/dev/kfd") || e.exists("/opt/rocm") {
		c.ROCm.Present, c.ROCm.Via = true, "kfd"
		c.ROCm.Version = e.read("/opt/rocm/.info/version")
		if out, ok := e.run("rocminfo"); ok {
			c.ROCm.Via = "rocminfo"
			c.ROCm.Devices = parseRocminfo(out)
		}
		c.ROCm.Usable = e.access("/dev/kfd") && (c.ROCm.Via != "rocminfo" || len(c.ROCm.Devices) > 0)
		if !e.access("/dev/kfd") && e.exists("/dev/kfd") {
			c.ROCm.Notes = "/dev/kfd is not accessible (add the user to the render group)"
		}
	}

	// OpenVINO (Intel CPU / GPU / NPU)
	lib := e.findLib("libopenvino.so*")
	if lib == "" {
		if m := e.glob("/opt/intel/openvino*/runtime/lib/intel64/libopenvino.so*"); len(m) > 0 {
			lib = m[0]
		}
	}
	if lib != "" {
		c.OpenVINO = API{Present: true, Via: "libopenvino", Usable: true}
		if v := strings.TrimPrefix(path.Base(lib), "libopenvino.so."); v != path.Base(lib) {
			c.OpenVINO.Version = v
		}
		c.OpenVINO.Devices = append(c.OpenVINO.Devices, APIDevice{Name: "CPU", Type: "cpu"})
		for _, g := range gpus {
			if g.Vendor == "intel" && g.Accessible {
				c.OpenVINO.Devices = append(c.OpenVINO.Devices, APIDevice{Name: "GPU", Type: g.Kind + "-gpu"})
				break
			}
		}
		for _, n := range npus {
			if n.Driver == "intel_vpu" && n.Accessible {
				c.OpenVINO.Devices = append(c.OpenVINO.Devices, APIDevice{Name: "NPU", Type: "npu"})
			}
		}
	} else {
		for _, n := range npus {
			if n.Driver == "intel_vpu" {
				c.OpenVINO.Notes = "an Intel NPU is present but OpenVINO is not installed"
			}
		}
	}
	return c
}
