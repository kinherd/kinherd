// SPDX-License-Identifier: Apache-2.0

package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/compute"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/devclass"
	"kinherd.dev/hub/server/internal/estimate"
	"kinherd.dev/hub/server/internal/market"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/probe"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// Device discovery (docs/DEVICE_PROBE.md): the latest probe of every node, the "what can this device run"
// estimator over the catalogue, and the anonymous per-device-class aggregate of the public registry.
//
//	GET  /v1/nodes/{name}/probe      the node's stored probe (admin; the node's own key; its owner's client keys)
//	GET  /v1/nodes/{name}/estimate   every catalogue model on that node
//	POST /v1/estimate                no key, rate limited: estimate a posted probe (or hello facts); nothing stored
//	GET  /v1/registry/probes         the aggregate (also /public/v1/registry/probes)
//	GET  /v1/admin/probes            every stored probe's metadata (admin)

// ingestProbe stores the sanitised hello probe of a node; a bad probe is logged and dropped (the node still works).
func (s *Server) ingestProbe(n *nodes.Node, raw json.RawMessage) {
	p, err := probe.Parse(raw)
	if err != nil {
		slog.Warn("node probe ignored", "node", n.Name, "err", err)
		return
	}
	if err := s.st.PutProbe(n.Name, n.KeyID, p.JSON(), p.Class().Key(), p.Excluded(), time.Now()); err != nil {
		slog.Warn("node probe not stored", "node", n.Name, "err", err)
		return
	}
	slog.Info("node probe stored", "node", n.Name, "class", p.Class().Name(), "excluded", p.Excluded())
}

// canSeeNode: the admin, the node's own key, and client keys of the node's owner.
func (s *Server) canSeeNode(p *auth.Principal, name string) bool {
	switch p.Kind {
	case auth.KindAdmin:
		return true
	case store.KindNode:
		return p.Name == name
	}
	owner, err := s.st.NodeOwner(name)
	return err == nil && owner == p.Owner
}

var errNoNode = errors.New("no such node")

// nodeDeviceAPI serves /v1/nodes/{name}/probe and /estimate.
func (s *Server) nodeDeviceAPI(w http.ResponseWriter, r *http.Request, p *auth.Principal, name, what string) {
	if r.Method != http.MethodGet {
		notAllowed(w, "GET", false)
		return
	}
	if !s.canSeeNode(p, name) { // 404, not 403: other owners' node names are not confirmed
		apierr.Write(w, apierr.NotFound, "no such node")
		return
	}
	switch what {
	case "probe":
		sp, err := s.st.ProbeOf(name)
		if errors.Is(err, sql.ErrNoRows) {
			apierr.Write(w, apierr.NotFound, "no probe stored for this node (it sends one in hello: the Linux node does, Android nodes do not yet)")
			return
		} else if err != nil {
			apierr.Write(w, apierr.Internal, "probe query failed")
			return
		}
		writeJSON(w, 200, map[string]any{"node": name, "receivedAt": sp.ReceivedAt, "excluded": sp.Excluded, "probe": json.RawMessage(sp.Probe)})
	case "estimate":
		res, err := s.estimateNode(name)
		if errors.Is(err, errNoNode) {
			apierr.Write(w, apierr.NotFound, "no such node (not connected and no stored probe)")
			return
		} else if err != nil {
			apierr.Write(w, apierr.Internal, "estimate failed")
			return
		}
		writeJSON(w, 200, map[string]any{"node": name, "estimate": res})
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint")
	}
}

// estimateNode estimates every catalogue model on a connected node, or on an offline node from its stored probe.
func (s *Server) estimateNode(name string) (estimate.Result, error) {
	var info *nodes.Info
	for _, n := range s.nodes.Snapshot() {
		if n.Name == name {
			n := n
			info = &n
		}
	}
	var pr *probe.Probe
	if sp, err := s.st.ProbeOf(name); err == nil {
		pr, _ = probe.Parse(sp.Probe)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return estimate.Result{}, err
	}
	if info == nil && pr == nil {
		return estimate.Result{}, errNoNode
	}
	in := estimate.Input{Probe: pr}
	var installed []protocol.Model
	if info != nil {
		in.Device, installed = info.Device, info.Models
	}
	dev := in.Device
	if dev.Manufacturer == "" && pr != nil {
		dev = factsOf(pr)
	}
	in.Benchmarks = s.benchmarksFor(name, dev)
	owner, err := s.st.NodeOwner(name)
	if err != nil {
		owner = 0 // no live key: the public catalogue only
	}
	in.Models = s.catalogue(installed, owner)
	in.Price = s.estimatePrice(name)
	return estimate.Run(in), nil
}

