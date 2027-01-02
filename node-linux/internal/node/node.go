// SPDX-License-Identifier: Apache-2.0

// Package node ties the Linux node together: installed packages and their runners, the job path, benchmark
// reporting, recipes, the guest policy and the hub link.
package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/discover"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/jobkey"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/probe"
	"kinherd.dev/hub/node-linux/internal/runtime"
	"kinherd.dev/hub/node-linux/internal/sealing"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// MaxBody is the largest job body (a 10 MB image, as on the hub).
const MaxBody = 10 << 20

// statsWindow: benchmark percentiles use the last 64 runner times.
const statsWindow = 64

// loadModel and runModel are the inference runtime, availableMB is the free RAM (0: not known); tests replace them.
var (
	loadModel   = runtime.LoadModel
	runModel    = (*runtime.Model).Run
	availableMB = func() int { return probe.MemoryNow(probe.LiveEnv("")).AvailableMB }
)

// slot is one model package on this node.
type slot struct {
	pkg     *pkg.Package
	model   *runtime.Model
	state   string // loaded | error | unloaded
	err     string
	lowRAM  bool // unloaded because other programs used the RAM just then
	opts    runtime.LoadOptions
	sem     chan struct{} // one runner per model
	waiting atomic.Int32
	gone    atomic.Bool // unloaded (quarantined): set while holding sem

	chat     *llm.Server // a chat package's model; state is "loaded" with one, and the server has its own
	stopChat func()      // ends chat and waits for its llama-server; nil before Serve

	mu         sync.Mutex
	times      []float64 // runner ms ring
	runs       int
	sentAt     time.Time
	sentStatus string
	unsent     bool // the result of sentAt may not have reached the hub
}

// Node is the running node.
type Node struct {
	// unsandboxedWarned: the log said once that a chat model runs without a sandbox
	unsandboxedWarned atomic.Bool

	Paths    config.Paths
	Settings config.Settings
	Creds    *config.Credentials
	Keys     *trust.Keyring
	Log      *slog.Logger
	Version  string
	Probe    *probe.Probe // once Serve runs: SetProbe
	Facts    probe.Facts
	// FindLlamaServer returns the path of the llama-server installed on this machine, "" without one (chat packages).
	FindLlamaServer func() string

	link atomic.Pointer[hub.Link] // set by Serve, once it is complete

	mu         sync.Mutex
	slots      map[string]*slot
	rejected   map[string]string
	decision   guest.Decision
	nodeName   string
	recipeMsg  string
	pendingRc  []byte            // a recipe waiting until the node may work (serving)
	recipeAt   time.Time         // pendingRc waits at least until then (its last try failed)
	recipeSend func(any) error   // the newest link's
	recipesOn  time.Time         // the connection (LinkStatus.Since) the hub's newest list came on
	applying   string            // digest of the recipe that is being applied
	listed     string            // digest of the recipe chosen from the hub's newest list, "" for none
	noted      map[string]bool   // recipes the log heard about; true: the hub too, on this connection (noteRecipe)
	quarFailed map[string]string // package dirs whose quarantine move failed: never loaded
	keysState  string            // how Serve's jobkey.Open went (SealingKeys)

	applyMu     sync.Mutex // one recipe at a time; taken before enforceMu
	enforceMu   sync.Mutex // serialises recipe installs with trust enforcement (quarantine.go)
	trustStamp  string     // trust.json size and mtime last applied (reloadTrust)
	trustSerial int64      // the trust update serial the keyring holds

	llms       []*llm.Server   // config.json's chat models, in its order
	chatRuns   *sync.WaitGroup // Serve's, while the chat packages' models may run (runChats)
	chatMemory llm.Memory      // what both hold of this machine's

	rev      revState      // the signed revocation list (revocation.go)
	welcomed chan struct{} // a welcome arrived: fetch the revocation list

	goos string          // runtime.GOOS; tests set it
	work context.Context // ends when Serve stops for good, after the running jobs

	// WatchPairing makes Serve end with ErrRepaired or ErrReset when credentials.json becomes another pairing's or
	// goes away. Hurry, when it closes, ends the wait for running jobs of a node that stops.
	WatchPairing bool
	Hurry        <-chan struct{}
	pairingSeen  error // what the last look at credentials.json said (pairingChange)

	serving   atomic.Bool
	stopping  atomic.Bool // Serve lets the running jobs end: no models for the hub any more
	usedMemMB atomic.Int64
	started   time.Time
	prioIssue []string
}

// New prepares a node (packages are scanned in Load).
func New(paths config.Paths, s config.Settings, creds *config.Credentials, log *slog.Logger, version string) (*Node, error) {
	ts := startTrust(paths, creds, log)
	keys, err := trust.NewKeyring(ts.Keys)
	if err != nil {
		return nil, fmt.Errorf("trusted publishers: %w", err)
	}
	n := &Node{Paths: paths, Settings: s, Creds: creds, Keys: keys, Log: log, Version: version, slots: map[string]*slot{},
		rejected: map[string]string{}, quarFailed: map[string]string{}, noted: map[string]bool{}, started: time.Now(),
		goos: goruntime.GOOS, work: context.Background(),
		FindLlamaServer: func() string { p, _ := exec.LookPath("llama-server"); return p }}
	n.chatMemory.Now = func() (int, int) { return availableMB(), totalMB() }
	n.trustStamp, n.trustSerial = trustStamp(paths), ts.Serial
	n.welcomed = make(chan struct{}, 1)
	n.loadRevocations()
	seen := map[string]bool{}
	for _, c := range s.LLM {
		if err := c.Check(); err != nil {
			log.Error("chat model ignored", "err", err)
			continue
		}
		if seen[c.ID] {
			log.Error("chat model ignored: duplicate id", "id", c.ID)
			continue
		}
		seen[c.ID] = true
		n.llms = append(n.llms, n.newLLM(c, llm.PinFileName))
	}
	n.chatMemory.First = n.llms
	return n, nil
}

