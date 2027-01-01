// SPDX-License-Identifier: Apache-2.0

// Package probe is the hub's view of a node's device probe (docs/DEVICE_PROBE.md, probeVersion 1): the schema,
// and Parse, which validates a probe and strips everything that is not in the schema before it is stored or used.
//
// Defense in depth: the node already leaves out identifying data, but the hub does not trust that. Decoding into
// these types drops unknown fields; Parse then bounds every string and list, keeps enumerated fields to their
// vocabulary, re-truncates takenAt to the hour, replaces file paths in free-text fields by their last element, and
// drops strings that look like addresses, e-mail addresses, UUIDs or serial numbers.
package probe

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Version is the probeVersion this hub understands.
const Version = 1

// MaxBytes bounds a probe as sent (a real one is a few KB).
const MaxBytes = 64 << 10

// RefModel is the reference model the node benchmarks and its operations per invoke (node-linux
// internal/runtime/refmodel.go: 149.25 M multiply-adds; tools/tflite_compute.py reports 0.2985 GFLOP).
const (
	RefModel       = "aigw-ref-cnn-v1"
	RefModelGflops = 0.2985
)

type Probe struct {
	ProbeVersion int      `json:"probeVersion"`
	Agent        Agent    `json:"agent"`
	TakenAt      string   `json:"takenAt,omitempty"`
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
	Bench        *Bench   `json:"bench,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

type Agent struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type OS struct {
	Family          string `json:"family"`
	Kernel          string `json:"kernel,omitempty"`
	KernelVersion   string `json:"kernelVersion,omitempty"`
	DistroID        string `json:"distroId,omitempty"`
	DistroVersionID string `json:"distroVersionId,omitempty"`
	DistroName      string `json:"distroName,omitempty"`
	Arch            string `json:"arch"`
	Libc            string `json:"libc,omitempty"`
	Container       string `json:"container,omitempty"`
	Virtualization  string `json:"virtualization,omitempty"`
}

type Device struct {
	Vendor  string `json:"vendor,omitempty"`
	Product string `json:"product,omitempty"`
	Board   string `json:"board,omitempty"`
	Chassis string `json:"chassis,omitempty"`
	SoC     string `json:"soc,omitempty"`
}

type CPU struct {
	Arch     string       `json:"arch"`
	Vendor   string       `json:"vendor,omitempty"`
	Model    string       `json:"model"`
	Sockets  int          `json:"sockets,omitempty"`
	Cores    int          `json:"cores"`
	Threads  int          `json:"threads"`
	MinMHz   int          `json:"minMHz,omitempty"`
	MaxMHz   int          `json:"maxMHz,omitempty"`
	Clusters []CPUCluster `json:"clusters,omitempty"`
	CacheKB  *CacheKB     `json:"cacheKB,omitempty"`
	ISA      []string     `json:"isa"`
	Governor string       `json:"governor,omitempty"`
}

type CPUCluster struct {
	Model   string `json:"model"`
	Threads int    `json:"threads"`
	MaxMHz  int    `json:"maxMHz,omitempty"`
	Type    string `json:"type,omitempty"`
}

type CacheKB struct {
	L1d int `json:"l1d,omitempty"`
	L2  int `json:"l2,omitempty"`
	L3  int `json:"l3,omitempty"`
}

type Memory struct {
	TotalMB       int `json:"totalMB"`
	AvailableMB   int `json:"availableMB"`
	SwapTotalMB   int `json:"swapTotalMB"`
	SwapFreeMB    int `json:"swapFreeMB"`
	CgroupLimitMB int `json:"cgroupLimitMB,omitempty"`
}

type Storage struct {
	DataDirFreeMB  int    `json:"dataDirFreeMB"`
	DataDirTotalMB int    `json:"dataDirTotalMB"`
	FSType         string `json:"fsType,omitempty"`
}

type GPU struct {
	Vendor     string `json:"vendor"`
	VendorID   string `json:"vendorId,omitempty"`
	DeviceID   string `json:"deviceId,omitempty"`
	Name       string `json:"name,omitempty"`
	Driver     string `json:"driver,omitempty"`
	Kind       string `json:"kind"`
	VRAMMB     int    `json:"vramMB,omitempty"`
	RenderNode bool   `json:"renderNode"`
	Accessible bool   `json:"accessible"`
	Cores      int    `json:"cores,omitempty"`
	Metal      string `json:"metalFamily,omitempty"`
	Unified    bool   `json:"unifiedMemory,omitempty"`
}

type NPU struct {
	Driver     string `json:"driver,omitempty"`
	VendorID   string `json:"vendorId,omitempty"`
	DeviceID   string `json:"deviceId,omitempty"`
	Accessible bool   `json:"accessible"`
}

// Compute holds the compute APIs. NNAPI is the Android addition DEVICE_PROBE.md allows.
type Compute struct {
	TFLite   API  `json:"tflite"`
	Vulkan   API  `json:"vulkan"`
	OpenCL   API  `json:"opencl"`
	CUDA     API  `json:"cuda"`
	ROCm     API  `json:"rocm"`
	OpenVINO API  `json:"openvino"`
	NNAPI    *API `json:"nnapi,omitempty"`
	Metal    *API `json:"metal,omitempty"` // macOS
}

type API struct {
	Usable  bool        `json:"usable"`
	Present bool        `json:"present"`
	Version string      `json:"version,omitempty"`
	Via     string      `json:"via,omitempty"`
	Devices []APIDevice `json:"devices,omitempty"`
	Notes   string      `json:"notes,omitempty"`
}

type APIDevice struct {
	Name       string `json:"name"`
	Type       string `json:"type,omitempty"`
	APIVersion string `json:"apiVersion,omitempty"`
	MemoryMB   int    `json:"memoryMB,omitempty"`
	Compute    string `json:"compute,omitempty"`
}

type Power struct {
	Source         string `json:"source"`
	BatteryPresent bool   `json:"batteryPresent"`
	BatteryPercent *int   `json:"batteryPercent,omitempty"`
	Profile        string `json:"profile,omitempty"`
}

type Thermal struct {
	MaxTempC float64       `json:"maxTempC,omitempty"`
	Zones    []ThermalZone `json:"zones,omitempty"`
}

type ThermalZone struct {
	Type  string  `json:"type"`
	TempC float64 `json:"tempC"`
}

type Bench struct {
	BudgetSec            float64        `json:"budgetSec"`
	ElapsedSec           float64        `json:"elapsedSec"`
	Threads              int            `json:"threads"`
	GoFP32MatmulGflops1T float64        `json:"goFp32MatmulGflops1T,omitempty"`
	GoFP32MatmulGflops   float64        `json:"goFp32MatmulGflops,omitempty"`
	GoInt8MatmulGops1T   float64        `json:"goInt8MatmulGops1T,omitempty"`
	GoInt8MatmulGops     float64        `json:"goInt8MatmulGops,omitempty"`
	MemCopyGBps          float64        `json:"memCopyGBps,omitempty"`
	MemCopyGBpsMT        float64        `json:"memCopyGBpsMT,omitempty"`
	Runtimes             []RuntimeBench `json:"runtimes,omitempty"`
	Skipped              []string       `json:"skipped,omitempty"`
}

type RuntimeBench struct {
	Backend          string  `json:"backend"`
	Runtime          string  `json:"runtime,omitempty"`
	Threads          int     `json:"threads,omitempty"`
	FP32MatmulGflops float64 `json:"fp32MatmulGflops,omitempty"`
	Int8MatmulGops   float64 `json:"int8MatmulGops,omitempty"`
	RefModel         string  `json:"refModel,omitempty"`
	RefModelLoadMs   float64 `json:"refModelLoadMs,omitempty"`
	RefModelP50Ms    float64 `json:"refModelP50Ms,omitempty"`
	RefModelP95Ms    float64 `json:"refModelP95Ms,omitempty"`
	RefModelRuns     int     `json:"refModelRuns,omitempty"`
	Error            string  `json:"error,omitempty"`
}

// Parse decodes, validates and sanitises a probe. Unknown fields are dropped; a wrong probeVersion, an oversized
// document or a malformed one is an error.
func Parse(raw []byte) (*Probe, error) {
	if len(raw) > MaxBytes {
		return nil, fmt.Errorf("probe: larger than %d KB", MaxBytes>>10)
	}
	var p Probe
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("probe: %v", err)
	}
	if p.ProbeVersion != Version {
		return nil, fmt.Errorf("probe: probeVersion %d is not supported (want %d)", p.ProbeVersion, Version)
	}
	p.sanitize()
	if p.OS.Arch == "" && p.CPU.Arch == "" {
		return nil, errors.New("probe: os.arch is required")
	}
	return &p, nil
}

// JSON is the sanitised probe as stored.
func (p *Probe) JSON() []byte {
	b, _ := json.Marshal(p)
	return b
}

// Excluded reports whether the probe comes from a container or a VM: its figures describe a slice of a host, so
// it is kept out of registry aggregates.
func (p *Probe) Excluded() bool { return p.OS.Container != "" || p.OS.Virtualization != "" }

// Class is the registry bucket a probe belongs to (DEVICE_PROBE.md, "Registry use").
type Class struct {
	Vendor   string `json:"vendor"`
	Product  string `json:"product"`
	CPUModel string `json:"cpuModel"`
	DistroID string `json:"distroId"`
}

// Class returns the probe's bucket.
func (p *Probe) Class() Class {
	return Class{Vendor: p.Device.Vendor, Product: p.Device.Product, CPUModel: p.CPU.Model, DistroID: p.OS.DistroID}
}

// Key is the class as one string (for grouping).
func (c Class) Key() string {
	return strings.ToLower(c.Vendor + "\x00" + c.Product + "\x00" + c.CPUModel + "\x00" + c.DistroID)
}

// Name is a readable label.
func (c Class) Name() string {
	var parts []string
	if d := strings.TrimSpace(c.Vendor + " " + c.Product); d != "" {
		parts = append(parts, d)
	}
	if c.CPUModel != "" {
		parts = append(parts, c.CPUModel)
	}
	if c.DistroID != "" {
		parts = append(parts, c.DistroID)
	}
	if len(parts) == 0 {
		return "unknown device"
	}
	return strings.Join(parts, " · ")
}

// UsableMB is the memory a model may use now: MemAvailable, bounded by the cgroup limit.
func (p *Probe) UsableMB() int {
	m := p.Memory.AvailableMB
	if m <= 0 {
		m = p.Memory.TotalMB
	}
	if l := p.Memory.CgroupLimitMB; l > 0 && (m <= 0 || l < m) {
		m = l
	}
	return m
}

// --- sanitising ---

var (
	// ISAVocab is DEVICE_PROBE.md's ISA vocabulary, in its order.
	ISAVocab = []string{"sse4.2", "avx", "avx2", "fma", "f16c", "avx-vnni", "avx-vnni-int8", "avx-ifma", "avx512f", "avx512bw",
		"avx512dq", "avx512vl", "avx512cd", "avx512vbmi", "avx512-vnni", "avx512-bf16", "avx512-fp16", "avx10", "amx-tile", "amx-int8",
		"amx-bf16", "amx-fp16", "neon", "fp16", "dotprod", "i8mm", "bf16", "fhm", "sve", "sve2", "sme", "sme2"}
	families     = []string{"linux", "android", "macos"}
	chassisVocab = []string{"laptop", "desktop", "server", "tablet", "embedded", "other", "phone", "tv"}
	gpuVendors   = []string{"intel", "amd", "nvidia", "arm", "qualcomm", "broadcom", "apple", "imagination", "vivante", "virtio", "other"}
	gpuKinds     = []string{"integrated", "discrete", "unknown"}
	powerSources = []string{"ac", "battery", "unknown"}
	devTypes     = []string{"integrated-gpu", "discrete-gpu", "virtual-gpu", "cpu", "npu", "gpu", "icd", "other"}

	tokenRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9._+-]{0,63}$`)
	backendRe = regexp.MustCompile(`^[a-z0-9][a-z0-9:._+-]{0,63}$`)
	pciRe     = regexp.MustCompile(`^0x[0-9a-f]{4}$`)
	verRe     = regexp.MustCompile(`^[0-9][0-9a-z.+_-]{0,31}$`)
	// What must never be stored, whatever field it hides in.
	macRe   = regexp.MustCompile(`(?i)\b[0-9a-f]{2}([:-][0-9a-f]{2}){5}\b`)
	ipv4Re  = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)
	ipv6Re  = regexp.MustCompile(`(?i)\b[0-9a-f]{1,4}(:[0-9a-f]{0,4}){4,7}\b`)
	emailRe = regexp.MustCompile(`[^\s@]+@[^\s@]+\.[a-zA-Z]{2,}`)
	uuidRe  = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	hexRe   = regexp.MustCompile(`(?i)\b[0-9a-f]{16,}\b`)
	// A long run of letters and digits mixed (a serial number such as "C02XL0GZJG5J").
	serialRe = regexp.MustCompile(`\b[A-Z0-9]*[0-9][A-Z0-9]*[A-Z][A-Z0-9]*\b|\b[A-Z0-9]*[A-Z][A-Z0-9]*[0-9][A-Z0-9]*\b`)
)