// factsOf is the hello device a Linux node derives from its probe (DEVICE_PROBE.md, "Hello device facts"): enough
// to match registry results of the same device model.
func factsOf(p *probe.Probe) protocol.Device {
	d := protocol.Device{Manufacturer: p.Device.Vendor, Model: p.Device.Product, RAMMB: p.Memory.TotalMB, CPUs: p.CPU.Threads}
	if d.Manufacturer == "" {
		d.Manufacturer = "Generic"
	}
	if d.Model == "" {
		d.Model = "Linux " + p.OS.Arch
		if p.OS.Container != "" {
			d.Model += " (" + p.OS.Container + ")"
		} else if p.OS.Virtualization != "" {
			d.Model += " (" + p.OS.Virtualization + ")"
		}
	}
	return d
}

// benchmarksFor: the node's own automatic results, and the results of the same device model that the operator or
// the node's owner submitted (other owners' individual results, with their free-text notes, are never handed to
// anyone; they count only in the k-anonymous public aggregates). node "" is the anonymous "check my device".
func (s *Server) benchmarksFor(node string, dev protocol.Device) []estimate.Bench {
	owners := []int64{store.HomeOwner}
	if node != "" {
		if o, err := s.st.NodeOwner(node); err == nil && o != store.HomeOwner {
			owners = append(owners, o)
		}
	}
	res, err := s.st.Results(store.Filter{Latest: true, PerNode: true, Limit: 5000, Owners: owners})
	if err != nil {
		return nil
	}
	var out []estimate.Bench
	for _, r := range res {
		own := node != "" && r.Source == "auto" && r.SubmittedBy == node
		same := dev.Manufacturer != "" && strings.EqualFold(r.Device.Manufacturer, dev.Manufacturer) && strings.EqualFold(r.Device.Model, dev.Model)
		if own || same {
			out = append(out, estimate.Bench{Model: r.Model, Backend: r.Backend, Status: r.Status, P50MS: r.P50MS, Notes: r.Notes, Own: own})
		}
	}
	return out
}