// LoadInstalled scans the models directory and loads what fits the memory budget.
func (n *Node) LoadInstalled() {
	root := n.Paths.Models()
	_ = os.MkdirAll(root, 0o700)
	pkg.Recover(root)
	n.enforceTrust()       // packages of a key dropped while the node was stopped never load
	n.enforceRevocations() // nor packages the stored revocation list names (revocation.go)
	pkgs, rejected := pkg.Scan(root, n.Keys, n.Settings.RequireSignature)
	n.mu.Lock()
	kept := pkgs[:0]
	for _, p := range pkgs {
		if why, bad := n.quarFailed[p.Manifest.ID]; bad {
			rejected[p.Manifest.ID] = why
			continue
		}
		kept = append(kept, p)
	}
	pkgs = kept
	for id, why := range n.quarFailed {
		rejected[id] = why
	}
	n.rejected = rejected
	n.mu.Unlock()
	for id, why := range rejected {
		n.Log.Warn("package rejected", "dir", id, "reason", why)
	}
	opts := n.loadRecipeTweaks()
	for _, p := range pkgs {
		n.install(p, opts[p.Manifest.ID])
	}
}

// install (re)loads p into its slot.
func (n *Node) install(p *pkg.Package, o runtime.LoadOptions) {
	if o.Threads == 0 {
		o.Threads = n.Settings.Threads
	}
	s := &slot{pkg: p, opts: o, sem: make(chan struct{}, 1), state: "unloaded"}
	n.mu.Lock()
	old := n.slots[p.Manifest.ID]
	n.mu.Unlock()
	if old != nil && old.chat != nil {
		n.unloadChat(old)
	}
	if old != nil && old.model != nil {
		old.sem <- struct{}{} // wait for a running job
		old.model.Close()
		n.usedMemMB.Add(-int64(old.pkg.Manifest.MemoryMB))
		<-old.sem
	}
	if p.Manifest.Task == pkg.TaskChat {
		n.installChat(s)
		return
	}
	need := p.Manifest.MemoryMB
	avail := availableMB()
	switch {
	case int(n.usedMemMB.Load())+need > n.Settings.MemoryLimitMB:
		s.state, s.err = "unloaded", fmt.Sprintf("memory budget: needs %d MB, %d of %d MB in use (memoryLimitMB)", need, n.usedMemMB.Load(), n.Settings.MemoryLimitMB)
	case avail > 0 && avail < need+256:
		s.state, s.lowRAM, s.err = "unloaded", true, fmt.Sprintf("only %d MB of RAM available, the model needs %d MB plus 256 MB headroom", avail, need)
	default:
		m, err := loadModel(p, o)
		if err != nil {
			s.state, s.err = "error", err.Error()
		} else {
			s.model, s.state = m, "loaded"
			n.usedMemMB.Add(int64(need))
		}
	}
	if s.err != "" {
		n.Log.Warn("model not loaded", "model", p.Manifest.ID, "reason", s.err)
	} else {
		n.Log.Info("model loaded", "model", p.Manifest.ID, "version", p.Manifest.Version, "backend", s.model.Backend, "threads", s.model.Threads)
	}
	issue := guest.LowerPriority() // the runtime's new threads
	n.mu.Lock()
	n.slots[p.Manifest.ID], n.prioIssue = s, issue
	n.mu.Unlock()
}

// SetProbe replaces the probe result; the hub gets it with the next hello.
func (n *Node) SetProbe(p *probe.Probe) {
	n.mu.Lock()
	n.Probe = p
	n.mu.Unlock()
}

func (n *Node) lastProbe() *probe.Probe {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.Probe
}

// nudge makes the link tell the hub about the models again, if there is a link already.
func (n *Node) nudge() {
	if l := n.link.Load(); l != nil {
		l.Nudge()
	}
}

// ---- hub.Backend ----

