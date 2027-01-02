// SPDX-License-Identifier: Apache-2.0

// Package nodes is the hub's view of its model nodes and the router that sends each inference to one of them.
//
// Nodes arrive two ways: over an outbound WebSocket the node opens to the hub (GET /v1/nodes/connect, the normal
// case: works behind NAT and on mobile data), or by the phone hub's HTTPS heartbeat (POST /v1/nodes/register), in
// which case the hub calls the node back over HTTPS pinned to the certificate it reported.
//
// Routing: among online nodes that offer the model, prefer state "loaded", then the lowest EWMA latency for that
// model, then the fewest requests in flight; nodes that fail on the model (state "error", or a 500 or 502 in the last
// failedFor) come last, and an idle node may go before a busy faster one (routeOrderLocked). A node never has more than
// MaxInFlight requests at once (callers wait up to QueueWait for a free slot, then get 429 busy). Before anything of the
// answer was delivered, a transport failure (connection lost, unreachable) is retried on the other nodes, once each, and
// so is a node's own 429 or 503 while another node is free; a sealed run stays with its node. Every other answer of a
// node, even an error, and a timeout are final.
package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

// Sources of a node.
const (
	SourceWebSocket  = "websocket"
	SourceRegistered = "registered"
)

// ModelID is the model id syntax of the phone hub (docs/MODEL_PACKAGE.md).
var ModelID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ErrTransport marks failures where the request may not have reached the node: safe to retry elsewhere.
var ErrTransport = errors.New("transport")

// ErrTimeout marks a node that did not answer in time.
var ErrTimeout = errors.New("timeout")

// ErrCanceled marks a run abandoned because the caller's context was canceled (the client went away). It says
// nothing about the node: it is not counted as a node failure, does not mark the node down, and is not retried.
var ErrCanceled = errors.New("canceled by caller")

// ctxErr maps a done context to ErrCanceled or ErrTimeout.
func ctxErr(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ErrCanceled
	}
	return ErrTimeout
}

// transport sends one run to one node.
type transport interface {
	run(ctx context.Context, model, contentType string, body []byte) (Answer, error)
	close(code int, reason string)
}

// Answer is a node's reply to one run.
type Answer struct {
	Status     int
	Body       []byte // JSON
	RetryAfter int
	Usage      *protocol.Usage // tokens the node reported (WebSocket result "usage"); nil = not counted
}

// Node is one connected or registered model node.
type Node struct {
	Name       string
	KeyID      int64 // the node key it authenticated with (0 in tests)
	Source     string
	Label      string
	AppVersion string
	Device     protocol.Device
	RemoteIP   string
	// LANLink: the hub reaches this node over the owner's LAN (a WebSocket link that came in over the LAN, or an
	// HTTPS node whose URL is a private IP literal). Only such nodes serve local-only keys over the relay.
	LANLink bool
	// HTTPS-registered nodes only.
	URL        string
	CertSha256 string
	Capacity   map[string]float64

	ConnectedAt time.Time

	t transport

	// guarded by Manager.mu
	models        []protocol.Model
	queue         int
	inflight      int
	ewma          map[string]float64
	failed        map[string]time.Time // model → until when the node is tried last for it (failedFor)
	lastSeen      time.Time
	served        int64
	failures      int64
	lastErr       string
	direct        *directInfo            // LAN endpoints for direct connections (docs/DIRECT.md), nil when none
	down          bool                   // HTTPS node failed at the transport level; back on its next heartbeat
	pending       bool                   // paired but not approved by an admin yet: connected, never routed (guarded by mu)
	protect       *protocol.Protections  // owner protections from hello / heartbeat; nil = none reported
	features      []string               // hello "features" (protocol.Feature*); set before attach, read-only after
	jobKey        *sealing.JobKey        // proven job key for sealed runs (docs/E2E.md, nodes/sealing.go); nil = none
	jobKeyPrev    *sealing.JobKey        // the job key before the last rotation, routable until it expires
	jobKeyPending *sealing.JobKey        // the hello bundle until its jobKeyProof arrives
	sealNonce     string                 // the welcome's sealingNonce the proof must sign
	buyers        map[string]*buyerKey   // per-buyer job keys by buyer pseudonym (buyerkeys.go), bounded
	buyerFetch    map[string]*buyerFetch // jobKeyFor frames waiting for their answer
	buyerMiss     map[string]time.Time   // buyers whose last request failed → not asked again before then
	sendSlots     chan struct{}          // jobKeyFor frames being written to this node (buyerkeys.go)
	seenSaved     time.Time              // when lastSeen was last handed to OnSeen

	pendingFlag atomic.Bool // the same, readable without the manager's lock

	// PushMu is held while the hub builds one of its lists (trust updates, revocations, recipes) for this connection and
	// sends it, so that an older list never arrives last.
	PushMu sync.Mutex
	// RecipesOwed (guarded by PushMu): the hub could not read its recipes for this connection and tries again.
	RecipesOwed bool
	// TrustOwed is the same for the trust updates.
	TrustOwed bool
}

// HasFeature reports whether the node announced protocol feature f in its hello.
func (n *Node) HasFeature(f string) bool {
	for _, x := range n.features {
		if x == f {
			return true
		}
	}
	return false
}

// perBuyer: the node offers per-buyer job keys (both features; buyerkeys.go).
func (n *Node) perBuyer() bool {
	return n.HasFeature(protocol.FeaturePerBuyerKeys) && n.HasFeature(protocol.FeatureSealAlias)
}

// Pending reports whether the node waits for an admin's approval.
func (n *Node) Pending() bool { return n.pendingFlag.Load() }

