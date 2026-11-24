// SPDX-License-Identifier: Apache-2.0

// Package probe discovers what a Linux machine can offer as a model node: OS, CPU and its AI-relevant ISA
// extensions, memory, disk, GPUs/NPUs and the compute APIs that are actually usable, power and thermal state, and a
// short micro-benchmark suite. The JSON schema is docs/DEVICE_PROBE.md (probeVersion 1); it is meant to be shared
// with other node kinds (Android later), so field names are stable, units are part of the names, and nothing that
// identifies a person or a unit is collected: no host name, user name, serial numbers, MAC or IP addresses, file
// system paths, or exact timestamps.
package probe

// Version is the schema version (docs/DEVICE_PROBE.md). Fields may be added within a version; renaming or
// removing one, or changing its unit or meaning, needs a new version.
const Version = 1

// Probe is the whole document.
type Probe struct {
	ProbeVersion int      `json:"probeVersion"`
	Agent        Agent    `json:"agent"`
	TakenAt      string   `json:"takenAt"` // UTC, truncated to the hour: "2026-11-18T14:00Z"
	OS           OS       `json:"os"`
	Device       Device   `json:"device"`
	CPU          CPU      `json:"cpu"`
	Memory       Memory   `json:"memory"`
	Storage      Storage  `json:"storage"`
	GPUs         []GPU    `json:"gpus"`
	NPUs         []NPU    `json:"npus"`
	Compute      Compute  `json:"compute"`
	Power        Power    `json:"power"`
	Thermal      Thermal  `json:"thermal"`
	Bench        *Bench   `json:"bench,omitempty"` // absent when benchmarks were skipped
	Warnings     []string `json:"warnings,omitempty"`
}

// Agent is the software that produced the probe.
type Agent struct {
	Name    string `json:"name"`    // "aigw-node-linux"
	Version string `json:"version"` // "0.1.0"
}

// OS describes the operating system.
type OS struct {
	Family          string `json:"family"`                    // "linux" (Android: "android", macOS: "macos")
	Kernel          string `json:"kernel"`                    // uname release, e.g. "6.8.0-49-generic"
	KernelVersion   string `json:"kernelVersion"`             // numeric part, "6.8.0"
	DistroID        string `json:"distroId,omitempty"`        // os-release ID: "debian", "ubuntu", "raspbian"
	DistroVersionID string `json:"distroVersionId,omitempty"` // os-release VERSION_ID: "12", "24.04"
	DistroName      string `json:"distroName,omitempty"`      // os-release PRETTY_NAME
	Arch            string `json:"arch"`                      // uname machine: "x86_64", "aarch64", "armv7l"
	Libc            string `json:"libc,omitempty"`            // "glibc 2.39", "musl"
	Container       string `json:"container,omitempty"`       // "docker", "podman", "lxc", … when inside one
	Virtualization  string `json:"virtualization,omitempty"`  // "kvm", "vmware", "hyperv", "wsl", … when detected
}

// Device is the machine model (not the unit): DMI on PCs, the device tree on ARM boards.
type Device struct {
	Vendor  string `json:"vendor,omitempty"`  // DMI sys_vendor, or the first word of the device-tree model
	Product string `json:"product,omitempty"` // DMI product_name / product_version / product_family, or device-tree model
	Board   string `json:"board,omitempty"`   // DMI board_name
	Chassis string `json:"chassis,omitempty"` // laptop | desktop | server | tablet | embedded | other (DMI chassis_type)
	SoC     string `json:"soc,omitempty"`     // ARM: device-tree compatible SoC entry ("brcm,bcm2712"); x86: empty
}

// CPU describes the processors.
type CPU struct {
	Arch     string       `json:"arch"`               // as OS.Arch
	Vendor   string       `json:"vendor,omitempty"`   // "GenuineIntel", "AuthenticAMD", "ARM", "Qualcomm", …
	Model    string       `json:"model"`              // "Intel(R) Core(TM) i7-1265U", "Cortex-A76"
	Sockets  int          `json:"sockets,omitempty"`  //
	Cores    int          `json:"cores"`              // physical cores
	Threads  int          `json:"threads"`            // logical CPUs online
	MinMHz   int          `json:"minMHz,omitempty"`   // lowest cpuinfo_min_freq over all CPUs
	MaxMHz   int          `json:"maxMHz,omitempty"`   // highest cpuinfo_max_freq over all CPUs
	Clusters []CPUCluster `json:"clusters,omitempty"` // groups of identical cores (big.LITTLE, P/E cores)
	CacheKB  *CacheKB     `json:"cacheKB,omitempty"`  // per-level totals
	ISA      []string     `json:"isa"`                // AI-relevant extensions, fixed vocabulary (DEVICE_PROBE.md)
	Governor string       `json:"governor,omitempty"` // cpufreq scaling governor of cpu0
}