// Models are the models that answer now; with serving false, also the chat models that will once the node serves again. A
// broken, revoked or no longer trusted model is never among them, and a stopping node has none.
func (n *Node) Models(serving bool) []hub.Model {
	if n.stopping.Load() {
		return []hub.Model{}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	out := []hub.Model{}
	for _, s := range n.sortedSlots() {
		if s.chat != nil || !n.servable(s) { // also: a signer that just left the keyring (quarantine.go)
			continue
		}
		mf := s.pkg.Manifest
		be := s.model.Backend
		in, _ := json.Marshal(s.pkg.Manifest.Doc["input"])
		outp, _ := json.Marshal(s.pkg.Manifest.Doc["output"])
		out = append(out, hub.Model{ID: mf.ID, Version: mf.Version, Task: mf.Task, Backend: &be, State: "loaded", Name: mf.Name, MemoryMB: mf.MemoryMB,
			Input: in, Output: outp, ManifestSHA256: s.pkg.ManifestSHA256})
	}
	for _, l := range n.chatsLocked() {
		st := l.Status()
		if serving && st.State != llm.StateLoaded || l.Broken() || !n.offersLocked(l) {
			continue
		}
		v := l.Version
		if v == "" {
			v = "1"
		}
		// Local, without a manifest digest: the hub offers it to its owner only. A package's model is not while its
		// llama-server may serve others; while not, it refuses their jobs itself (llm.Status.OwnerOnly)
		m := hub.Model{ID: l.ID, Version: v, Task: "chat", State: st.State, Name: l.Name, MemoryMB: l.MemoryMB, Local: true}
		if st.State == llm.StateLoaded {
			m.Backend = &st.Backend
			if s := n.slots[l.ID]; s != nil && st.OwnerOnly == "" {
				m.Local, m.ManifestSHA256 = false, s.pkg.ManifestSHA256
			}
		}
		out = append(out, m)
	}
	return out
}

// offersLocked reports whether chat model l may run and the hub may hear of it: a package of the same id wins, and a revoked
// one is not offered.
func (n *Node) offersLocked(l *llm.Server) bool {
	if s := n.slots[l.ID]; s != nil {
		return s.chat == l && n.servable(s)
	}
	return !n.revList().PackageRevoked(l.ID, llmVersion(l.Version), "")
}

// protections are the policy and its verdict, as the hub hears them. A node that may serve but has only chat models that
// still load does not serve yet: the hub goes on listing them and sends no jobs.
func (n *Node) protections() *hub.Protections {
	p := n.Settings.Policy
	n.mu.Lock()
	defer n.mu.Unlock()
	pr := &hub.Protections{RequireCharging: p.RequireAC, RequireIdle: p.RequireIdle, IdleMinutes: p.IdleMinutes, MaxTempC: p.MaxTempC,
		AllowMetered: true, Serving: n.decision.Serving}
	switch {
	case !pr.Serving:
		pr.Reason = n.decision.Reason
	case n.loadingLocked():
		pr.Serving, pr.Reason = false, "starting: the chat model loads"
	}
	return pr
}

// loadingLocked reports whether no model answers now and a chat model is about to.
func (n *Node) loadingLocked() bool {
	for _, s := range n.slots {
		if s.chat == nil && n.servable(s) {
			return false
		}
	}
	loading := false
	for _, l := range n.chatsLocked() {
		if !n.offersLocked(l) {
			continue
		}
		if l.Ready() {
			return false
		}
		loading = loading || l.Active() && !l.Broken()
	}
	return loading
}

// IsChat reports whether model is one of the node's chat models (hub.ChatBackend).
func (n *Node) IsChat(model string) bool {
	l, _ := n.chat(model)
	return l != nil
}

// Chat runs one OpenAI chat completion request on a chat model (hub.ChatBackend), under the same guest policy as
// every job: refused while the node is paused.
func (n *Node) Chat(ctx context.Context, model string, body []byte, emit func(json.RawMessage) error) hub.ChatAnswer {
	l, s := n.chat(model)
	if l == nil {
		_, b, _ := apiErr(404, "model_not_found", "no model \""+model+"\" on this node", 0)
		return hub.ChatAnswer{Status: 404, Body: b}
	}
	if !n.serving.Load() {
		n.mu.Lock()
		why := n.decision.Reason
		n.mu.Unlock()
		return hub.ChatAnswer{Status: 503, Body: hub.ErrorBody("unavailable", "node paused: "+why), RetryAfter: 30}
	}
	if s != nil && !n.servable(s) {
		return hub.ChatAnswer{Status: 503, Body: hub.ErrorBody("unavailable", n.unservableWhy(s)), RetryAfter: 30}
	}
	if rl := n.revList(); s == nil && rl.PackageRevoked(model, llmVersion(l.Version), "") {
		return hub.ChatAnswer{Status: 503, Body: hub.ErrorBody("unavailable", fmt.Sprintf("model %s is revoked by list serial %d", model, rl.Serial)), RetryAfter: 30}
	}
	if why := n.otherOwnerBlocked(ctx); why != "" {
		return hub.ChatAnswer{Status: 503, Body: hub.ErrorBody("unavailable", why), RetryAfter: 60}
	}
	// whether another owner may use it is decided by the chat model itself, once the request holds a slot, for
	// the engine that runs then (llm.Server.Chat)
	if st := l.Status(); st.OwnerOnly != "" && st.Sandbox != nil && st.State == llm.StateLoaded && n.unsandboxedWarned.CompareAndSwap(false, true) {
		n.Log.Warn("chat model serves only its owner", "model", model, "why", st.OwnerOnly)
	}
	if len(body) == 0 {
		return hub.ChatAnswer{Status: 411, Body: hub.ErrorBody("length_required", "empty body")}
	}
	if len(body) > MaxBody*2 { // base64 images in JSON
		return hub.ChatAnswer{Status: 413, Body: hub.ErrorBody("payload_too_large", "body larger than 20 MB")}
	}
	a := l.Chat(ctx, body, n.Settings.QueueSize, emit)
	out := hub.ChatAnswer{Status: a.Status, Body: a.Body, RetryAfter: a.RetryAfter}
	if a.Usage != nil {
		out.Usage = &hub.Usage{InputTokens: a.Usage.Prompt, OutputTokens: a.Usage.Completion}
	}
	return out
}

// llmPIDs are the running llama-server processes (their CPU time is the node's own, not the user's).
func (n *Node) llmPIDs() []int {
	var out []int
	for _, l := range n.chats() {
		if pid := l.Status().PID; pid > 0 {
			out = append(out, pid)
		}
	}
	return out
}

// llmReady is a signature of which chat models answer now, and whom, or are broken (a change is sent to the hub at once).
func (n *Node) llmReady() string {
	var b strings.Builder
	for _, l := range n.chats() {
		st := l.Status()
		switch {
		case st.State == llm.StateLoaded && st.OwnerOnly != "":
			b.WriteString(l.ID + " owner only,")
		case st.State == llm.StateLoaded:
			b.WriteString(l.ID + ",")
		case l.Broken():
			b.WriteString(l.ID + " broken,")
		}
	}
	return b.String()
}

func (n *Node) sortedSlots() []*slot {
	out := make([]*slot, 0, len(n.slots))
	for _, s := range n.slots {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pkg.Manifest.ID < out[j].pkg.Manifest.ID })
	return out
}