// catalogue is every model the hub knows that owner may see: the registry's catalogue (one entry per id, the newest
// version, compute metadata from the seed; only versions the seed, the operator or owner filed, store.ModelsFor),
// overlaid by the package store's signed manifests, plus the node's own models. owner <= 0 is the anonymous
// "check my device": the public catalogue (store.PublicModels).
func (s *Server) catalogue(installed []protocol.Model, owner int64) []estimate.Model {
	byID := map[string]*estimate.Model{}
	var order []string
	put := func(m estimate.Model) *estimate.Model {
		if cur, ok := byID[m.ID]; ok {
			return cur
		}
		byID[m.ID] = &m
		order = append(order, m.ID)
		return &m
	}
	list := s.st.PublicModels
	if owner > 0 {
		list = func() ([]store.ModelEntry, error) { return s.st.ModelsFor(owner) }
	}
	if ms, err := list(); err == nil {
		sort.SliceStable(ms, func(i, j int) bool { // the entry with metadata, then the newest version, first
			if (ms[i].Compute != nil) != (ms[j].Compute != nil) {
				return ms[i].Compute != nil
			}
			return ms[i].Version > ms[j].Version
		})
		for _, m := range ms {
			put(estimate.Model{ID: m.ID, Version: m.Version, Task: m.Task, Runtime: m.Runtime, SizeMB: m.SizeMB, MemoryMB: m.MemoryMB,
				Accelerators: m.Accelerators, Compute: m.Compute})
		}
	}
	if s.pkgs != nil {
		if ps, err := s.pkgs.List(); err == nil { // by id then version: the last one of an id wins
			for _, p := range ps {
				if !s.packageTrusted(p) { // not signed by a key the hub trusts now (revoked.go)
					continue
				}
				var mf struct {
					Task         string        `json:"task"`
					Runtime      string        `json:"runtime"`
					MemoryMB     int           `json:"memoryMB"`
					Accelerators []string      `json:"accelerators"`
					Compute      *compute.Meta `json:"compute"`
				}
				if json.Unmarshal(p.Manifest, &mf) != nil {
					continue
				}
				m := put(estimate.Model{ID: p.ID})
				m.Version = p.Version
				m.SizeMB = math.Round(float64(p.Size)/(1<<20)*10) / 10
				if mf.Task != "" {
					m.Task = mf.Task
				}
				if mf.Runtime != "" {
					m.Runtime = mf.Runtime
				}
				if mf.MemoryMB > 0 {
					m.MemoryMB = mf.MemoryMB
				}
				if len(mf.Accelerators) > 0 {
					m.Accelerators = mf.Accelerators
				}
				if mf.Compute != nil && mf.Compute.Validate() == nil {
					m.Compute = mf.Compute // signed by the publisher: wins over the seed
				}
			}
		}
	}
	for _, im := range installed {
		m := put(estimate.Model{ID: im.ID, Version: im.Version, Task: im.Task, MemoryMB: im.MemoryMB})
		m.Installed = true
		if m.MemoryMB == 0 {
			m.MemoryMB = im.MemoryMB
		}
	}
	out := make([]estimate.Model, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out
}

// suggestsFromSpeed reports whether the market runs without a price table: only there is a price suggested from a device's
// speed. In credits mode the table suggests one, whatever the device.
func (s *Server) suggestsFromSpeed() bool { return s.marketEnabled() && !s.creditsMode() }

// estimatePrice prices a model with the marketplace's suggestion code: the predicted latency and device class, and
// the other listings of the model. It is nil, and estimates name no price, where nobody sets one.
func (s *Server) estimatePrice(node string) func(model, class string, p50 float64, source string) *market.Suggestion {
	if !s.suggestsFromSpeed() {
		return nil
	}
	mkt, _ := s.st.MarketListings()
	return func(model, class string, p50 float64, source string) *market.Suggestion {
		var others []credits.Micro
		for _, l := range mkt {
			if l.Model == model && l.Node != node {
				others = append(others, l.Price)
			}
		}
		sg := market.Suggest(s.cfg.Market, market.Input{Model: model, LatencyMS: p50, LatencySource: source, Class: class, Others: others})
		return &sg
	}
}

// estimateRequest is POST /v1/estimate: a probe document, or {"probe": …, "device": hello facts}.
type estimateRequest struct {
	ProbeVersion int              `json:"probeVersion"`
	Probe        json.RawMessage  `json:"probe"`
	Device       *protocol.Device `json:"device"`
}

// estimateAPI is the unauthenticated "check my device" flow: rate limited per IP, nothing stored or logged beyond
// the usual audit line.
func (s *Server) estimateAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		notAllowed(w, "POST", false)
		return
	}
	if ok, wait := s.pubLimit.allow("est:"+ipBucket(info(r).ip), s.cfg.Public.EstimatePerMinute, time.Minute); !ok {
		apierr.RetryAfter(w, wait)
		apierr.Write(w, apierr.RateLimited, "too many estimates from this address; try again later")
		return
	}
	limit := int64(probe.MaxBytes + 4<<10)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		apierr.Write(w, apierr.PayloadTooLarge, "body larger than 68 KB (a probe is a few KB)")
		return
	}
	info(r).bytesIn = int64(len(body))
	var req estimateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		apierr.Write(w, apierr.BadRequest, "body must be a device probe (docs/DEVICE_PROBE.md) or {\"probe\": …, \"device\": …}")
		return
	}
	in := estimate.Input{}
	raw := req.Probe
	if req.ProbeVersion != 0 {
		raw = body
	}
	if len(raw) > 0 && string(raw) != "null" {
		p, err := probe.Parse(raw)
		if err != nil {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
		in.Probe = p
	}
	if req.Device != nil {
		in.Device = sanitizeDeviceFacts(*req.Device)
	}
	if in.Probe == nil && in.Device.Manufacturer == "" && in.Device.RAMMB == 0 {
		apierr.Write(w, apierr.BadRequest, "send a probe (probeVersion 1) or hello device facts (manufacturer, model, ramMB, accelerators)")
		return
	}
	dev := in.Device
	if dev.Manufacturer == "" && in.Probe != nil {
		dev = factsOf(in.Probe)
	}
	in.Benchmarks = s.benchmarksFor("", dev) // registry results of the same device model only
	in.Models = s.catalogue(nil, 0)          // the public catalogue: no other owner's model ids
	in.Price = s.estimatePrice("")
	writeJSON(w, 200, map[string]any{"estimate": estimate.Run(in)})
}

