// SPDX-License-Identifier: Apache-2.0

package probe

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Options configures Collect.
type Options struct {
	AgentName, AgentVersion string
	// TFLite reports the node's inference runtime (nil = not available).
	TFLite func() API
	// Bench runs the micro-benchmarks when non-nil.
	Bench *BenchOptions
}

// Collect probes the machine described by env.
func Collect(ctx context.Context, env Env, o Options) Probe {
	now := time.Now
	if env.Now != nil {
		now = env.Now
	}
	p := Probe{ProbeVersion: Version, Agent: Agent{Name: o.AgentName, Version: o.AgentVersion},
		TakenAt: now().UTC().Truncate(time.Hour).Format("2006-01-02T15:04Z")}
	p.OS = env.probeOS()
	p.Device = env.probeDevice()
	p.CPU = env.probeCPU(p.OS.Arch)
	p.Memory = env.probeMemory()
	var warn string
	p.Storage, warn = env.probeStorage()
	if warn != "" {
		p.Warnings = append(p.Warnings, warn)
	}
	p.GPUs = env.probeGPUs()
	p.NPUs = env.probeNPUs()
	p.Compute = env.probeCompute(p.GPUs, p.NPUs)
	if o.TFLite != nil {
		p.Compute.TFLite = o.TFLite()
	} else {
		p.Compute.TFLite = API{Notes: "no LiteRT/TFLite C library found"}
	}
	p.Power = env.probePower()
	p.Thermal = env.probeThermal()
	if o.Bench != nil {
		bo := *o.Bench
		if bo.Threads <= 0 {
			bo.Threads = max(1, p.CPU.Cores)
		}
		p.Bench = RunBench(ctx, bo)
	}
	return p
}

// PowerNow and ThermalNow read only the power source / thermal zones (the guest policy samples them often).
func PowerNow(env Env) Power { return env.probePower() }

// ThermalNow reads the thermal zones.
func ThermalNow(env Env) Thermal { return env.probeThermal() }

// MemoryNow reads /proc/meminfo and the cgroup limit.
func MemoryNow(env Env) Memory { return env.probeMemory() }

// Facts is the hello "device" object (docs/NODE_PROTOCOL.md) derived from a probe: the fields recipes match on.
type Facts struct {
	Manufacturer string   `json:"manufacturer"`
	Model        string   `json:"model"`
	SoC          string   `json:"soc"`
	OS           string   `json:"os"`
	RAMMB        int      `json:"ramMB"`
	Accelerators []string `json:"accelerators"`
	ABI          []string `json:"abi,omitempty"`
	OSVersion    string   `json:"osVersion,omitempty"`
	CPUs         int      `json:"cpus,omitempty"`
	// DiskReadMBps is the sequential read speed of the volume of the node's chat model files (the slowest one;
	// DiskReadMBps), 0 when not measured (no llm models).
	DiskReadMBps int `json:"diskReadMBps,omitempty"`
}

// debArch is the Debian/Go name of a uname machine.
var debArch = map[string]string{"x86_64": "amd64", "aarch64": "arm64", "armv7l": "armhf", "armv6l": "armel", "i686": "i386", "riscv64": "riscv64"}

// DeviceFacts builds the hello device. accelerators are those of the node's runtime ("cpu" for TFLite+XNNPACK).
func DeviceFacts(p Probe, accelerators []string) Facts {
	f := Facts{Manufacturer: p.Device.Vendor, Model: p.Device.Product, SoC: p.Device.SoC, RAMMB: p.Memory.TotalMB,
		Accelerators: accelerators, OSVersion: p.OS.KernelVersion, CPUs: p.CPU.Threads}
	if f.Manufacturer == "" {
		f.Manufacturer = "Generic"
	}
	if f.Model == "" {
		f.Model = "Linux " + p.OS.Arch
		if p.OS.Family == "macos" {
			f.Model = "Mac " + p.OS.Arch
		}
		if p.OS.Container != "" {
			f.Model += " (" + p.OS.Container + ")"
		} else if p.OS.Virtualization != "" {
			f.Model += " (" + p.OS.Virtualization + ")"
		}
	}
	if f.SoC == "" {
		f.SoC = p.CPU.Model
	} else if p.CPU.Model != "" && !strings.Contains(strings.ToLower(f.SoC), strings.ToLower(p.CPU.Model)) {
		f.SoC += " (" + p.CPU.Model + ")"
	}
	f.OS = "Linux " + p.OS.KernelVersion
	if p.OS.DistroName != "" {
		f.OS += " (" + p.OS.DistroName + ")"
	}
	if p.OS.Family == "macos" {
		f.OS, f.OSVersion = "macOS", p.OS.DistroVersionID
		if p.OS.DistroName != "" {
			f.OS = p.OS.DistroName
		}
	}
	if p.OS.Arch != "" {
		f.ABI = []string{p.OS.Arch}
		if d := debArch[p.OS.Arch]; d != "" && d != p.OS.Arch {
			f.ABI = append(f.ABI, d)
		}
	}
	if len(f.Accelerators) == 0 {
		f.Accelerators = []string{"cpu"}
	}
	return f
}

// Summary is a few human-readable lines (status, logs).
func Summary(p Probe) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s · %s %s · kernel %s\n", p.Device.Vendor, p.Device.Product, p.OS.DistroName, p.OS.Arch, p.OS.Kernel)
	fmt.Fprintf(&b, "CPU %s: %d cores / %d threads, max %d MHz, ISA %s\n", p.CPU.Model, p.CPU.Cores, p.CPU.Threads, p.CPU.MaxMHz, strings.Join(p.CPU.ISA, " "))
	fmt.Fprintf(&b, "RAM %d MB (available %d MB) · data dir free %d MB · power %s\n", p.Memory.TotalMB, p.Memory.AvailableMB, p.Storage.DataDirFreeMB, p.Power.Source)
	for _, g := range p.GPUs {
		fmt.Fprintf(&b, "GPU %s %s (%s, %s, accessible %v)\n", g.Vendor, g.Name, g.Driver, g.Kind, g.Accessible)
	}
	var apis []string
	for _, a := range []struct {
		n string
		a API
	}{{"tflite", p.Compute.TFLite}, {"vulkan", p.Compute.Vulkan}, {"opencl", p.Compute.OpenCL}, {"cuda", p.Compute.CUDA}, {"rocm", p.Compute.ROCm}, {"openvino", p.Compute.OpenVINO}} {
		if a.a.Usable {
			apis = append(apis, a.n)
		}
	}
	if m := p.Compute.Metal; m != nil && m.Usable {
		apis = append(apis, "metal")
	}
	fmt.Fprintf(&b, "usable compute APIs: %s\n", strings.Join(apis, ", "))
	return b.String()
}