// Queue is the number of waiting jobs.
func (n *Node) Queue() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	q := 0
	for _, s := range n.slots {
		q += int(s.waiting.Load())
	}
	return q
}

func apiErr(status int, code, msg string, retry int) (int, json.RawMessage, int) {
	return status, hub.ErrorBody(code, msg), retry
}

// Run executes one job through the node's API path.
func (n *Node) Run(ctx context.Context, model, contentType string, body []byte) (int, json.RawMessage, int) {
	if !n.serving.Load() {
		n.mu.Lock()
		why := n.decision.Reason
		n.mu.Unlock()
		return apiErr(503, "unavailable", "node paused: "+why, 30)
	}
	n.mu.Lock()
	s := n.slots[model]
	n.mu.Unlock()
	if s == nil {
		return apiErr(404, "model_not_found", "no model \""+model+"\" on this node", 0)
	}
	if s.chat != nil { // it takes chat jobs only
		return apiErr(404, "model_not_found", "no model \""+model+"\" on this node", 0)
	}
	if s.state != "loaded" {
		return apiErr(503, "unavailable", "model "+model+" is not loaded: "+s.err, 30)
	}
	if !n.servable(s) {
		return apiErr(503, "unavailable", n.unservableWhy(s), 30)
	}
	if why := n.otherOwnerBlocked(ctx); why != "" {
		return apiErr(503, "unavailable", why, 60)
	}
	switch {
	case len(body) == 0:
		return apiErr(411, "length_required", "empty body", 0)
	case len(body) > MaxBody:
		return apiErr(413, "payload_too_large", "body larger than 10 MB", 0)
	case strings.HasPrefix(contentType, "text/") || strings.HasPrefix(contentType, "application/json"):
		return apiErr(415, "unsupported_media_type", "model "+model+" takes an image, not "+contentType, 0)
	}
	if int(s.waiting.Load()) >= n.Settings.QueueSize {
		return apiErr(429, "busy", "model queue full, retry shortly", 1)
	}
	s.waiting.Add(1)
	tctx, cancel := context.WithTimeout(ctx, time.Duration(n.Settings.RequestTimeoutS)*time.Second)
	defer cancel()
	queued := time.Now()
	select {
	case s.sem <- struct{}{}:
		s.waiting.Add(-1)
	case <-tctx.Done():
		s.waiting.Add(-1)
		return apiErr(504, "timeout", "timed out waiting for the model", 0)
	}
	defer func() { <-s.sem }()
	if !n.serving.Load() { // paused while queued
		return apiErr(503, "unavailable", "node paused", 30)
	}
	if !n.servable(s) { // unloaded while queued (its publisher key was removed)
		return apiErr(503, "unavailable", "model "+model+" was unloaded", 30)
	}
	queueMs := float64(time.Since(queued).Microseconds()) / 1000
	res, err := runModel(s.model, tctx, body)
	if err != nil {
		if errors.Is(err, runtime.ErrDecode) {
			return apiErr(415, "unsupported_media_type", err.Error(), 0)
		}
		if errors.Is(err, runtime.ErrTooLarge) {
			return apiErr(413, "payload_too_large", err.Error(), 0)
		}
		if tctx.Err() != nil {
			return apiErr(504, "timeout", "request timed out", 0)
		}
		n.Log.Warn("run failed", "model", model, "err", err)
		return apiErr(500, "internal", "inference failed: "+err.Error(), 0)
	}
	s.record(res.RunnerMs)
	res.Timings["queue"] = math.Round(queueMs*10) / 10
	out := map[string]any{}
	if res.Embedding != nil {
		out["embedding"] = res.Embedding
	} else {
		out["labels"] = res.Labels
	}
	b, _ := json.Marshal(map[string]any{
		"model":  map[string]string{"id": s.pkg.Manifest.ID, "version": s.pkg.Manifest.Version},
		"output": out, "ms": int(math.Round(res.Timings["total"])), "backend": s.model.Backend, "servedBy": n.servedBy(), "timings": res.Timings,
	})
	return 200, b, 0
}