// sanitizeDeviceFacts bounds posted hello facts.
func sanitizeDeviceFacts(d protocol.Device) protocol.Device {
	out := protocol.Device{Manufacturer: trunc(strings.TrimSpace(d.Manufacturer), 64), Model: trunc(strings.TrimSpace(d.Model), 96),
		SoC: trunc(d.SoC, 96), OS: trunc(d.OS, 96), RAMMB: max(0, min(d.RAMMB, 1<<24)), CPUs: max(0, min(d.CPUs, 8192))}
	for _, a := range d.Accelerators {
		if len(out.Accelerators) < 8 && devclass.BackendClass(a) != "" {
			out.Accelerators = append(out.Accelerators, trunc(a, 32))
		}
	}
	return out
}

// --- the anonymous aggregate ---

type bucketBackend struct {
	Backend          string  `json:"backend"`
	Nodes            int     `json:"nodes"`
	RefModelP50Ms    float64 `json:"refModelP50Ms,omitempty"`
	FP32MatmulGflops float64 `json:"fp32MatmulGflops,omitempty"`
	Int8MatmulGops   float64 `json:"int8MatmulGops,omitempty"`
}

type probeBucket struct {
	Class         probe.Class     `json:"class"`
	Name          string          `json:"name"`
	Arch          string          `json:"arch,omitempty"`
	Chassis       string          `json:"chassis,omitempty"`
	Nodes         int             `json:"nodes"`
	MemoryTotalMB float64         `json:"memoryTotalMB"` // medians from here on
	CPUThreads    float64         `json:"cpuThreads"`
	ISA           []string        `json:"isa"` // extensions a majority of the nodes have
	MemCopyGBpsMT float64         `json:"memCopyGBpsMT,omitempty"`
	Backends      []bucketBackend `json:"backends"`
}

func medianF(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	m := s[n/2]
	if n%2 == 0 {
		m = (s[n/2-1] + s[n/2]) / 2
	}
	return math.Round(m*100) / 100
}