// CPUCluster is a set of identical cores.
type CPUCluster struct {
	Model   string `json:"model"`
	Threads int    `json:"threads"`
	MaxMHz  int    `json:"maxMHz,omitempty"`
	Type    string `json:"type,omitempty"` // "performance" | "efficiency" when the kernel says (Intel hybrid)
}

// CacheKB are cache sizes summed over the instances of each level (unique caches only).
type CacheKB struct {
	L1d int `json:"l1d,omitempty"`
	L2  int `json:"l2,omitempty"`
	L3  int `json:"l3,omitempty"`
}

// Memory is RAM in MiB.
type Memory struct {
	TotalMB     int `json:"totalMB"`
	AvailableMB int `json:"availableMB"` // MemAvailable: what can be used without swapping
	SwapTotalMB int `json:"swapTotalMB"`
	SwapFreeMB  int `json:"swapFreeMB"`
	// CgroupLimitMB is the memory.max of this process's cgroup (systemd MemoryMax=, a container limit), if any.
	CgroupLimitMB int `json:"cgroupLimitMB,omitempty"`
}

// Storage is the file system holding the node's data directory (the path itself is not reported).
type Storage struct {
	DataDirFreeMB  int    `json:"dataDirFreeMB"`
	DataDirTotalMB int    `json:"dataDirTotalMB"`
	FSType         string `json:"fsType,omitempty"` // "ext4", "btrfs", "overlay", …
}

// GPU is one display/compute adapter.
type GPU struct {
	Vendor     string `json:"vendor"`                  // "intel" | "amd" | "nvidia" | "arm" | "qualcomm" | "broadcom" | "apple" | "other"
	VendorID   string `json:"vendorId,omitempty"`      // PCI "0x8086"
	DeviceID   string `json:"deviceId,omitempty"`      // PCI "0x46a6"
	Name       string `json:"name,omitempty"`          // lspci name or the device-tree compatible
	Driver     string `json:"driver,omitempty"`        // kernel driver: "i915", "xe", "amdgpu", "nvidia", "v3d", "panfrost"
	Kind       string `json:"kind"`                    // "integrated" | "discrete" | "unknown"
	VRAMMB     int    `json:"vramMB,omitempty"`        // dedicated memory when the driver reports it
	RenderNode bool   `json:"renderNode"`              // a /dev/dri/renderD* for it exists
	Accessible bool   `json:"accessible"`              // this user can open that render node
	Cores      int    `json:"cores,omitempty"`         // GPU core count when the system reports it (Apple silicon)
	Metal      string `json:"metalFamily,omitempty"`   // macOS: Metal GPU family, "metal4"
	Unified    bool   `json:"unifiedMemory,omitempty"` // shares system RAM instead of dedicated VRAM (Apple silicon)
}

// NPU is an accelerator device node (DRM accel subsystem, /dev/accel/accel*).
type NPU struct {
	Driver     string `json:"driver,omitempty"` // "intel_vpu", "amdxdna", "rocket", "habanalabs", …
	VendorID   string `json:"vendorId,omitempty"`
	DeviceID   string `json:"deviceId,omitempty"`
	Accessible bool   `json:"accessible"`
}

// Compute lists the compute APIs and whether each is usable by this user right now.
type Compute struct {
	TFLite   API  `json:"tflite"`          // LiteRT / TensorFlow Lite C API (the node's runtime)
	Vulkan   API  `json:"vulkan"`          //
	OpenCL   API  `json:"opencl"`          //
	CUDA     API  `json:"cuda"`            //
	ROCm     API  `json:"rocm"`            //
	OpenVINO API  `json:"openvino"`        //
	Metal    *API `json:"metal,omitempty"` // macOS only
}