// unservableWhy is the answer for a loaded model that may not serve any more.
func (n *Node) unservableWhy(s *slot) string {
	if n.revokedPkg(s.pkg) {
		return fmt.Sprintf("model %s is revoked by list serial %d", s.pkg.Manifest.ID, n.revList().Serial)
	}
	return "model " + s.pkg.Manifest.ID + " was unloaded: its publisher key is no longer trusted"
}

func (n *Node) servedBy() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.nodeName != "" {
		return n.nodeName
	}
	return n.Settings.Name
}

func (s *slot) record(ms float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs++
	s.times = append(s.times, ms)
	if len(s.times) > statsWindow {
		s.times = s.times[len(s.times)-statsWindow:]
	}
}

// DueBenchmarks: a model with 5 runs on its backend, or a load failure; at most every 6 h per model, except right
// after a model goes from fails to working or when the last result may be lost. onDemand: every model with a run or a
// failure.
func (n *Node) DueBenchmarks(onDemand bool) []hub.BenchResult {
	n.mu.Lock()
	slots := n.sortedSlots()
	n.mu.Unlock()
	now := time.Now()
	var out []hub.BenchResult
	for _, s := range slots {
		s.mu.Lock()
		mf := s.pkg.Manifest
		var r *hub.BenchResult
		onDemand := onDemand || s.unsent
		switch {
		case s.state == "error":
			if onDemand || s.sentAt.IsZero() || now.Sub(s.sentAt) > 6*time.Hour || s.sentStatus != "fails" {
				r = &hub.BenchResult{Model: mf.ID, Version: mf.Version, Status: "fails", Notes: trunc(s.err, 500)}
			}
		case s.state == "loaded" && (s.runs >= 5 || (onDemand && s.runs > 0)):
			st := "works"
			if !s.model.First {
				st = "tweaks"
			}
			if onDemand || s.sentAt.IsZero() || now.Sub(s.sentAt) > 6*time.Hour || s.sentStatus == "fails" {
				p50, p95 := runtime.Percentile(s.times, 50), runtime.Percentile(s.times, 95)
				be := s.model.Backend
				r = &hub.BenchResult{Model: mf.ID, Version: mf.Version, Backend: &be, Status: st, P50MS: &p50, P95MS: &p95,
					Notes: trunc(s.model.Notes, 500), Samples: len(s.times)}
			}
		}
		if r != nil {
			s.sentAt, s.sentStatus, s.unsent = now, r.Status, false
			out = append(out, *r)
		}
		s.mu.Unlock()
	}
	return out
}

// BenchmarksUnsent makes results due again that were lost with the link.
func (n *Node) BenchmarksUnsent(lost []hub.BenchResult) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, r := range lost {
		if s := n.slots[r.Model]; s != nil {
			s.mu.Lock()
			s.unsent = true
			s.mu.Unlock()
		}
	}
}

// Welcomed records the hub's name for this node. The last benchmark results are due again: a link can be dead for a
// while before the node notices, so one that was sent may not have arrived.
func (n *Node) Welcomed(w hub.Welcome) {
	n.mu.Lock()
	n.nodeName = w.Node
	for _, s := range n.slots {
		s.mu.Lock()
		s.unsent = !s.sentAt.IsZero()
		s.mu.Unlock()
	}
	n.mu.Unlock()
	if w.Pending {
		n.Log.Info("waiting for an admin to approve this node on the hub (Nodes page)")
	}
	if w.Revocations {
		n.hubPublishes() // revocation.go: from now on other owners need a fresh list
	}
	select { // fetch the revocation list now
	case n.welcomed <- struct{}{}:
	default:
	}
	n.mu.Lock()
	changed := n.Creds.Pending != w.Pending || (w.Node != "" && n.Creds.NodeName != w.Node)
	n.mu.Unlock()
	if changed {
		n.updateCreds(func(c *config.Credentials) { c.Pending, c.NodeName = w.Pending, w.Node })
	}
}

// updateCreds changes what the hub tells about this pairing (never the token, the pin or the keys), here and in
// credentials.json.
func (n *Node) updateCreds(f func(*config.Credentials)) {
	n.mu.Lock()
	f(n.Creds)
	n.mu.Unlock()
	if err := config.UpdateCredentials(n.Paths, n.Creds.Token, f); err != nil {
		n.Log.Warn("cannot update credentials.json", "err", err)
	}
}

// ErrRepaired and ErrReset end Serve (WatchPairing): this machine was paired again, or its pairing was forgotten.
var (
	ErrRepaired = errors.New("this machine was paired again")
	ErrReset    = errors.New("the pairing was forgotten on this machine")
)

// pairingChange looks at credentials.json. A change counts once two looks in a row see it (`pair` writes more files
// right after this one); a file that cannot be read is no change.
func (n *Node) pairingChange() error {
	c, err := config.LoadCredentials(n.Paths)
	var now error
	switch {
	case err != nil:
	case c == nil:
		now = ErrReset
	case c.Token != "" && c.Token != n.Creds.Token:
		now = ErrRepaired
	}
	last := n.pairingSeen
	n.pairingSeen = now
	if now != last {
		return nil
	}
	return now
}