func identifying(s string) bool {
	if macRe.MatchString(s) || ipv4Re.MatchString(s) || ipv6Re.MatchString(s) || emailRe.MatchString(s) || uuidRe.MatchString(s) ||
		hexRe.MatchString(s) {
		return true
	}
	for _, m := range serialRe.FindAllString(s, -1) {
		if len(m) >= 12 { // model codes are shorter ("21HM004GUS" is 10); serials usually 12+
			return true
		}
	}
	return false
}

// text keeps a short printable string, or "" when it is not one or looks identifying.
func text(s string, max int) string {
	s = strings.TrimSpace(s)
	if s == "" || !utf8.ValidString(s) {
		return ""
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return ""
		}
	}
	if identifying(s) {
		return ""
	}
	if len(s) > max {
		cut := max
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

// freeText is text() for notes, warnings and errors: file paths are reduced to their last element first.
func freeText(s string, max int) string {
	f := strings.Fields(s)
	for i, w := range f {
		if strings.ContainsAny(w, `/\`) {
			w = strings.TrimRight(w, `/\:;,)`)
			if j := strings.LastIndexAny(w, `/\`); j >= 0 {
				w = w[j+1:]
			}
			f[i] = w
		}
	}
	return text(strings.Join(f, " "), max)
}

func oneOf(s string, vocab []string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if slices.Contains(vocab, s) {
		return s
	}
	return ""
}

func token(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if tokenRe.MatchString(s) {
		return s
	}
	return ""
}

func match(re *regexp.Regexp, s string) string {
	if re.MatchString(s) {
		return s
	}
	return ""
}

func nonneg(v, hi int) int {
	if v < 0 {
		return 0
	}
	return min(v, hi)
}

func fnonneg(v, hi float64) float64 {
	if v != v || v < 0 { // NaN cannot come from JSON, but stay safe
		return 0
	}
	return min(v, hi)
}

func (p *Probe) sanitize() {
	p.Agent = Agent{Name: token(p.Agent.Name), Version: match(verRe, strings.TrimSpace(p.Agent.Version))}
	p.TakenAt = hour(p.TakenAt)
	o := &p.OS
	*o = OS{Family: oneOf(o.Family, families), Kernel: text(o.Kernel, 64), KernelVersion: match(verRe, o.KernelVersion),
		DistroID: token(o.DistroID), DistroVersionID: match(verRe, o.DistroVersionID), DistroName: text(o.DistroName, 64),
		Arch: token(o.Arch), Libc: text(o.Libc, 32), Container: token(o.Container), Virtualization: token(o.Virtualization)}
	d := &p.Device
	*d = Device{Vendor: text(d.Vendor, 64), Product: text(d.Product, 96), Board: text(d.Board, 64), Chassis: oneOf(d.Chassis, chassisVocab),
		SoC: text(d.SoC, 64)}
	c := &p.CPU
	c.Arch, c.Vendor, c.Model, c.Governor = token(c.Arch), text(c.Vendor, 32), text(c.Model, 96), token(c.Governor)
	c.Sockets, c.Cores, c.Threads = nonneg(c.Sockets, 64), nonneg(c.Cores, 4096), nonneg(c.Threads, 8192)
	c.MinMHz, c.MaxMHz = nonneg(c.MinMHz, 20000), nonneg(c.MaxMHz, 20000)
	if len(c.Clusters) > 8 {
		c.Clusters = c.Clusters[:8]
	}
	for i := range c.Clusters {
		cl := &c.Clusters[i]
		*cl = CPUCluster{Model: text(cl.Model, 96), Threads: nonneg(cl.Threads, 8192), MaxMHz: nonneg(cl.MaxMHz, 20000),
			Type: oneOf(cl.Type, []string{"performance", "efficiency"})}
	}
	if k := c.CacheKB; k != nil {
		*k = CacheKB{L1d: nonneg(k.L1d, 1<<20), L2: nonneg(k.L2, 1<<22), L3: nonneg(k.L3, 1<<22)}
	}
	var isa []string
	for _, x := range ISAVocab { // vocabulary order, no duplicates
		if slices.Contains(c.ISA, x) {
			isa = append(isa, x)
		}
	}
	c.ISA = isa
	if c.ISA == nil {
		c.ISA = []string{}
	}
	m := &p.Memory
	*m = Memory{TotalMB: nonneg(m.TotalMB, 1<<24), AvailableMB: nonneg(m.AvailableMB, 1<<24), SwapTotalMB: nonneg(m.SwapTotalMB, 1<<24),
		SwapFreeMB: nonneg(m.SwapFreeMB, 1<<24), CgroupLimitMB: nonneg(m.CgroupLimitMB, 1<<24)}
	s := &p.Storage
	*s = Storage{DataDirFreeMB: nonneg(s.DataDirFreeMB, 1<<30), DataDirTotalMB: nonneg(s.DataDirTotalMB, 1<<30), FSType: token(s.FSType)}
	if len(p.GPUs) > 8 {
		p.GPUs = p.GPUs[:8]
	}
	for i := range p.GPUs {
		g := &p.GPUs[i]
		*g = GPU{Vendor: oneOf(g.Vendor, gpuVendors), VendorID: match(pciRe, g.VendorID), DeviceID: match(pciRe, g.DeviceID), Name: text(g.Name, 96),
			Driver: token(g.Driver), Kind: oneOf(g.Kind, gpuKinds), VRAMMB: nonneg(g.VRAMMB, 1<<22), RenderNode: g.RenderNode, Accessible: g.Accessible,
			Cores: nonneg(g.Cores, 4096), Metal: token(g.Metal), Unified: g.Unified}
	}
	if p.GPUs == nil {
		p.GPUs = []GPU{}
	}
	if len(p.NPUs) > 8 {
		p.NPUs = p.NPUs[:8]
	}
	for i := range p.NPUs {
		n := &p.NPUs[i]
		*n = NPU{Driver: token(n.Driver), VendorID: match(pciRe, n.VendorID), DeviceID: match(pciRe, n.DeviceID), Accessible: n.Accessible}
	}
	if p.NPUs == nil {
		p.NPUs = []NPU{}
	}
	for _, a := range []*API{&p.Compute.TFLite, &p.Compute.Vulkan, &p.Compute.OpenCL, &p.Compute.CUDA, &p.Compute.ROCm, &p.Compute.OpenVINO, p.Compute.NNAPI,
		p.Compute.Metal} {
		if a != nil {
			a.sanitize()
		}
	}
	pw := &p.Power
	pw.Source, pw.Profile = oneOf(pw.Source, powerSources), token(pw.Profile)
	if pw.BatteryPercent != nil {
		v := max(0, min(100, *pw.BatteryPercent))
		pw.BatteryPercent = &v
	}
	t := &p.Thermal
	t.MaxTempC = fnonneg(t.MaxTempC, 200)
	if len(t.Zones) > 32 {
		t.Zones = t.Zones[:32]
	}
	for i := range t.Zones {
		t.Zones[i] = ThermalZone{Type: token(t.Zones[i].Type), TempC: fnonneg(t.Zones[i].TempC, 200)}
	}
	if b := p.Bench; b != nil {
		b.BudgetSec, b.ElapsedSec, b.Threads = fnonneg(b.BudgetSec, 3600), fnonneg(b.ElapsedSec, 3600), nonneg(b.Threads, 8192)
		for _, f := range []*float64{&b.GoFP32MatmulGflops1T, &b.GoFP32MatmulGflops, &b.GoInt8MatmulGops1T, &b.GoInt8MatmulGops,
			&b.MemCopyGBps, &b.MemCopyGBpsMT} {
			*f = fnonneg(*f, 1e6)
		}
		if len(b.Runtimes) > 16 {
			b.Runtimes = b.Runtimes[:16]
		}
		var rts []RuntimeBench
		for _, r := range b.Runtimes {
			r.Backend = match(backendRe, strings.ToLower(strings.TrimSpace(r.Backend)))
			if r.Backend == "" {
				continue
			}
			r.Runtime, r.RefModel, r.Error = text(r.Runtime, 64), token(r.RefModel), freeText(r.Error, 200)
			r.Threads, r.RefModelRuns = nonneg(r.Threads, 8192), nonneg(r.RefModelRuns, 1<<30)
			for _, f := range []*float64{&r.FP32MatmulGflops, &r.Int8MatmulGops, &r.RefModelLoadMs, &r.RefModelP50Ms, &r.RefModelP95Ms} {
				*f = fnonneg(*f, 1e7)
			}
			rts = append(rts, r)
		}
		b.Runtimes = rts
		b.Skipped = texts(b.Skipped, 8, 200)
	}
	p.Warnings = texts(p.Warnings, 16, 200)
}

func texts(in []string, n, max int) []string {
	var out []string
	for _, s := range in {
		if len(out) == n {
			break
		}
		if t := freeText(s, max); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (a *API) sanitize() {
	a.Version, a.Via, a.Notes = text(a.Version, 32), freeText(a.Via, 96), freeText(a.Notes, 200)
	if len(a.Devices) > 8 {
		a.Devices = a.Devices[:8]
	}
	var ds []APIDevice
	for _, d := range a.Devices {
		d = APIDevice{Name: text(d.Name, 96), Type: oneOf(d.Type, devTypes), APIVersion: text(d.APIVersion, 32), MemoryMB: nonneg(d.MemoryMB, 1<<22),
			Compute: token(d.Compute)}
		if d.Name != "" {
			ds = append(ds, d)
		}
	}
	a.Devices = ds
}

// hour parses takenAt ("2026-11-18T15:00Z" or RFC 3339) and truncates it to the hour; "" when unreadable.
func hour(s string) string {
	for _, layout := range []string{"2006-01-02T15:04Z07:00", time.RFC3339, time.RFC3339Nano} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
			return t.UTC().Truncate(time.Hour).Format("2006-01-02T15:04Z")
		}
	}
	return ""
}