// Config tunes the manager.
type Config struct {
	HubName     string
	MaxInFlight int
	Offline     time.Duration
	MaxNodes    int
	QueueWait   time.Duration
	LAN         []protocol.LANEndpoint // advertised in every welcome (SetLAN replaces it)
	// LogIP, if set, rewrites a node's address for log lines (hosted mode truncates it).
	LogIP func(ip string) string
}

// Manager tracks nodes and routes runs. Safe for concurrent use.
type Manager struct {
	cfg Config
	lan atomic.Pointer[[]protocol.LANEndpoint] // the LAN endpoints welcomes advertise
	now func() time.Time

	mu      sync.Mutex
	nodes   map[string]*Node
	changed chan struct{}        // closed and replaced whenever a slot frees or nodes change
	revoked map[int64]bool       // node keys revoked while the hub runs: never attach again
	pending map[*wsSession]int64 // every live WebSocket session (handshaking or attached) → its key id
	kidIdx  map[string]keyOwner  // proven kids (own and per-buyer) → holder (buyerkeys.go)
	devIdx  map[string]keyOwner  // proven device keys (alg and pub) → holder

	// OnBenchmark, if set, receives benchmark frames (called outside the lock).
	OnBenchmark func(n *Node, b protocol.Benchmark)
	// OnWelcome, if set, is called (in its own goroutine) once a WebSocket node has been welcomed.
	OnWelcome func(n *Node)
	// OnProbe, if set, receives the raw hello "probe" (in its own goroutine, after the welcome).
	OnProbe func(n *Node, raw json.RawMessage)
	// OnRecipeStatus, if set, receives recipeStatus frames.
	OnRecipeStatus func(n *Node, st protocol.RecipeStatus)
	// OnRun, if set, observes every attempt (node, model, status or 0 on transport error, duration).
	OnRun func(node, model string, status int, d time.Duration)
	// OnDeviceKey, if set, receives the job key bundle a node just proved it holds the device key of (in its own
	// goroutine), so the hub can remember the device key clients pin.
	OnDeviceKey func(n *Node, k sealing.JobKey)
	// OnDirectUsage, if set, receives directUsage frames of approved nodes.
	OnDirectUsage func(n *Node, u protocol.DirectUsage)
	// Reserved, if set, reports model ids nodes may not offer (the hub's OpenAI aliases of cloud models, so a node
	// cannot shadow them); such models are dropped from hellos, heartbeats and registrations. Set before serving.
	Reserved func(id string) bool
	// CancelGrace is how long a cancelled run waits for the node's final result (with the tokens it used so far)
	// on nodes with protocol.FeatureCancel (default 2 s).
	CancelGrace time.Duration
	// TicketKeys, if set, returns the ticket keys for the welcome (active first; empty = direct connections off).
	TicketKeys func() []protocol.TicketKey
	// SealAlias, if set, returns the alias other accounts know a node by (welcome "sealAlias", sent only to nodes
	// that announced protocol.FeatureSealAlias; docs/E2E.md §3, "Seller alias").
	SealAlias func(name string, keyID int64) string
	// PerBuyerCache bounds the per-buyer job keys kept per node connection (DefaultPerBuyerCache when ≤ 0), and
	// PerBuyerTimeout is how long BuyerJobKey waits for a node's answer (DefaultPerBuyerTimeout when ≤ 0).
	PerBuyerCache   int
	PerBuyerTimeout time.Duration
	// Blocked, if set, reports models nobody may be routed to (a signed revocation list names them,
	// docs/REVOCATION.md). Such models are never candidates. Called under the manager's lock: it must not call back.
	Blocked func(mo protocol.Model) bool
	// Revocations, if set, reports whether the hub publishes revocation lists (welcome "revocations": nodes then
	// stop serving other owners while their list is missing or stale).
	Revocations func() bool
	// OnSeen, if set, records when a keyed node was last seen (called outside the lock): on attach, on detach and
	// at most once per seenEvery on heartbeats, so the time outlives the live registry.
	OnSeen func(keyID int64, t time.Time)

	writeStall, writeMax time.Duration // limits of one message to a node (wsSession.write); tests shorten them
}

// WriteMax bounds one message to a node. A message that has begun is finished even when its run's time is up, so a run
// can end this much after its context.
const WriteMax = 2 * time.Minute

// NewManager returns an empty manager.
func NewManager(cfg Config) *Manager {
	if cfg.MaxInFlight < 1 {
		cfg.MaxInFlight = 2
	}
	if cfg.Offline <= 0 {
		cfg.Offline = 90 * time.Second
	}
	if cfg.MaxNodes < 1 {
		cfg.MaxNodes = 64
	}
	if cfg.QueueWait <= 0 {
		cfg.QueueWait = 10 * time.Second
	}
	m := &Manager{cfg: cfg, now: time.Now, nodes: map[string]*Node{}, changed: make(chan struct{}), revoked: map[int64]bool{},
		pending: map[*wsSession]int64{}, kidIdx: map[string]keyOwner{}, devIdx: map[string]keyOwner{},
		writeStall: 30 * time.Second, writeMax: WriteMax}
	m.SetLAN(cfg.LAN)
	return m
}

// SetLAN replaces the LAN endpoints advertised in welcomes (the hub re-detects its addresses while it runs);
// connected nodes learn them with their next welcome.
func (m *Manager) SetLAN(eps []protocol.LANEndpoint) {
	eps = append([]protocol.LANEndpoint(nil), eps...)
	m.lan.Store(&eps)
}

// LAN returns the advertised LAN endpoints.
func (m *Manager) LAN() []protocol.LANEndpoint {
	if p := m.lan.Load(); p != nil && len(*p) > 0 {
		return *p
	}
	return nil
}