// Frame handles recipes and approval.
func (n *Node) Frame(typ string, data []byte, send func(any) error) {
	switch typ {
	case hub.TypeApproval:
		n.updateCreds(func(c *config.Credentials) { c.Pending = false })
	case hub.TypeRecipes:
		n.onRecipes(data, send)
	case hub.TypeTrust:
		n.onTrust(data)
	case hub.TypeRevocations:
		n.onRevocations(data)
	}
}

// ---- policy ----

// SetDecision applies a guest-policy decision; a serve/pause change goes to the hub at once.
func (n *Node) SetDecision(d guest.Decision) {
	n.mu.Lock()
	if !n.stopping.Load() { // else it stays what finishJobs made it
		n.decision = d
	}
	n.mu.Unlock()
	changed := n.serving.Swap(d.Serving) != d.Serving
	n.activate()
	if changed {
		if d.Serving {
			n.Log.Info("serving: the machine is idle")
		} else {
			n.Log.Info("paused", "reason", d.Reason)
		}
		n.nudge()
		if d.Serving {
			n.startRecipe()
		}
	}
}

// Serving reports the policy state.
func (n *Node) Serving() bool { return n.serving.Load() }

// ---- status ----

// ModelStatus is one model in status.json.
type ModelStatus struct {
	ID       string  `json:"id"`
	Version  string  `json:"version"`
	State    string  `json:"state"`
	Backend  string  `json:"backend,omitempty"`
	Threads  int     `json:"threads,omitempty"`
	Error    string  `json:"error,omitempty"`
	Runs     int     `json:"runs"`
	P50Ms    float64 `json:"p50ms,omitempty"`
	MemoryMB int     `json:"memoryMB"`
	SignedBy string  `json:"signedBy,omitempty"`
}

// Status is state/status.json, written by `run` on a change and every statusEvery, and read by `status` and `up`.
type Status struct {
	PID       int               `json:"pid"`
	Version   string            `json:"version"`
	StartedAt time.Time         `json:"startedAt"`
	UpdatedAt time.Time         `json:"updatedAt"`
	Policy    guest.Decision    `json:"policy"`
	Loading   bool              `json:"loading,omitempty"` // the policy lets it serve, but it has only chat models that still load
	Link      hub.LinkStatus    `json:"link"`
	Models    []ModelStatus     `json:"models"`
	Rejected  map[string]string `json:"rejected,omitempty"`
	// Quarantined are packages moved aside because their publisher key is no longer trusted.
	Quarantined []pkg.Quarantined `json:"quarantined,omitempty"`
	Recipe      string            `json:"recipe,omitempty"`
	Priority    string            `json:"priority"`
	PrioIssue   []string          `json:"priorityProblems,omitempty"`
	MemoryMB    int64             `json:"modelMemoryMB"`
	Runtime     string            `json:"runtime"`
	LLM         []llm.Status      `json:"llm,omitempty"`
	// Revocations is the signed revocation list and whether other owners' jobs are served (docs/REVOCATION.md).
	Revocations *RevStatus `json:"revocations,omitempty"`
}

// waitingUntil puts what the node waits for before the guest policy's reason, in the words of the hub's pages
// (server/internal/server/account_try.go). Any other reason stays as it is.
func waitingUntil(reason string) string {
	var until []string
	for _, w := range []struct{ word, until string }{
		{"on battery", "it is plugged in"},
		{"user active", "nobody uses this computer"},
		{"stay idle", "nobody uses this computer"},
		{"CPU busy", "other programs leave it idle"},
		{"hot (", "it has cooled down"},
	} {
		if strings.Contains(reason, w.word) {
			until = append(until, w.until)
		}
	}
	if until == nil {
		return reason
	}
	return "waiting until " + strings.Join(until, " and ") + " (" + reason + ")"
}

// Status is the current status.
func (n *Node) Status() Status {
	st := Status{PID: os.Getpid(), Version: n.Version, StartedAt: n.started, UpdatedAt: time.Now(), Priority: guest.Priority(),
		MemoryMB: n.usedMemMB.Load()}
	if info, err := runtime.Info(); err == nil {
		st.Runtime = fmt.Sprintf("tflite %s (%s, xnnpack %v)", info.Version, info.Library, info.XNNPACK)
	} else {
		st.Runtime = err.Error()
	}
	if l := n.link.Load(); l != nil {
		st.Link = l.Status()
	}
	for _, l := range n.chats() {
		st.LLM = append(st.LLM, l.Status())
	}
	st.Quarantined = n.quarantined()
	st.Revocations = n.revStatus(time.Now())
	n.mu.Lock()
	st.Policy, st.Rejected, st.Recipe, st.PrioIssue = n.decision, n.rejected, n.recipeMsg, n.prioIssue
	if !st.Policy.Serving {
		st.Policy.Reason = waitingUntil(st.Policy.Reason)
	}
	st.Loading = st.Policy.Serving && n.loadingLocked()
	for _, s := range n.sortedSlots() {
		if s.chat != nil { // in st.LLM
			continue
		}
		s.mu.Lock()
		ms := ModelStatus{ID: s.pkg.Manifest.ID, Version: s.pkg.Manifest.Version, State: s.state, Error: s.err, Runs: s.runs,
			MemoryMB: s.pkg.Manifest.MemoryMB, SignedBy: s.pkg.SignedBy}
		if s.model != nil {
			ms.Backend, ms.Threads = s.model.Backend, s.model.Threads
			ms.P50Ms = runtime.Percentile(s.times, 50)
		}
		s.mu.Unlock()
		st.Models = append(st.Models, ms)
	}
	n.mu.Unlock()
	return st
}