// probeAggregate groups the stored probes by device class. Only approved nodes with active keys and no container
// or VM count; a class is published when it has at least ProbeMinNodes nodes of ProbeMinOwners owners, and each
// figure only when at least ProbeMinNodes nodes reported it. Nothing per node leaves: no names, no counts per
// owner, no timestamps.
func (s *Server) probeAggregate() map[string]any {
	k := max(2, s.cfg.Public.ProbeMinNodes)
	ko := max(1, s.cfg.Public.ProbeMinOwners)
	days := s.cfg.Public.ProbeMaxAgeDays
	if days <= 0 {
		days = 90
	}
	sps, err := s.st.Probes(time.Now().AddDate(0, 0, -days))
	if err != nil {
		return map[string]any{"buckets": []probeBucket{}, "minNodes": k}
	}
	type group struct {
		class   probe.Class
		probes  []*probe.Probe
		owners  map[int64]bool
		chassis map[string]int
	}
	groups := map[string]*group{}
	for _, sp := range sps {
		if sp.Excluded || !sp.Approved {
			continue
		}
		p, err := probe.Parse(sp.Probe)
		if err != nil || p.Excluded() {
			continue
		}
		key := p.Class().Key()
		g := groups[key]
		if g == nil {
			g = &group{class: p.Class(), owners: map[int64]bool{}, chassis: map[string]int{}}
			groups[key] = g
		}
		g.probes = append(g.probes, p)
		g.owners[sp.Owner] = true
		g.chassis[p.Device.Chassis]++
	}
	out := []probeBucket{}
	for _, g := range groups {
		if len(g.probes) < k || len(g.owners) < ko {
			continue
		}
		b := probeBucket{Class: g.class, Name: g.class.Name(), Nodes: len(g.probes), ISA: []string{}, Backends: []bucketBackend{}}
		best := 0
		for c, n := range g.chassis {
			if n > best && c != "" {
				b.Chassis, best = c, n
			}
		}
		var mem, thr, bw []float64
		isa := map[string]int{}
		type acc struct {
			nodes         int
			ref, fp32, i8 []float64
		}
		bes := map[string]*acc{}
		arch := map[string]int{}
		for _, p := range g.probes {
			arch[p.OS.Arch]++
			if p.Memory.TotalMB > 0 {
				mem = append(mem, float64(p.Memory.TotalMB))
			}
			if p.CPU.Threads > 0 {
				thr = append(thr, float64(p.CPU.Threads))
			}
			for _, x := range p.CPU.ISA {
				isa[x]++
			}
			if p.Bench == nil {
				continue
			}
			if p.Bench.MemCopyGBpsMT > 0 {
				bw = append(bw, p.Bench.MemCopyGBpsMT)
			}
			for _, rt := range p.Bench.Runtimes {
				if rt.Error != "" {
					continue
				}
				a := bes[rt.Backend]
				if a == nil {
					a = &acc{}
					bes[rt.Backend] = a
				}
				a.nodes++
				if rt.RefModelP50Ms > 0 && (rt.RefModel == "" || rt.RefModel == probe.RefModel) {
					a.ref = append(a.ref, rt.RefModelP50Ms)
				}
				if rt.FP32MatmulGflops > 0 {
					a.fp32 = append(a.fp32, rt.FP32MatmulGflops)
				}
				if rt.Int8MatmulGops > 0 {
					a.i8 = append(a.i8, rt.Int8MatmulGops)
				}
			}
		}
		for a, n := range arch {
			if n*2 > len(g.probes) {
				b.Arch = a
			}
		}
		pub := func(v []float64) float64 {
			if len(v) < k {
				return 0
			}
			return medianF(v)
		}
		b.MemoryTotalMB, b.CPUThreads, b.MemCopyGBpsMT = pub(mem), pub(thr), pub(bw)
		for _, x := range probe.ISAVocab {
			if isa[x]*2 > len(g.probes) {
				b.ISA = append(b.ISA, x)
			}
		}
		for name, a := range bes {
			if a.nodes < k {
				continue
			}
			b.Backends = append(b.Backends, bucketBackend{Backend: name, Nodes: a.nodes, RefModelP50Ms: pub(a.ref), FP32MatmulGflops: pub(a.fp32),
				Int8MatmulGops: pub(a.i8)})
		}
		sort.Slice(b.Backends, func(i, j int) bool { return b.Backends[i].Backend < b.Backends[j].Backend })
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Nodes != out[j].Nodes {
			return out[i].Nodes > out[j].Nodes
		}
		return out[i].Name < out[j].Name
	})
	return map[string]any{"buckets": out, "minNodes": k, "minOwners": ko, "maxAgeDays": days, "refModel": probe.RefModel,
		"refModelGflops": probe.RefModelGflops}
}

// adminProbes lists the stored probes' metadata.
func (s *Server) adminProbes(w http.ResponseWriter) {
	sps, err := s.st.Probes(time.Time{})
	if err != nil {
		apierr.Write(w, apierr.Internal, "probe query failed")
		return
	}
	type row struct {
		store.StoredProbe
		Class    string `json:"class"`
		Approved bool   `json:"approved"`
	}
	out := []row{}
	for _, sp := range sps {
		name := ""
		if p, err := probe.Parse(sp.Probe); err == nil {
			name = p.Class().Name()
		}
		out = append(out, row{StoredProbe: sp, Class: name, Approved: sp.Approved})
	}
	writeJSON(w, 200, map[string]any{"probes": out})
}