// SetClock replaces the time source (tests).
func (m *Manager) SetClock(f func() time.Time) { m.mu.Lock(); m.now = f; m.mu.Unlock() }

func (m *Manager) signal() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// sanitizeModels is sanitizeModels without the ids Reserved claims (they are ignored, with a log line).
func (m *Manager) sanitizeModels(in []protocol.Model) ([]protocol.Model, error) {
	out, err := sanitizeModels(in)
	if err != nil || m.Reserved == nil {
		return out, err
	}
	keep := out[:0]
	for _, mo := range out {
		if m.Reserved(mo.ID) {
			slog.Warn("node model ignored: the id is reserved on this hub (an openai.models alias)", "model", mo.ID)
			continue
		}
		keep = append(keep, mo)
	}
	return keep, nil
}

func sanitizeModels(in []protocol.Model) ([]protocol.Model, error) {
	if len(in) > 256 {
		return nil, errors.New("models: at most 256")
	}
	out := make([]protocol.Model, 0, len(in))
	seen := map[string]bool{}
	for i, mo := range in {
		if !ModelID.MatchString(mo.ID) {
			return nil, fmt.Errorf("models[%d].id: invalid", i)
		}
		if seen[mo.ID] {
			continue
		}
		seen[mo.ID] = true
		mo.Version, mo.Task, mo.Backend, mo.State, mo.Name = trunc(mo.Version, 64), trunc(mo.Task, 64), trunc(mo.Backend, 128), trunc(mo.State, 32), trunc(mo.Name, 128)
		mo.ManifestSHA256 = trunc(mo.ManifestSHA256, 64)
		if len(mo.Input) > 4096 {
			mo.Input = nil
		}
		if len(mo.Output) > 4096 {
			mo.Output = nil
		}
		out = append(out, mo)
	}
	return out, nil
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ErrRevoked refuses a node whose key was revoked, or disabled while it connected.
var ErrRevoked = errors.New("node key revoked")

// attach adds n, replacing (and returning) any node of the same name. The revocation check happens under the same
// lock as RevokeKey, so a session that authenticated before a revoke can never attach after it.
//
// One live connection per node key: a node of another name holding the same key (the key was renamed while the
// old session lived) is detached too and returned in also, so its session is closed with CloseReplaced. The newest
// connection wins, so a node that reconnects after a network change is never locked out by its half-dead socket.
func (m *Manager) attach(n *Node, models []protocol.Model) (old *Node, also []*Node, err error) {
	var seenAt time.Time
	full := false
	defer func() { // after the unlock below
		if full {
			slog.Warn("node refused: the hub is at its cap of connected nodes (nodes.maxNodes, AIGW_NODES_MAX)", "node", n.Name, "maxNodes", m.cfg.MaxNodes)
		}
		if !seenAt.IsZero() {
			m.seen(n.KeyID, seenAt)
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()
	s, _ := n.t.(*wsSession)
	if n.KeyID != 0 && (m.revoked[n.KeyID] || s != nil && s.dropped) {
		return nil, nil, ErrRevoked
	}
	m.pruneLocked()
	if n.KeyID != 0 {
		for name, o := range m.nodes {
			if name != n.Name && o.KeyID == n.KeyID {
				delete(m.nodes, name)
				also = append(also, o)
			}
		}
	}
	old = m.nodes[n.Name]
	if old == nil && len(m.nodes) >= m.cfg.MaxNodes {
		for _, o := range also { // refused: the other sessions keep their place
			m.nodes[o.Name] = o
		}
		full = true
		return nil, nil, fmt.Errorf("too many nodes (%d)", m.cfg.MaxNodes)
	}
	n.models = models
	n.lastSeen = m.now()
	if n.ConnectedAt.IsZero() {
		n.ConnectedAt = n.lastSeen
	}
	n.ewma = map[string]float64{}
	if old != nil {
		for k, v := range old.ewma {
			n.ewma[k] = v
		}
	}
	m.nodes[n.Name] = n
	m.signal()
	n.seenSaved, seenAt = n.lastSeen, n.lastSeen
	return old, also, nil
}

// seenEvery is how often heartbeats refresh the stored last-seen time.
const seenEvery = time.Minute

// seen hands t to OnSeen; callers must not hold m.mu.
func (m *Manager) seen(keyID int64, t time.Time) {
	if keyID != 0 && m.OnSeen != nil {
		m.OnSeen(keyID, t)
	}
}

// detach removes n if it is still the registered node of its name.
func (m *Manager) detach(n *Node) {
	m.mu.Lock()
	if m.nodes[n.Name] == n {
		delete(m.nodes, n.Name)
		m.signal()
	}
	t := n.lastSeen
	m.mu.Unlock()
	m.seen(n.KeyID, t)
	m.endBuyerFetches(n)
}

func (m *Manager) touch(n *Node, models []protocol.Model, queue *int) {
	m.heartbeat(n, models, queue, nil, nil, false)
}

// heartbeat is touch that also replaces the protections when protect is not nil and the direct advertisement when setDirect is
// true. All of it changes at once: a device that serves again is never routed by the list it had while it waited.
func (m *Manager) heartbeat(n *Node, models []protocol.Model, queue *int, protect *protocol.Protections, d *directInfo, setDirect bool) {
	m.mu.Lock()
	n.lastSeen = m.now()
	if n.lastSeen.Sub(n.seenSaved) >= seenEvery {
		n.seenSaved = n.lastSeen
		defer m.seen(n.KeyID, n.lastSeen)
	}
	defer m.mu.Unlock()
	n.down = false
	if setDirect {
		n.direct = d
	}
	if protect != nil {
		n.protect = protect
	}
	if models != nil {
		n.models = models
	}
	if queue != nil {
		n.queue = *queue
	}
	m.signal()
}

// pruneLocked drops HTTPS-registered nodes whose last heartbeat is older than Offline (WebSocket nodes are closed
// by their own watchdog).
func (m *Manager) pruneLocked() {
	now := m.now()
	for name, n := range m.nodes {
		if n.Source == SourceRegistered && now.Sub(n.lastSeen) > m.cfg.Offline {
			delete(m.nodes, name)
		}
	}
}

func (m *Manager) onlineLocked(n *Node, now time.Time) bool {
	return !n.down && now.Sub(n.lastSeen) <= m.cfg.Offline
}

// routableLocked: online, approved, and not paused by its owner protections. A node that reports protections with
// serving false gets no jobs even while its heartbeat still lists models (docs/NODE_PROTOCOL.md, "Owner protections"),
// so a node may keep reporting what it has installed while it pauses.
func (m *Manager) routableLocked(n *Node, now time.Time) bool {
	return !n.pending && m.onlineLocked(n, now) && !paused(n.protect)
}

// paused: the node reports protections and says it does not serve now (nil = none reported: not paused).
func paused(p *protocol.Protections) bool { return p != nil && !p.Serving }

// Approve clears the pending state of every node using key id and returns them.
func (m *Manager) Approve(keyID int64) []*Node {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Node
	for _, n := range m.nodes {
		if n.KeyID == keyID && n.pending {
			n.pending = false
			n.pendingFlag.Store(false)
			out = append(out, n)
		}
	}
	if len(out) > 0 {
		m.signal()
	}
	return out
}

func hasModel(n *Node, id string) (protocol.Model, bool) {
	for _, mo := range n.models {
		if mo.ID == id {
			return mo, true
		}
	}
	return protocol.Model{}, false
}

// failedFor is how long a node that answered 500 or 502 for a model is tried last for it.
const failedFor = 30 * time.Second

// tier orders the candidates for mo before their latency: loaded, not loaded, and last those that fail on it, which
// would otherwise look fast for ever (latency is learned from successes only).
func (n *Node) tier(mo protocol.Model, now time.Time) int {
	switch {
	case mo.State == "error" || now.Before(n.failed[mo.ID]):
		return 2
	case mo.State != "loaded":
		return 1
	}
	return 0
}

// candidatesLocked returns online nodes offering id, best first.
func (m *Manager) candidatesLocked(id string) []*Node {
	m.pruneLocked()
	now := m.now()
	var c []*Node
	for _, n := range m.nodes {
		if !m.routableLocked(n, now) {
			continue
		}
		if mo, ok := hasModel(n, id); ok && (m.Blocked == nil || !m.Blocked(mo)) {
			c = append(c, n)
		}
	}
	sort.Slice(c, func(i, j int) bool {
		a, b := c[i], c[j]
		ma, _ := hasModel(a, id)
		mb, _ := hasModel(b, id)
		if ta, tb := a.tier(ma, now), b.tier(mb, now); ta != tb {
			return ta < tb
		}
		if a.ewma[id] != b.ewma[id] {
			return a.ewma[id] < b.ewma[id]
		}
		if a.inflight != b.inflight {
			return a.inflight < b.inflight
		}
		return a.Name < b.Name
	})
	return c
}

// idleSlowerMax bounds how much slower (latency EWMA) an idle node may be than a busy best node and still go first:
// a request waits behind the whole run of a busy node, but a far slower node can take longer than that wait.
const idleSlowerMax = 2.0

// routeOrderLocked is candidatesLocked for routing: when the best node is busy and an idle node of the same load
// state is at most idleSlowerMax times slower, that idle node goes first (the rest keep their order). A second
// request then runs at once on a free node instead of queuing behind the first on the busy one.
//
// With a market Selector this order reaches routing only through Candidate.Rank: it decides for "fastest", for
// "cheapest" ties and for "balanced" at equal prices; "balanced" over nodes at different prices orders by latency
// x quote, so a busy faster node still wins there. The promotion is also decided over all candidates before the
// buyer's filter, so when the best node is one this buyer may not use, nothing is promoted.
func (m *Manager) routeOrderLocked(id string) []*Node {
	c := m.candidatesLocked(id)
	if len(c) < 2 || c[0].inflight == 0 {
		return c
	}
	m0, _ := hasModel(c[0], id)
	e0 := c[0].ewma[id]
	for j := 1; j < len(c); j++ {
		mj, _ := hasModel(c[j], id)
		if now := m.now(); c[j].tier(mj, now) != c[0].tier(m0, now) {
			break // sorted: no node of the same tier follows
		}
		if c[j].inflight != 0 || c[j].ewma[id] > idleSlowerMax*e0 {
			continue
		}
		idle := c[j]
		copy(c[1:j+1], c[:j])
		c[0] = idle
		break
	}
	return c
}

// Has reports whether an online node offers id.
func (m *Manager) Has(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.candidatesLocked(id)) > 0
}

// Model returns the best node's description of id.
func (m *Manager) Model(id string) (protocol.Model, []string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.candidatesLocked(id)
	if len(c) == 0 {
		return protocol.Model{}, nil, false
	}
	mo, _ := hasModel(c[0], id)
	names := make([]string, len(c))
	for i, n := range c {
		names[i] = n.Name
	}
	return mo, names, true
}

// CatalogEntry is one model id with the nodes that offer it (best first).
type CatalogEntry struct {
	Model protocol.Model
	Nodes []string
}

// Catalog lists every model offered by an online node, by id.
func (m *Manager) Catalog() []CatalogEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	now := m.now()
	ids := map[string]bool{}
	for _, n := range m.nodes {
		if !m.routableLocked(n, now) {
			continue
		}
		for _, mo := range n.models {
			ids[mo.ID] = true
		}
	}
	out := make([]CatalogEntry, 0, len(ids))
	for id := range ids {
		c := m.candidatesLocked(id)
		if len(c) == 0 {
			continue
		}
		mo, _ := hasModel(c[0], id)
		e := CatalogEntry{Model: mo}
		for _, n := range c {
			e.Nodes = append(e.Nodes, n.Name)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model.ID < out[j].Model.ID })
	return out
}

// Info is a point-in-time view of one node.
type Info struct {
	Name, Source, Label, AppVersion, RemoteIP, URL, CertSha256, LastError string
	Device                                                                protocol.Device
	Capacity                                                              map[string]float64
	Models                                                                []protocol.Model
	Queue, InFlight                                                       int
	Online, Pending, LANLink                                              bool
	KeyID                                                                 int64
	ConnectedAt, LastSeen                                                 time.Time
	LatencyMS                                                             map[string]float64
	Served, Failures                                                      int64
	Direct                                                                *protocol.Direct // admin only
	Protections                                                           *protocol.Protections
	JobKey                                                                *sealing.JobKey // nil: takes no sealed runs
	PerBuyer                                                              bool            // offers per-buyer job keys (buyerkeys.go)
}

// Snapshot lists all nodes by name.
func (m *Manager) Snapshot() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	now := m.now()
	out := make([]Info, 0, len(m.nodes))
	for _, n := range m.nodes {
		lat := make(map[string]float64, len(n.ewma))
		for k, v := range n.ewma {
			lat[k] = v
		}
		out = append(out, Info{Name: n.Name, Source: n.Source, Label: n.Label, AppVersion: n.AppVersion, RemoteIP: n.RemoteIP, URL: n.URL,
			CertSha256: n.CertSha256, LastError: n.lastErr, Device: n.Device, Capacity: n.Capacity, Models: append([]protocol.Model(nil), n.models...),
			Queue: n.queue, InFlight: n.inflight, Online: m.onlineLocked(n, now), Pending: n.pending, LANLink: n.LANLink, KeyID: n.KeyID, ConnectedAt: n.ConnectedAt, LastSeen: n.lastSeen,
			LatencyMS: lat, Served: n.served, Failures: n.failures, Direct: n.direct.public(),
			Protections: copyProtections(n.protect), JobKey: n.jobKey, PerBuyer: n.perBuyer()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Now is the manager's clock.
func (m *Manager) Now() time.Time { m.mu.Lock(); defer m.mu.Unlock(); return m.now() }

// ForgetModel drops id from a node's list (it said model_not_found).
func (m *Manager) ForgetModel(node, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[node]
	if n == nil {
		return
	}
	var left []protocol.Model
	for _, mo := range n.models {
		if mo.ID != id {
			left = append(left, mo)
		}
	}
	n.models = left
}

// RunError is a routing failure with the API error to return.
type RunError struct {
	Code       apierr.Code
	Message    string
	RetryAfter int
	Node       string
}

func (e *RunError) Error() string { return e.Code.Name + ": " + e.Message }

// Routed is a node's answer plus which node gave it, how long the node took and how the request got there
// (protocol.PathHubLAN or protocol.PathHubPublic).
type Routed struct {
	Answer
	Node     string
	Duration time.Duration
	Path     string
}

type clientLANKey struct{}

// WithClientLAN records in ctx whether the client reached the hub over the LAN, so a run can tell its path.
func WithClientLAN(ctx context.Context, lan bool) context.Context {
	return context.WithValue(ctx, clientLANKey{}, lan)
}

func clientLAN(ctx context.Context) bool { v, _ := ctx.Value(clientLANKey{}).(bool); return v }

type otherOwnerKey struct{}

// WithOtherOwner records in ctx how to tell whether a node (by its key id) belongs to another owner than the
// caller: the run frame then says "otherOwner": true, so a node whose revocation list is stale can refuse it
// (docs/REVOCATION.md). Every run needs it: without it the job counts as another owner's.
func WithOtherOwner(ctx context.Context, other func(keyID int64) bool) context.Context {
	return context.WithValue(ctx, otherOwnerKey{}, other)
}

type runOtherKey struct{}

// runOtherOwner is what RunSelect resolved for the node it chose: whether the job is for another owner.
func runOtherOwner(ctx context.Context) bool {
	v, ok := ctx.Value(runOtherKey{}).(bool)
	return v || !ok
}

// HeaderOtherOwner tells a node registered over HTTPS whether a job is for another owner ("1" or "0", always sent).
const HeaderOtherOwner = "X-Kinherd-Other-Owner"

func otherOwnerOf(ctx context.Context, keyID int64) bool {
	f, _ := ctx.Value(otherOwnerKey{}).(func(int64) bool)
	return f == nil || f(keyID)
}

// RunPath is the path of a relayed run: hub-lan only when the client reached the hub over the LAN and the node's
// link is on the LAN too.
func RunPath(clientLAN, nodeLAN bool) string {
	if clientLAN && nodeLAN {
		return protocol.PathHubLAN
	}
	return protocol.PathHubPublic
}

// Candidate is a routable node offering a model, in the hub's own ranking order (Rank 0 is best).
type Candidate struct {
	Name      string
	KeyID     int64
	Rank      int
	Model     protocol.Model
	Device    protocol.Device
	LatencyMS float64 // live EWMA, 0 = not measured yet
	// Protected: the node reports owner protections (hello "protections"); the market offers only such nodes to
	// other owners.
	Protected bool
	// LAN: the node's link to the hub stays on the owner's LAN (Node.LANLink).
	LAN bool
	// SealAlias: the node announced protocol.FeatureSealAlias (it opens requests bound to its alias).
	SealAlias bool
	// PerBuyer: the node announced protocol.FeaturePerBuyerKeys and protocol.FeatureSealAlias (it shows each buyer
	// pseudonym its own job key, buyerkeys.go).
	PerBuyer bool
	// Revocations: the node announced protocol.FeatureRevocations (it applies signed revocation lists).
	Revocations bool
	// SealedOthers: the node announced protocol.FeatureSealedOthers (it refuses unsealed chats of other owners).
	SealedOthers bool
}

// candidateOf is node n offering mo, at place rank. Called under Manager.mu.
func candidateOf(n *Node, mo protocol.Model, rank int) Candidate {
	return Candidate{Name: n.Name, KeyID: n.KeyID, Rank: rank, Model: mo, Device: n.Device, LatencyMS: n.ewma[mo.ID], Protected: n.protect != nil, LAN: n.LANLink,
		SealAlias: n.HasFeature(protocol.FeatureSealAlias), PerBuyer: n.perBuyer(), Revocations: n.HasFeature(protocol.FeatureRevocations),
		SealedOthers: n.HasFeature(protocol.FeatureSealedOthers)}
}

// Candidates lists the routable nodes offering id, best first.
func (m *Manager) Candidates(id string) []Candidate {
	m.mu.Lock()
	defer m.mu.Unlock()
	ns := m.routeOrderLocked(id)
	out := make([]Candidate, 0, len(ns))
	for i, n := range ns {
		mo, _ := hasModel(n, id)
		out = append(out, candidateOf(n, mo, i))
	}
	return out
}

// RemoteIP is the address the named node connected from ("" when it is not connected).
func (m *Manager) RemoteIP(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := m.nodes[name]; n != nil {
		return n.RemoteIP
	}
	return ""
}

// NodeOfKid is the connected node that proved job key kid, its own or one for a buyer ("" when none did). Whether the
// key is still valid, and for whom, HoldsJobKey and HoldsBuyerJobKey say.
func (m *Manager) NodeOfKid(kid string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o := m.kidIdx[kid]; m.liveLocked(o) {
		return o.n.Name
	}
	return ""
}

// Selector restricts and orders the candidates of one run (the marketplace's buyer view): it returns the
// eligible node names, best first. Nil means every candidate in the hub's ranking. It is called under the
// manager's lock and must not call back into it.
type Selector func(c []Candidate) []string

// StreamChunk is one partial answer of a streamed run: Data is one OpenAI chat.completion.chunk object; Node and
// Path are the node streaming it and how the request reached it (as in Routed).
type StreamChunk struct {
	Node, Path string
	Data       json.RawMessage
}

// StreamFunc receives the chunks of a streamed run in order. An error ends the run as canceled (the caller went
// away).
type StreamFunc func(c StreamChunk) error

type streamKey struct{}

// WithStream asks the runs made with ctx to stream: nodes that announced protocol.FeatureChatStream send chunks,
// which go to fn before the run returns; other nodes answer in one piece (fn is then never called). Once a chunk
// was delivered, a failure is final: the run is not retried on another node.
func WithStream(ctx context.Context, fn StreamFunc) context.Context {
	return context.WithValue(ctx, streamKey{}, fn)
}

type sealBindKey struct{}

// WithSealBind sets the binding (protocol.BindName or protocol.BindAlias) of the sealed runs made with ctx: the one
// name the buyer was given for the node, which a node with protocol.FeatureSealAlias opens the request with.
func WithSealBind(ctx context.Context, bind string) context.Context {
	return context.WithValue(ctx, sealBindKey{}, bind)
}

// sealBindOf is ctx's sealed-run binding, protocol.BindName when none was set.
func sealBindOf(ctx context.Context) string {
	if b, _ := ctx.Value(sealBindKey{}).(string); b != "" {
		return b
	}
	return protocol.BindName
}

func streamOf(ctx context.Context) StreamFunc {
	fn, _ := ctx.Value(streamKey{}).(StreamFunc)
	return fn
}

// Run routes one request for model id. The context bounds the whole call (waiting for a slot and the node).
func (m *Manager) Run(ctx context.Context, id, contentType string, body []byte) (Routed, error) {
	return m.RunSelect(ctx, id, contentType, body, nil)
}

// RunSelect is Run among the candidates sel allows, in its order.
func (m *Manager) RunSelect(ctx context.Context, id, contentType string, body []byte, sel Selector) (Routed, error) {
	waited := false // for a slot on a node that had the model
	tried := map[*Node]bool{}
	var lastErr string
	var lastNode string
	var busy *Routed // a node's own 429/503 answer, kept while another free node is tried
	deadline := m.now().Add(m.cfg.QueueWait)
	for {
		n, wait, found := m.reserve(id, tried, sel)
		if n == nil && busy != nil {
			return *busy, nil // no other node is free right now: the node's answer, as before
		}
		if n == nil {
			if !found {
				if len(tried) > 0 {
					return Routed{}, &RunError{Code: apierr.Unavailable, RetryAfter: 5, Node: lastNode,
						Message: fmt.Sprintf("no node could serve model %s (last error: %s)", id, lastErr)}
				}
				if waited {
					return Routed{}, &RunError{Code: apierr.Unavailable, RetryAfter: 5,
						Message: fmt.Sprintf("the node with model %s went away while this request waited for it, retry in a moment", id)}
				}
				return Routed{}, &RunError{Code: apierr.ModelNotFound, Message: fmt.Sprintf("no model %q available to this key", id)}
			}
			left := deadline.Sub(m.Now())
			if left <= 0 {
				return Routed{}, &RunError{Code: apierr.Busy, RetryAfter: 1, Message: fmt.Sprintf("model %s is busy on every node (each node serves %d requests at once, nodes.maxInFlight), retry in a moment", id, m.cfg.MaxInFlight)}
			}
			waited = true
			t := time.NewTimer(left)
			select {
			case <-wait:
				t.Stop()
				continue
			case <-t.C:
				continue
			case <-ctx.Done():
				t.Stop()
				if errors.Is(ctxErr(ctx), ErrCanceled) {
					return Routed{}, &RunError{Code: apierr.ClientClosed, Message: "caller went away while waiting for a free node"}
				}
				return Routed{}, &RunError{Code: apierr.Timeout, Message: "timed out waiting for a free node"}
			}
		}
		start := time.Now()
		rctx, delivered := ctx, new(atomic.Int64)
		var panicked any // in fn: it goes on once the node has stopped and its place is free
		if fn := streamOf(ctx); fn != nil {
			path := RunPath(clientLAN(ctx), n.LANLink)
			rctx = WithStream(ctx, func(c StreamChunk) (err error) {
				defer func() {
					if panicked = recover(); panicked != nil {
						err = ErrCanceled
					}
				}()
				delivered.Add(1)
				c.Node, c.Path = n.Name, path
				return fn(c)
			})
		}
		rctx = context.WithValue(rctx, runOtherKey{}, otherOwnerOf(ctx, n.KeyID)) // the run frame's / header's otherOwner
		a, err := n.t.run(rctx, id, contentType, body)
		d := time.Since(start)
		if err != nil && ctx.Err() != nil && !errors.Is(err, ErrTimeout) && !errors.Is(err, ErrCanceled) {
			// The caller's context ended mid-run, whatever the transport made of it: not the node's fault.
			err = ctxErr(ctx)
		}
		if err == nil && a.Status != 200 && (a.Status < 400 || a.Status > 599) { // neither an answer nor an error
			a.Status, a.Body = 502, nil
		}
		m.release(n, id, a, err, d)
		if m.OnRun != nil {
			st := a.Status
			if errors.Is(err, ErrCanceled) {
				st = apierr.ClientClosed.Status
			} else if err != nil {
				st = 0
			}
			m.OnRun(n.Name, id, st, d)
		}
		if panicked != nil {
			panic(panicked)
		}
		worked := Routed{Answer: Answer{Usage: a.Usage}, Node: n.Name, Duration: d, Path: RunPath(clientLAN(ctx), n.LANLink)}
		switch {
		case err == nil && (a.Status == 429 || a.Status == 503) && delivered.Load() == 0 && !sealing.IsContentType(contentType):
			// The node is full (or cannot serve now) and sent nothing: another free node may take the request. Never
			// for sealed runs, whose body only the node it was sealed to can open.
			tried[n] = true
			busy = &Routed{Answer: a, Node: n.Name, Duration: d, Path: RunPath(clientLAN(ctx), n.LANLink)}
		case err == nil:
			return Routed{Answer: a, Node: n.Name, Duration: d, Path: RunPath(clientLAN(ctx), n.LANLink)}, nil
		// The node worked on these (Routed names it, with any usage it reported), so the caller can count them.
		case errors.Is(err, ErrCanceled):
			// Stop at once: every other candidate would fail the same way with the dead context.
			return worked, &RunError{Code: apierr.ClientClosed, Node: n.Name, Message: "caller went away before node " + n.Name + " answered"}
		case errors.Is(err, ErrTimeout):
			return worked, &RunError{Code: apierr.Timeout, Node: n.Name, Message: fmt.Sprintf("node %s did not answer in time", n.Name)}
		case delivered.Load() > 0:
			// Part of the answer already went to the caller: another node would start over, so this is final.
			return worked, &RunError{Code: apierr.PeerUnavailable, Node: n.Name, Message: fmt.Sprintf("node %s failed mid-stream: %v; the answer is incomplete, send the request again", n.Name, err)}
		default:
			tried[n] = true
			lastErr, lastNode = err.Error(), n.Name
			slog.Warn("node run failed, trying another node", "node", n.Name, "model", id, "err", err)
		}
	}
}

// reserve picks the best free candidate and counts the request in flight. When every candidate is at
// MaxInFlight it returns nil, a channel that fires on the next change, and any=true.
func (m *Manager) reserve(id string, tried map[*Node]bool, sel Selector) (n *Node, wait <-chan struct{}, found bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cands := m.routeOrderLocked(id)
	if sel != nil {
		view := make([]Candidate, len(cands))
		byName := make(map[string]*Node, len(cands))
		for i, c := range cands {
			mo, _ := hasModel(c, id)
			view[i] = candidateOf(c, mo, i)
			byName[c.Name] = c
		}
		cands = cands[:0:0]
		for _, name := range sel(view) {
			if c := byName[name]; c != nil {
				cands = append(cands, c)
				delete(byName, name)
			}
		}
	}
	for _, c := range cands {
		if tried[c] {
			continue
		}
		found = true
		if c.inflight < m.cfg.MaxInFlight {
			c.inflight++
			return c, nil, true
		}
	}
	return nil, m.changed, found
}

const ewmaAlpha = 0.3

func (m *Manager) release(n *Node, id string, a Answer, err error, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n.inflight--
	switch {
	case err == nil && a.Status == 200:
		n.served++
		delete(n.failed, id)
		ms := float64(d.Microseconds()) / 1000
		if old, ok := n.ewma[id]; ok && old > 0 {
			n.ewma[id] = ewmaAlpha*ms + (1-ewmaAlpha)*old
		} else {
			n.ewma[id] = ms
		}
	case errors.Is(err, ErrCanceled):
		// the caller left; the node did nothing wrong
	case err != nil:
		n.failures++
		n.lastErr = err.Error()
		if n.Source == SourceRegistered && !errors.Is(err, ErrTimeout) {
			n.down = true // until the next heartbeat
		}
	default:
		n.failures++
		if a.Status == 500 || a.Status == 502 {
			if n.failed == nil {
				n.failed = map[string]time.Time{}
			}
			n.failed[id] = m.now().Add(failedFor)
		}
	}
	m.signal()
}

// ErrNotConnected is returned by Send for a node without a live WebSocket session.
var ErrNotConnected = errors.New("node not connected over WebSocket")

// Send writes one hub → node frame to the named WebSocket node. These frames carry state (trust, revocations, recipes,
// approval, ticket keys) that the node would otherwise miss until its next welcome, so ctx bounds only how long the
// caller waits: the frame keeps its place behind the messages before it, and arrives or the session ends (write).
func (m *Manager) Send(ctx context.Context, name string, frame []byte) error {
	m.mu.Lock()
	n := m.nodes[name]
	m.mu.Unlock()
	if n == nil {
		return ErrNotConnected
	}
	return n.Send(ctx, frame)
}

// Send is Manager.Send for this connection of the node only, not for a later one of the same name.
func (n *Node) Send(ctx context.Context, frame []byte) error {
	ws, ok := n.t.(*wsSession)
	if !ok {
		return ErrNotConnected
	}
	sent := make(chan error, 1)
	go func() { sent <- ws.send(ws.ctx, frame) }()
	select {
	case err := <-sent:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Done is closed when this connection of the node has ended; nil for an HTTPS node.
func (n *Node) Done() <-chan struct{} {
	if ws, ok := n.t.(*wsSession); ok {
		return ws.ctx.Done()
	}
	return nil
}

// WSNodes returns the WebSocket-connected nodes (name and device).
func (m *Manager) WSNodes() []*Node {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Node
	for _, n := range m.nodes {
		if _, ok := n.t.(*wsSession); ok {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Device returns the device fingerprint of the named node, if connected.
func (m *Manager) Device(name string) (protocol.Device, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[name]
	if n == nil {
		return protocol.Device{}, false
	}
	return n.Device, true
}

// CloseAll disconnects every node and every session still in its handshake (hub shutdown).
func (m *Manager) CloseAll(code int, reason string) {
	m.mu.Lock()
	ts := make([]transport, 0, len(m.nodes)+len(m.pending))
	for _, n := range m.nodes {
		ts = append(ts, n.t)
	}
	for s := range m.pending { // attached ones a second time, which does nothing
		ts = append(ts, s)
	}
	m.mu.Unlock()
	for _, t := range ts {
		t.close(code, reason)
	}
}

// RevokeKey stops node key id for good (until restart; the store keeps it revoked after that): attached nodes and
// sessions still in their handshake are closed, and attach refuses the key from now on.
func (m *Manager) RevokeKey(id int64) int { return m.dropKey(id, true) }

// DisconnectKey closes the sessions of key id now without marking it revoked (a disabled account's devices: they
// can attach again once the key is enabled again).
func (m *Manager) DisconnectKey(id int64) int { return m.dropKey(id, false) }

func (m *Manager) dropKey(id int64, revoke bool) int {
	if id == 0 {
		return 0
	}
	m.mu.Lock()
	if revoke {
		m.revoked[id] = true
	}
	var ts []transport
	for name, n := range m.nodes {
		if n.KeyID == id {
			delete(m.nodes, name)
			ts = append(ts, n.t)
		}
	}
	for s, k := range m.pending {
		if k == id {
			s.dropped = true
			ts = append(ts, s)
		}
	}
	m.signal()
	m.mu.Unlock()
	for _, t := range ts {
		t.close(CloseRevoked, "node key revoked")
	}
	return len(ts)
}

func (m *Manager) isRevoked(id int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return id != 0 && m.revoked[id]
}

// CloseRevoked is the WebSocket close code for a revoked node key.
const CloseRevoked = 4401

// KeyState is what the store says about a node key. A disabled one (its account is switched off) can be enabled again;
// revoked is final.
type KeyState int

const (
	KeyActive KeyState = iota
	KeyDisabled
	KeyRevoked
)

// Revalidate looks up the key of every node and live session: it disconnects a disabled one and revokes a revoked one.
func (m *Manager) Revalidate(state func(keyID int64) KeyState) {
	m.mu.Lock()
	ids := map[int64]bool{}
	for _, n := range m.nodes {
		if n.KeyID != 0 {
			ids[n.KeyID] = true
		}
	}
	for _, k := range m.pending {
		if k != 0 {
			ids[k] = true
		}
	}
	m.mu.Unlock()
	for id := range ids {
		if st := state(id); st != KeyActive {
			slog.Warn("node key no longer valid, disconnecting", "keyId", id, "revoked", st == KeyRevoked)
			m.dropKey(id, st == KeyRevoked)
		}
	}
}

// StartRevalidation runs Revalidate every interval until ctx ends.
func (m *Manager) StartRevalidation(ctx context.Context, every time.Duration, state func(keyID int64) KeyState) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.Revalidate(state)
		}
	}
}

// maxSessionWait bounds WaitSessions: a node that does not answer the close must not use up the time the hub has to
// stop (30 s before it is killed, in a container or under systemd).
const maxSessionWait = 2 * time.Second

// WaitSessions waits up to d, at most maxSessionWait, for every WebSocket session to end (after CloseAll), so nothing
// a session does on its way out (detach, OnSeen) runs after the caller closes the store. It reports whether all ended.
func (m *Manager) WaitSessions(d time.Duration) bool {
	deadline := time.Now().Add(min(d, maxSessionWait))
	for {
		m.mu.Lock()
		n := len(m.pending)
		m.mu.Unlock()
		if n == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}