// ---- run ----

// Sealing key states (SealingKeys).
const (
	KeysOpen = "open"
	KeysOff  = "off (AIGW_SEALING=off)"
	// KeysUnprovable prefixes a failure that says nothing about this binary: the lock is held by another process or
	// the key file could not be written or read here (full disk, read-only or no permission, quota, I/O error).
	KeysUnprovable = "not provable here: "
	// KeysUnavailable prefixes any other failure (a key file this binary cannot use): a defect of this version.
	KeysUnavailable = "unavailable: "
)

// keysFailed is the SealingKeys state of a failed jobkey.Open. jobkey.Open takes a lock and rewrites the key file,
// so its errors include ones of the machine, not of the binary.
func keysFailed(err error) string {
	for _, e := range []syscall.Errno{syscall.EAGAIN, syscall.EWOULDBLOCK, syscall.ENOSPC, syscall.EDQUOT, syscall.EROFS,
		syscall.EACCES, syscall.EPERM, syscall.EIO, syscall.EMFILE, syscall.ENFILE} {
		if errors.Is(err, e) {
			return KeysUnprovable + err.Error()
		}
	}
	return KeysUnavailable + err.Error()
}

// SealingKeys says how Serve's jobkey.Open went: "" before Serve got to it, KeysOpen, KeysOff, or KeysUnprovable /
// KeysUnavailable and the error.
func (n *Node) SealingKeys() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.keysState
}

func (n *Node) setKeysState(s string) {
	n.mu.Lock()
	n.keysState = s
	n.mu.Unlock()
}

// Serve runs until ctx ends: guest policy loop, hub link, status file.
func (n *Node) Serve(ctx context.Context) error {
	if n.Creds == nil || n.Creds.Token == "" {
		return errors.New("not paired: run `kinherd-node pair --hub https://<hub>` first")
	}
	if err := n.Creds.Pin.CheckLink(n.Creds.WSURL, n.Creds.Pin.CertSHA256); err != nil {
		return err
	}
	name := n.Settings.Name
	if name == "" {
		name = n.Facts.Model
	}
	link := &hub.Link{URL: n.Creds.WSURL, Token: n.Creds.Token, CertSHA256: n.Creds.Pin.CertSHA256, Name: name, AppVersion: n.Version,
		Device: n.Facts, Backend: n, MaxInFlight: n.Settings.MaxInFlight, Log: n.Log, LAN: n.Creds.LAN}
	if !strings.EqualFold(os.Getenv("AIGW_SEALING"), "off") { // end-to-end sealing (docs/E2E.md)
		if keys, err := jobkey.Open(n.Paths.Config); err != nil {
			n.setKeysState(keysFailed(err))
			n.Log.Warn("sealing keys unavailable; sealed jobs will be refused", "err", err)
		} else {
			defer keys.Close() // an update trial starts once Serve returns and must open the same keys
			link.JobKeys = keys
			n.setKeysState(KeysOpen)
			n.Log.Info("sealing enabled", "kid", keys.Bundle().KID, "device", sealing.Short(keys.Fingerprint()))
		}
	} else {
		n.setKeysState(KeysOff)
	}
	if !strings.EqualFold(os.Getenv("AIGW_MDNS"), "off") {
		// a stale remembered LAN list: look for the hub on the LAN before falling back to the public URL
		link.Discover = discover.Endpoints(discover.MDNS, 2*time.Second)
	}
	link.OnLAN = func(eps []hub.Endpoint) { // kept so the next start reaches the hub on the LAN without the internet
		n.updateCreds(func(c *config.Credentials) { c.LAN = eps })
	}
	jobDone := make(chan struct{}, 1) // a job finished: write status.json soon, so `status` shows the counters
	link.OnJob = func() {
		select {
		case jobDone <- struct{}{}:
		default:
		}
	}
	link.Protections = n.protections
	if n.Settings.SendProbe && n.lastProbe() != nil {
		link.Probe = n.lastProbe
	}
	n.link.Store(link)

	env := probe.LiveEnv(n.Paths.Data)
	sampler := guest.NewSampler(env)
	sampler.Helpers = n.llmPIDs
	// What the policy does not ask for is not looked up: on a Mac each of these starts a program at every look.
	if !n.Settings.Policy.RequireIdle {
		sampler.Loginctl, sampler.HIDIdle = nil, nil
	}
	if !n.Settings.Policy.RequireAC {
		sampler.Power = nil
	}
	g := guest.NewGuard(n.Settings.Policy, time.Now())
	every := time.Duration(max(0.5, n.Settings.Policy.CheckSeconds) * float64(time.Second))
	work, stopWork := context.WithCancel(context.WithoutCancel(ctx)) // goes on after ctx until the jobs are done
	defer stopWork()
	n.work = work
	sampled := time.Now()
	d, _ := g.Update(sampled, sampler.Sample(sampled))
	n.SetDecision(d)

	var wg sync.WaitGroup
	for _, l := range n.llms {
		wg.Add(1)
		go func() { defer wg.Done(); l.Run(work) }()
	}
	n.runChats(&wg)
	wg.Add(1)
	go func() { defer wg.Done(); link.Run(work) }()
	wg.Add(1)
	go func() { defer wg.Done(); n.revocationLoop(work, n.welcomed) }() // revocation.go
	statusPath := filepath.Join(n.Paths.State, "status.json")
	look := min(every, lookEvery)
	tick := time.NewTicker(look)
	defer tick.Stop()
	loading := time.NewTicker(loadingEvery)
	defer loading.Stop()
	ready, said, written, jobs := n.llmReady(), "", time.Time{}, false // jobs: some finished since written
	write := func(st Status) {
		if err := config.WriteSnapshot(statusPath, st); err != nil {
			n.Log.Warn("cannot write status", "err", err)
		}
		written, jobs = time.Now(), false
	}
	stop := ctx.Done()
	var result error
	var idle <-chan struct{} // closed when a stopping node may end
	for {
		var load <-chan time.Time
		if n.llmLoading() { // asked before llmReady: one that loads in between is seen at the next look
			load = loading.C
		}
		if r := n.llmReady(); r != ready { // a chat model finished loading or went away: tell the hub now
			ready = r
			n.nudge()
		}
		age := time.Since(written)
		if s := n.summary(); s != said || age >= statusEvery || jobs && age >= jobsEvery {
			said = s
			write(n.Status())
		}
		select {
		case <-stop:
			stop, idle = nil, n.finishJobs()
		case <-idle:
			stopWork()
			n.runChats(nil)
			wg.Wait()
			st := n.Status()
			st.Link.State = hub.StateStopped
			write(st)
			return result
		case <-jobDone:
			jobs = true
		case <-load:
		case now := <-tick.C:
			if now.Sub(sampled) >= sampleEvery(every, n.serving.Load())-look/2 {
				sampled = now
				d, _ := g.Update(now, sampler.Sample(now))
				n.SetDecision(d)
			}
			n.reloadTrust() // trust.json edited while running
			n.startRecipe() // one that waits for its next try
			if stop != nil && n.WatchPairing {
				if result = n.pairingChange(); result != nil {
					n.Log.Info("stopping: " + result.Error())
					stop, idle = nil, n.finishJobs()
				}
			}
		}
	}
}