// API is one compute API.
type API struct {
	// Usable: the library loads (or the tool ran) and at least one device is reachable by this user.
	Usable bool `json:"usable"`
	// Present: the library or tool exists, whether or not a device works with it.
	Present bool   `json:"present"`
	Version string `json:"version,omitempty"`
	Via     string `json:"via,omitempty"` // how it was detected: "vulkaninfo", "libvulkan", "nvidia-smi", "icd", "dlopen", …
	// Devices are what the API reports (names, no serials or UUIDs).
	Devices []APIDevice `json:"devices,omitempty"`
	Notes   string      `json:"notes,omitempty"`
}

// APIDevice is a device as a compute API reports it.
type APIDevice struct {
	Name       string `json:"name"`
	Type       string `json:"type,omitempty"` // "integrated-gpu" | "discrete-gpu" | "cpu" | "npu" | "virtual-gpu" | "other"
	APIVersion string `json:"apiVersion,omitempty"`
	MemoryMB   int    `json:"memoryMB,omitempty"`
	Compute    string `json:"compute,omitempty"` // CUDA compute capability "8.6", ROCm gfx target "gfx1103"
}

// Power is the power source.
type Power struct {
	Source         string `json:"source"` // "ac" | "battery" | "unknown"
	BatteryPresent bool   `json:"batteryPresent"`
	BatteryPercent *int   `json:"batteryPercent,omitempty"` // 0–100
	Profile        string `json:"profile,omitempty"`        // ACPI platform_profile: "balanced", "low-power", "performance"
}

// Thermal lists thermal zones.
type Thermal struct {
	MaxTempC float64       `json:"maxTempC,omitempty"`
	Zones    []ThermalZone `json:"zones,omitempty"`
}

// ThermalZone is one /sys/class/thermal zone.
type ThermalZone struct {
	Type  string  `json:"type"` // "x86_pkg_temp", "cpu-thermal", "acpitz", …
	TempC float64 `json:"tempC"`
}

// Bench is the micro-benchmark suite.
type Bench struct {
	BudgetSec  float64 `json:"budgetSec"`
	ElapsedSec float64 `json:"elapsedSec"`
	Threads    int     `json:"threads"` // threads used for the multi-threaded runs
	// Pure-Go kernels (portable, scalar code generated by the Go compiler): a floor, comparable across machines,
	// not a measure of SIMD.
	GoFP32MatmulGflops1T float64 `json:"goFp32MatmulGflops1T,omitempty"`
	GoFP32MatmulGflops   float64 `json:"goFp32MatmulGflops,omitempty"`
	GoInt8MatmulGops1T   float64 `json:"goInt8MatmulGops1T,omitempty"`
	GoInt8MatmulGops     float64 `json:"goInt8MatmulGops,omitempty"`
	// MemCopyGBps is single-threaded memmove of 64 MiB buffers (read + write bytes counted once each / 2).
	MemCopyGBps float64 `json:"memCopyGBps,omitempty"`
	// MemCopyGBpsMT is the same with Threads goroutines.
	MemCopyGBpsMT float64 `json:"memCopyGBpsMT,omitempty"`
	// Runtimes are the inference backends measured with generated reference models.
	Runtimes []RuntimeBench `json:"runtimes,omitempty"`
	Skipped  []string       `json:"skipped,omitempty"` // what did not run and why
}

// RuntimeBench is one inference backend.
type RuntimeBench struct {
	Backend          string  `json:"backend"`                    // "xnnpack-cpu", "tflite-cpu", later "litert-gpu", …
	Runtime          string  `json:"runtime"`                    // "tflite 2.14.1"
	Threads          int     `json:"threads"`                    // interpreter threads: the node's serving setting
	FP32MatmulGflops float64 `json:"fp32MatmulGflops,omitempty"` // FULLY_CONNECTED 64×1024 · 1024×1024 fp32
	Int8MatmulGops   float64 `json:"int8MatmulGops,omitempty"`   // the same, int8 weights and activations
	RefModel         string  `json:"refModel,omitempty"`         // "aigw-ref-cnn-v1"
	RefModelLoadMs   float64 `json:"refModelLoadMs,omitempty"`
	RefModelP50Ms    float64 `json:"refModelP50Ms,omitempty"`
	RefModelP95Ms    float64 `json:"refModelP95Ms,omitempty"`
	RefModelRuns     int     `json:"refModelRuns,omitempty"`
	Error            string  `json:"error,omitempty"`
}