const (
	// statusEvery is how often status.json is written when nothing changes; its readers take up to 30 s as alive.
	statusEvery = 15 * time.Second
	// jobsEvery is how often finished jobs alone may write it. The last ones of a burst wait for the next look.
	jobsEvery = time.Second
	// lookEvery is how often the node looks for changes: the link, the pairing, trust.json, a recipe that is due.
	lookEvery = 2 * time.Second
	// pausedEvery is how often a paused node looks whether it may serve: each look starts a program (loginctl, or
	// pmset and ioreg). A serving node looks every policy.checkSeconds, so it still pauses at once.
	pausedEvery = 10 * time.Second
	// loadingEvery is how often the node looks at a chat model that loads.
	loadingEvery = 250 * time.Millisecond
)

// sampleEvery is how often the guest policy looks at the machine.
func sampleEvery(check time.Duration, serving bool) time.Duration {
	if serving {
		return check
	}
	return max(check, pausedEvery)
}

// finishMax is how long a stopping node waits for its running jobs (a chat answer takes up to 10 minutes).
const finishMax = 10 * time.Minute

// finishJobs tells the hub that the node has no models and does not serve any more, and returns a channel that
// closes once no job runs, after finishMax, or when Hurry says so.
func (n *Node) finishJobs() <-chan struct{} {
	n.mu.Lock()
	n.stopping.Store(true)
	d := &n.decision // for the status and the hub; n.serving stays the policy's, for the jobs that still run
	d.Serving, d.Reason, d.Since, d.ResumeAt = false, "stopping once the running jobs are done", time.Now(), time.Time{}
	n.mu.Unlock()
	for _, l := range n.chats() { // a start ends here: the stop may have ended the check of its sandbox too
		l.StartNoMore()
	}
	n.nudge()
	link, done := n.link.Load(), make(chan struct{})
	go func() {
		defer close(done)
		if link.Idle() {
			return
		}
		n.Log.Info("stopping once the running jobs are done")
		end := time.NewTimer(finishMax)
		defer end.Stop()
		look := time.NewTicker(50 * time.Millisecond)
		defer look.Stop()
		for !link.Idle() {
			select {
			case <-n.Hurry:
				return
			case <-end.C:
				return
			case <-look.C:
			}
		}
	}()
	return done
}

// llmLoading reports whether a chat model is on its way to serve.
func (n *Node) llmLoading() bool {
	for _, l := range n.chats() {
		if l.Active() && !l.Ready() {
			return true
		}
	}
	return false
}

// summary changes when status.json is worth writing at once: the link, the policy's verdict, a model or the recipe.
func (n *Node) summary() string {
	ls := n.link.Load().Status()
	s := fmt.Sprintln(ls.State, ls.URL, ls.Pending, ls.LastError, ls.RetryAt, ls.Sealing, n.serving.Load(), n.stopping.Load())
	for _, l := range n.chats() {
		st := l.Status()
		s += fmt.Sprintln(st.ID, st.State, st.PID, st.Error, st.Waiting)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return s + n.recipeMsg
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
