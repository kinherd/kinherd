// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/node-linux/internal/probe"
	"kinherd.dev/hub/node-linux/internal/sealing"
)

// Backend is what the node offers over the link.
type Backend interface {
	// Models for hello / heartbeat: those that answer now, or, when the node does not serve, those that answer once it
	// serves again.
	Models(serving bool) []Model
	Queue() int
	// Run executes one job (blocking) and answers like the node's HTTP API would.
	Run(ctx context.Context, model, contentType string, body []byte) (status int, answer json.RawMessage, retryAfter int)
	// DueBenchmarks are the results to send now (onDemand: the hub asked).
	DueBenchmarks(onDemand bool) []BenchResult
	// BenchmarksUnsent gives results back that could not be sent: they are due again.
	BenchmarksUnsent([]BenchResult)
	// Welcomed is called with each welcome; Frame with hub frames the link does not handle itself (recipes,
	// approval), together with a send function for answers.
	Welcomed(w Welcome)
	Frame(typ string, data []byte, send func(v any) error)
}

// ChatBackend is implemented by backends that serve chat (LLM) models (docs/NODE_PROTOCOL.md, "Chat models and
// streaming"). The link then announces FeatureChatStream, FeatureCancel and, with JobKeys, FeatureSealedChat in hello.
type ChatBackend interface {
	// IsChat reports whether model is a chat model (its runs go to Chat instead of Run).
	IsChat(model string) bool
	// Chat runs one OpenAI chat completion request. With emit non-nil the hub asked for a stream: each
	// chat.completion.chunk goes to emit before Chat returns. ctx ends when the hub cancels the run.
	Chat(ctx context.Context, model string, body []byte, emit func(chunk json.RawMessage) error) ChatAnswer
}

// ChatAnswer is a chat run's result.
type ChatAnswer struct {
	Status     int
	Body       json.RawMessage
	RetryAfter int
	Usage      *Usage
}

// LinkState is the connection state.
type LinkState string

// Link states.
const (
	StateStopped    LinkState = "stopped"
	StateConnecting LinkState = "connecting"
	StateConnected  LinkState = "connected"
	StateBackoff    LinkState = "backoff"
)

// LinkStatus is a point-in-time view for `kinherd-node status`.
type LinkStatus struct {
	State     LinkState `json:"state"`
	URL       string    `json:"url"`           // the endpoint in use (or last tried)
	Via       string    `json:"via,omitempty"` // "lan" or "public"
	HubName   string    `json:"hubName,omitempty"`
	NodeName  string    `json:"nodeName,omitempty"`
	Pending   bool      `json:"pending"`
	Served    int64     `json:"served"`
	Failed    int64     `json:"failed"`
	Busy      int64     `json:"refusedBusy"`
	InFlight  int       `json:"inFlight"`
	Limit     int       `json:"maxInFlight,omitempty"` // jobs at once: the lower of the node's limit and the hub's
	LastError string    `json:"lastError,omitempty"`
	Sealing   string    `json:"sealing,omitempty"` // "pending proof", "active" or "refused: …" (docs/E2E.md §2)
	Since     time.Time `json:"since"`
	RetryAt   time.Time `json:"retryAt,omitzero"`
	// ReachedHub: a dial got past the network to the hub: on the public URL a completed TCP connect that was not
	// answered by a gateway's "hub down" (dialUnreachable); on a LAN endpoint a pinned TLS answer. False while every
	// dial failed at the network level (DNS, refused, unreachable, connect timeout, gateway 502-504/520-524/530): an
	// update trial then failed because the hub could not be reached.
	ReachedHub bool `json:"reachedHub,omitempty"`
}

// dialUnreachable reports whether a failed dial never reached the hub: the TCP connect never completed (DNS, refused,
// unreachable, a connect that timed out: tcpUp false), or a gateway in front of the hub answered that the hub is
// down (502/503/504, and a CDN's origin-down codes 520-524 and 530; never the hub's own answer to a node). Once TCP
// connected, TLS and pin failures, other HTTP answers and anything unknown count as reached.
func dialUnreachable(resp *http.Response, tcpUp bool) bool {
	if resp != nil {
		return gatewayDown(resp.StatusCode)
	}
	return !tcpUp
}

// gatewayDown: an HTTP status a proxy or CDN answers when the hub behind it cannot be reached.
func gatewayDown(code int) bool {
	return code == 502 || code == 503 || code == 504 || code >= 520 && code <= 524 || code == 530
}

// Link keeps one outbound WebSocket to the hub (docs/NODE_PROTOCOL.md).
type Link struct {
	URL         string // ws(s)://host/v1/nodes/connect
	Token       string
	CertSHA256  string
	Name        string
	AppVersion  string
	Device      probe.Facts
	Probe       func() *probe.Probe // optional full probe for hello
	Protections func() *Protections // optional owner protections for hello and heartbeats
	Backend     Backend
	MaxInFlight int // local cap (the welcome's maxInFlight may lower it)
	Log         *slog.Logger
	// OnJob, if set, is called (without the lock held) after a job's counters changed, so `kinherd-node status`
	// can show them at once instead of at the next periodic status write. It must not block.
	OnJob func()
	// JobKeys, if set, enables end-to-end sealing (docs/E2E.md): its bundle goes into hello (and into a heartbeat
	// after a rotation), and runs with Content-Type application/aigw-sealed are opened with it, served by the
	// Backend and answered sealed.
	JobKeys JobKeys

	// LAN are the hub's LAN endpoints (from an earlier welcome, kept in the credentials), dialled first; each
	// welcome replaces them and calls OnLAN (without the lock) when they changed, so they can be saved.
	LAN   []Endpoint
	OnLAN func([]Endpoint)
	// Discover, if set, browses the LAN (mDNS _aigw._tcp) for the hub's current LAN endpoints. It is asked only
	// when every remembered LAN endpoint failed (the list is stale: the hub moved to another address or port), at
	// most once per DiscoverEvery (default 1 min), and only endpoints pinned to a certificate the hub already
	// advertised over the authenticated link are dialled (DiscoveredLAN), so a spoofed announcement gets nothing.
	Discover      func(ctx context.Context) []Endpoint
	DiscoverEvery time.Duration
	lastDiscover  time.Time
	dial          func(ctx context.Context, network, addr string) (net.Conn, error) // tests: replaces the TCP dial

	// HandshakeTimeout is the time from dialing to the welcome (default 20 s; LANHandshakeTimeout, default 5 s,
	// for a LAN endpoint); PingEvery the keep-alive (20 s); FailbackEvery how often a link on the public URL
	// checks whether a LAN endpoint is back (default 2 min; it switches only while no job runs).
	HandshakeTimeout, LANHandshakeTimeout, PingEvery, FailbackEvery time.Duration

	writeStall, writeMax time.Duration // limits of one message to the hub (write); tests shorten them

	replayOnce sync.Once
	replay     *sealing.ReplayGuard
	proof      proofState // the job key proof of the current connection (sealed.go)

	mu sync.Mutex
	// failbackWait is the current interval of the LAN failback check: FailbackEvery, doubled after every round in
	// which no LAN endpoint answered, up to FailbackMax; a changed LAN list or a switch starts it again. failbackTry:
	// the public link was dropped for a LAN endpoint whose health check answered and no LAN connection has been
	// welcomed since; if the round ends on the public URL again, that failback failed and the interval doubles too
	// (a LAN endpoint whose /healthz answers but whose WebSocket fails must not drop the public link every 2 min).
	failbackWait time.Duration
	failbackLAN  string
	failbackTry  bool
	st           LinkStatus
	hubLimit     int
	endpoint     Endpoint // where the last welcome came from
	sealAlias    string   // the welcome's sealAlias (FeatureSealAlias), guarded by mu
	nudge        chan struct{}
	runs         map[string]context.CancelFunc // jobs in flight by id, for cancel frames
}

// Status returns the current status.
func (l *Link) Status() LinkStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.st
	if s.URL == "" {
		s.URL = l.URL
	}
	s.Limit = l.limitLocked()
	return s
}

// limitLocked is how many jobs run at once.
func (l *Link) limitLocked() int {
	if l.hubLimit > 0 {
		return min(l.MaxInFlight, l.hubLimit)
	}
	return l.MaxInFlight
}

// Endpoint is the hub's address the link is on; false while it is not connected.
func (l *Link) Endpoint() (Endpoint, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.endpoint, l.st.State == StateConnected
}

// Idle reports whether no job runs and every result was sent.
func (l *Link) Idle() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.st.InFlight == 0 && len(l.runs) == 0
}

func (l *Link) set(f func(s *LinkStatus)) {
	l.mu.Lock()
	f(&l.st)
	l.mu.Unlock()
}

// Nudge sends a heartbeat now (the models changed, e.g. the node paused or resumed).
func (l *Link) Nudge() {
	l.mu.Lock()
	ch := l.nudge
	l.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Backoff is attempt n's wait: uniform in [d/2, d] with d = min(60 s, 1 s·2ⁿ), never under 1 s.
func Backoff(n int) time.Duration {
	d := time.Second << min(n, 6)
	if d > time.Minute {
		d = time.Minute
	}
	w := d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
	return max(w, time.Second)
}

// slowAttempt is the attempt number that waits the longest.
const slowAttempt = 6

// FailbackMax caps the backed-off interval of the LAN failback check (an endpoint unreachable from this network,
// e.g. across VLANs, would otherwise be probed every two minutes forever).
const FailbackMax = 30 * time.Minute

// nextFailback returns how long to wait before the next LAN check; failed says the last round found none.
func (l *Link) nextFailback(failed bool) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := ""
	for _, e := range l.LAN {
		key += e.URL + " "
	}
	switch {
	case key != l.failbackLAN || l.failbackWait <= 0:
		l.failbackLAN, l.failbackWait = key, l.FailbackEvery
	case failed:
		l.failbackWait = min(l.failbackWait*2, FailbackMax)
	}
	return l.failbackWait
}

func (l *Link) resetFailback() {
	l.mu.Lock()
	l.failbackWait, l.failbackTry = 0, false
	l.mu.Unlock()
}

// tryFailback records that the public link is being dropped for a LAN endpoint that answered its health check.
func (l *Link) tryFailback() {
	l.mu.Lock()
	l.failbackTry = true
	l.mu.Unlock()
}

// firstFailback is the first LAN check's wait on a new public-URL connection: backed off when this connection
// exists because the last failback to the LAN did not get a LAN welcome.
func (l *Link) firstFailback() time.Duration {
	l.mu.Lock()
	failed := l.failbackTry
	l.failbackTry = false
	l.mu.Unlock()
	return l.nextFailback(failed)
}

// errFailback ends a public-URL connection because a LAN endpoint answers again.
var errFailback = errors.New("a LAN endpoint is reachable again; switching to it")

// errFrameTooLarge: a frame over MaxFrame was not sent; the link goes on.
var errFrameTooLarge = errors.New("frame over the hub's limit")

// answerTooLarge is the body of the 502 for a result that does not fit in a frame.
func answerTooLarge() json.RawMessage { return ErrorBody("internal", "the answer is too large") }

// Run connects and reconnects until ctx ends. Each round dials the LAN endpoints first and the public URL last,
// moving to the next one at once when a dial fails before the welcome; only when all failed does it back off.
func (l *Link) Run(ctx context.Context) {
	if l.Log == nil {
		l.Log = slog.Default()
	}
	if l.HandshakeTimeout <= 0 {
		l.HandshakeTimeout = 20 * time.Second
	}
	if l.LANHandshakeTimeout <= 0 {
		l.LANHandshakeTimeout = 5 * time.Second
	}
	if l.PingEvery <= 0 {
		l.PingEvery = 20 * time.Second
	}
	if l.FailbackEvery <= 0 {
		l.FailbackEvery = 2 * time.Minute
	}
	if l.writeStall <= 0 {
		l.writeStall = 30 * time.Second
	}
	if l.writeMax <= 0 {
		l.writeMax = 2 * time.Minute
	}
	l.mu.Lock()
	if l.MaxInFlight <= 0 {
		l.MaxInFlight = 2
	}
	l.LAN = CleanLAN(l.LAN)
	l.mu.Unlock()
	attempts := 0
	for ctx.Err() == nil {
		var welcomed, slow bool
		var err error
		l.mu.Lock()
		cands := Candidates(Endpoint{URL: l.URL, CertSHA256: l.CertSHA256}, l.LAN)
		l.mu.Unlock()
		for i := 0; i < len(cands); i++ {
			ep := cands[i]
			lan := i < len(cands)-1
			if !lan && i > 0 {
				if extra := l.discovered(ctx, cands[:i]); len(extra) > 0 {
					l.Log.Info("remembered LAN endpoints failed; found the hub on the LAN", "lan", extra)
					cands = append(append(cands[:i:i], extra...), ep)
					i--
					continue
				}
			}
			l.set(func(s *LinkStatus) { s.State, s.Since, s.URL, s.Via = StateConnecting, time.Now(), ep.URL, via(lan) })
			welcomed, slow, err = l.once(ctx, ep, lan)
			if welcomed || slow || ctx.Err() != nil {
				break
			}
			if lan {
				l.Log.Info("LAN endpoint unavailable, trying the next", "url", ep.URL, "err", err)
			}
		}
		if ctx.Err() != nil {
			break
		}
		if errors.Is(err, errFailback) {
			l.Log.Info("switching back to the LAN endpoint")
			attempts = 0
			continue
		}
		if welcomed {
			attempts = 0
		}
		if slow {
			attempts = max(attempts, slowAttempt)
		}
		wait := Backoff(attempts)
		attempts++
		msg := "disconnected"
		if err != nil {
			msg = err.Error()
		}
		l.Log.Warn("hub link down, reconnecting", "err", msg, "in", wait.Round(time.Second))
		l.set(func(s *LinkStatus) {
			s.State, s.LastError, s.RetryAt, s.Since = StateBackoff, msg, time.Now().Add(wait), time.Now()
		})
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	l.set(func(s *LinkStatus) { s.State, s.Since = StateStopped, time.Now() })
}

// discovered asks Discover (rate-limited) for LAN endpoints not among tried, pinned to a known certificate.
func (l *Link) discovered(ctx context.Context, tried []Endpoint) []Endpoint {
	if l.Discover == nil {
		return nil
	}
	every := l.DiscoverEvery
	if every <= 0 {
		every = time.Minute
	}
	l.mu.Lock()
	if !l.lastDiscover.IsZero() && time.Since(l.lastDiscover) < every {
		l.mu.Unlock()
		return nil
	}
	l.lastDiscover = time.Now()
	known := append([]Endpoint(nil), l.LAN...)
	l.mu.Unlock()
	return DiscoveredLAN(l.Discover(ctx), known, tried)
}

// DiscoveredLAN keeps the discovered endpoints a node may dial with its token: wss:// (CleanLAN), pinned to a
// certificate SHA-256 that one of the known (welcome-advertised) endpoints carries, and not already tried. With
// no known pin nothing qualifies: an mDNS answer is unauthenticated and never a trust anchor by itself.
func DiscoveredLAN(found, known, tried []Endpoint) []Endpoint {
	pins := map[string]bool{}
	for _, k := range known {
		if k.CertSHA256 != "" {
			pins[k.CertSHA256] = true
		}
	}
	skip := map[string]bool{}
	for _, t := range tried {
		skip[t.URL] = true
	}
	var out []Endpoint
	for _, e := range CleanLAN(found) {
		if e.CertSHA256 == "" || !pins[e.CertSHA256] || skip[e.URL] {
			continue
		}
		out = append(out, e)
	}
	return out
}

func via(lan bool) string {
	if lan {
		return "lan"
	}
	return "public"
}

// learnLAN takes the welcome's LAN endpoints (an absent field keeps none: the hub stopped advertising them).
func (l *Link) learnLAN(w Welcome) {
	eps := CleanLAN(w.LAN)
	l.mu.Lock()
	changed := !SameEndpoints(eps, l.LAN)
	l.LAN = eps
	l.mu.Unlock()
	if changed {
		l.Log.Info("hub LAN endpoints", "lan", eps)
		if l.OnLAN != nil {
			l.OnLAN(eps)
		}
	}
}

// once runs one connection. welcomed: the hub welcomed it; slow: reconnecting fast would not help.
// lan: ep is a LAN endpoint (shorter handshake; no failback checks).
func (l *Link) once(ctx context.Context, ep Endpoint, lan bool) (welcomed, slow bool, err error) {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+l.Token)
	hs := l.HandshakeTimeout
	if lan {
		hs = l.LANHandshakeTimeout
	}
	dctx, cancel := context.WithTimeout(ctx, hs)
	defer cancel()
	hc := HTTPClient(ep.CertSHA256, 0)
	if l.dial != nil {
		hc.Transport.(*http.Transport).DialContext = l.dial
	}
	opts := &websocket.DialOptions{HTTPHeader: h, HTTPClient: hc}
	var tcpUp atomic.Bool // a TCP connect completed (the request ctx may end before the transport's own dial timeout)
	tctx := httptrace.WithClientTrace(dctx, &httptrace.ClientTrace{ConnectDone: func(_, _ string, err error) {
		if err == nil {
			tcpUp.Store(true)
		}
	}})
	c, resp, err := websocket.Dial(tctx, ep.URL, opts)
	// ReachedHub: the public URL past the network; a LAN endpoint only with a pinned TLS answer (a connection, or an
	// HTTP answer that is not a gateway's "down"), so a stale LAN address that fails the pin does not count
	if (!lan && (err == nil || !dialUnreachable(resp, tcpUp.Load()))) || (lan && (err == nil || resp != nil && !gatewayDown(resp.StatusCode))) {
		l.set(func(s *LinkStatus) { s.ReachedHub = true })
	}
	if err != nil {
		if lan && resp != nil {
			// Only the public URL's answer is authoritative for the token or the hub's limits: a LAN listener or a
			// LAN proxy (both hold the pinned certificate) that refuses must not keep the node off the public URL.
			return false, false, fmt.Errorf("LAN endpoint refused the connection (HTTP %d)", resp.StatusCode)
		}
		if resp != nil && (resp.StatusCode == 401 || resp.StatusCode == 403) {
			return false, true, fmt.Errorf("hub rejected the node token (HTTP %d)", resp.StatusCode)
		}
		if resp != nil {
			return false, resp.StatusCode == 429, fmt.Errorf("hub refused the connection (HTTP %d)", resp.StatusCode)
		}
		return false, false, fmt.Errorf("cannot connect: %w", err)
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 20) // run frames carry up to ~13.4 MiB of base64

	cctx, ccancel := context.WithCancel(ctx)
	defer ccancel()
	var wmu sync.Mutex
	send := func(v any) error {
		wmu.Lock()
		defer wmu.Unlock()
		if f, ok := v.(func() any); ok {
			if v = f(); v == nil { // it may have waited behind a large message: the frame as it should be now, or none
				return nil
			}
		}
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if len(b) > MaxFrame {
			return errFrameTooLarge
		}
		err = l.write(cctx, c, b)
		if err != nil {
			ccancel() // the message may be cut: the library would let nothing else follow it, while pings still pass
		}
		return err
	}
	hello := Hello{Type: TypeHello, Name: l.Name, AppVersion: l.AppVersion, Device: l.Device}
	hello.Models, hello.Protections = l.report(false)
	if _, ok := l.Backend.(ChatBackend); ok {
		hello.Features = []string{FeatureChatStream, FeatureCancel}
		if l.JobKeys != nil {
			hello.Features = append(hello.Features, FeatureSealedChat)
		}
	}
	if l.JobKeys != nil {
		hello.Features = append(hello.Features, FeatureSealAlias)
		if l.buyerKeys() != nil {
			hello.Features = append(hello.Features, FeaturePerBuyerKeys)
		}
	}
	hello.Features = append(hello.Features, FeatureRevocations) // the node applies signed revocation lists
	if l.Probe != nil {
		hello.Probe = l.Probe()
	}
	if l.JobKeys != nil {
		hello.JobKey = l.JobKeys.Bundle()
	}
	if err := send(hello); err != nil {
		return false, false, fmt.Errorf("sending hello: %w", err)
	}
	_, data, err := c.Read(dctx)
	if err != nil {
		return false, isSlowClose(err), fmt.Errorf("waiting for welcome: %w", closeErr(err))
	}
	var w Welcome
	if json.Unmarshal(data, &w) != nil || w.Type != TypeWelcome {
		return false, false, errors.New("hub did not answer with welcome")
	}
	if w.HeartbeatSec == 0 {
		w.HeartbeatSec = 30
	}
	w.HeartbeatSec = max(5, min(300, w.HeartbeatSec))
	nudge := make(chan struct{}, 1)
	l.mu.Lock()
	l.hubLimit, l.endpoint = w.MaxInFlight, ep
	l.sealAlias = w.SealAlias
	l.nudge = nudge
	l.st.State, l.st.HubName, l.st.NodeName, l.st.Pending, l.st.LastError, l.st.Since = StateConnected, w.Hub, w.Node, w.Pending, "", time.Now()
	l.mu.Unlock()
	defer func() { l.mu.Lock(); l.nudge = nil; l.mu.Unlock() }()
	l.Log.Info("connected to hub", "hub", w.Hub, "as", w.Node, "pending", w.Pending, "heartbeatSec", w.HeartbeatSec, "url", ep.URL, "via", via(lan))
	l.learnLAN(w)
	if lan {
		l.resetFailback() // on the LAN: a later fallback to the public URL starts the failback interval again
	}
	l.Backend.Welcomed(w)
	l.proveJobKey(w, hello.JobKey, send)

	sendBench := func(onDemand bool) {
		if due := l.Backend.DueBenchmarks(onDemand); len(due) > 0 && send(Benchmark{Type: TypeBenchmark, Results: due}) != nil {
			l.Backend.BenchmarksUnsent(due)
		}
	}
	sendBench(false)
	heartbeat := func() Heartbeat {
		models, p := l.report(w.RoutesOnServing)
		return Heartbeat{Type: TypeHeartbeat, Models: models, Queue: l.Backend.Queue(), Protections: p}
	}
	if p := l.protections(); p != nil && !p.Serving { // the hello left the models out
		l.Nudge()
	}
	var failback atomic.Bool
	go func() { // heartbeats, nudges, keep-alive pings and (on the public URL) LAN failback checks
		hb := time.NewTicker(time.Duration(w.HeartbeatSec) * time.Second)
		ping := time.NewTicker(l.PingEvery)
		var first time.Duration
		if lan {
			first = l.nextFailback(false)
		} else {
			first = l.firstFailback()
		}
		fb := time.NewTimer(first)
		defer hb.Stop()
		defer ping.Stop()
		defer fb.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case <-fb.C:
				if lan {
					fb.Reset(l.nextFailback(false))
					continue
				}
				back, tried := l.lanBack(cctx)
				if !back {
					fb.Reset(l.nextFailback(tried))
					continue
				}
				l.tryFailback() // the interval starts again only once the LAN welcomes this node
				failback.Store(true)
				c.Close(websocket.StatusNormalClosure, "switching to the LAN endpoint")
				ccancel()
				return
			case <-hb.C:
				hb := heartbeat()
				hb.JobKey = l.heartbeatJobKey()
				if send(hb) != nil {
					ccancel()
					return
				}
				l.retryProof(send)
				sendBench(false)
			case <-nudge:
				if send(heartbeat()) != nil {
					ccancel()
					return
				}
			case <-ping.C:
				pctx, pc := context.WithTimeout(cctx, l.PingEvery)
				err := c.Ping(pctx)
				pc()
				if err != nil && cctx.Err() == nil {
					if !wmu.TryLock() {
						continue // a message is going out under its own limits, and the read loop may wait behind it (Frame)
					}
					wmu.Unlock()
					l.Log.Warn("hub ping failed", "err", err)
					c.Close(websocket.StatusGoingAway, "ping timeout")
					ccancel()
					return
				}
			}
		}
	}()

	for {
		_, data, err := c.Read(cctx)
		if err != nil {
			if failback.Load() && ctx.Err() == nil {
				return true, false, errFailback
			}
			if ctx.Err() != nil {
				c.Close(websocket.StatusGoingAway, "node stopping")
				return true, false, nil
			}
			return true, isSlowClose(err), closeErr(err)
		}
		var env struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(data, &env) != nil {
			continue
		}
		switch env.Type {
		case TypeRun:
			l.dispatch(cctx, data, send)
		case TypeCancel:
			var cf Cancel
			if json.Unmarshal(data, &cf) == nil {
				l.cancelRun(cf.ID)
			}
		case TypeJobKeyStatus:
			l.jobKeyStatus(data)
		case TypeJobKeyFor:
			go l.answerJobKeyFor(data, send)
		case TypeBenchmark:
			go sendBench(true)
		case TypeApproval:
			var a Approval
			if json.Unmarshal(data, &a) == nil && a.Status == "approved" {
				l.set(func(s *LinkStatus) { s.Pending = false })
				l.Log.Info("hub approved this node")
			}
			l.Backend.Frame(env.Type, data, send)
		default:
			l.Backend.Frame(env.Type, data, send) // recipes, tickets, …; unknown types are ignored there
		}
	}
}

// writeFragment is the size of the pieces a large message is sent in, as the hub's: pings and pongs go out between them,
// so a large answer on a slow link does not end the connection (the WebSocket library gives a pong 5 s).
const writeFragment = 256 << 10

// write sends one message; the caller holds the link's write lock. It fails when a piece makes no progress for
// writeStall or the message takes longer than writeMax.
func (l *Link) write(ctx context.Context, c *websocket.Conn, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, l.writeMax)
	defer cancel()
	stall := time.AfterFunc(l.writeStall, cancel)
	defer stall.Stop()
	if len(b) <= writeFragment {
		return c.Write(ctx, websocket.MessageText, b)
	}
	w, err := c.Writer(ctx, websocket.MessageText)
	if err != nil {
		return err
	}
	for len(b) > 0 {
		n := min(len(b), writeFragment)
		if _, err := w.Write(b[:n]); err != nil {
			return err
		}
		b = b[n:]
		stall.Reset(l.writeStall)
	}
	return w.Close()
}

// lanBack reports whether a LAN endpoint answers; tried is false when no check ran: no endpoints, or a job runs or its
// result is still going out (switching drops the connection).
func (l *Link) lanBack(ctx context.Context) (back, tried bool) {
	l.mu.Lock()
	eps := append([]Endpoint(nil), l.LAN...)
	l.mu.Unlock()
	if len(eps) == 0 || !l.Idle() {
		return false, false
	}
	for _, e := range eps {
		if Reachable(ctx, e, 3*time.Second) {
			return true, true
		}
	}
	return false, true
}

// report is what a hello or heartbeat says of the models and the protections. A hub that does not route on "serving"
// (Welcome.RoutesOnServing; before the welcome nobody knows) gets no models from a node that does not serve: it would send
// it jobs.
func (l *Link) report(routesOnServing bool) ([]Model, *Protections) {
	p := l.protections()
	serving := p == nil || p.Serving
	if !serving && !routesOnServing {
		return []Model{}, p
	}
	return nonNil(l.Backend.Models(serving)), p
}

func (l *Link) protections() *Protections {
	if l.Protections == nil {
		return nil
	}
	return l.Protections()
}

// dispatch starts a run or refuses it. The read loop calls it, so it waits for no write: behind a large message the
// loop would miss pings, pongs and cancels.
func (l *Link) dispatch(ctx context.Context, data []byte, send func(any) error) {
	var r Run
	if err := json.Unmarshal(data, &r); err != nil || !validID(r.ID) {
		if validID(r.ID) {
			go send(Result{Type: TypeResult, ID: r.ID, Status: 400, Body: ErrorBody("bad_request", "malformed run frame")})
		}
		return
	}
	body, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\n", "", "\r", "").Replace(r.BodyB64))
	if err != nil {
		go send(Result{Type: TypeResult, ID: r.ID, Status: 400, Body: ErrorBody("bad_request", "bodyB64 is not valid base64")})
		return
	}
	l.mu.Lock()
	if l.st.InFlight >= l.limitLocked() {
		l.st.Busy++
		n := l.st.InFlight
		l.mu.Unlock()
		if l.OnJob != nil {
			l.OnJob()
		}
		go send(Result{Type: TypeResult, ID: r.ID, Status: 429, RetryAfter: 1,
			Body: ErrorBody("busy", fmt.Sprintf("node is busy (%d jobs running), retry shortly", n))})
		return
	}
	l.st.InFlight++
	key := runKey(r.ID)
	connCtx := ctx
	ctx, cancel := context.WithCancel(WithOtherOwner(ctx, r.OtherOwner))
	if l.runs == nil {
		l.runs = map[string]context.CancelFunc{}
	}
	l.runs[key] = cancel
	l.mu.Unlock()
	go func() {
		defer func() {
			l.mu.Lock()
			delete(l.runs, key)
			l.mu.Unlock()
			cancel()
		}()
		var usage *Usage
		var status, retry int
		var out json.RawMessage
		cb, chat := l.Backend.(ChatBackend)
		chat = chat && cb.IsChat(r.Model)
		if !chat {
			cb = nil
		}
		if sealing.IsContentType(r.ContentType) { // one piece, also for a chat model (docs/E2E.md §6)
			status, out, retry, usage = l.runSealed(ctx, cb, r.Model, r.Bind, r.Buyer, r.Alias, body)
		} else if chat {
			var emit func(json.RawMessage) error
			if r.Stream {
				emit = func(c json.RawMessage) error {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					late := false // cancelled while the chunk waited for its turn: nobody reads it any more
					err := send(func() any {
						if late = ctx.Err() != nil; late {
							return nil
						}
						return Chunk{Type: TypeChunk, ID: r.ID, Data: c}
					})
					if late {
						return ctx.Err()
					}
					return err
				}
			}
			a := cb.Chat(ctx, r.Model, body, emit)
			status, out, retry, usage = a.Status, a.Body, a.RetryAfter, a.Usage
		} else {
			status, out, retry = l.Backend.Run(ctx, r.Model, r.ContentType, body)
		}
		if len(out) == 0 {
			status, out = 500, ErrorBody("internal", "job failed on the node")
		}
		l.mu.Lock()
		l.st.InFlight--
		if status == 200 {
			l.st.Served++
		} else {
			l.st.Failed++
		}
		l.mu.Unlock()
		if l.OnJob != nil {
			l.OnJob()
		}
		// A result for a dead connection is dropped (the hub already failed it); a run the hub cancelled still
		// answers, so the hub learns the tokens it used. Nobody takes the text of a cancelled run any more: a large one is
		// not sent, and it is released at the cancel, not only when it is this result's turn.
		if connCtx.Err() == nil {
			var mu sync.Mutex // for the two calls of shorten
			res := Result{Type: TypeResult, ID: r.ID, Status: status, Body: out, RetryAfter: retry, Usage: usage}
			shorten := func() {
				mu.Lock()
				defer mu.Unlock()
				if len(res.Body) > writeFragment {
					res.Status, res.Body, res.RetryAfter = 499, ErrorBody("canceled", "the hub stopped the run"), 0
				}
			}
			stop := context.AfterFunc(ctx, shorten)
			now := func() any {
				if !stop() {
					shorten() // cancelled; the other call may not have run yet
				}
				return res
			}
			if errors.Is(send(now), errFrameTooLarge) {
				res.Status, res.Body, res.RetryAfter = 502, answerTooLarge(), 0
				_ = send(res)
			}
		}
	}()
}

// runKey is a run id as the map key: the string itself, or a number's JSON text.
func runKey(id json.RawMessage) string {
	var s string
	if json.Unmarshal(id, &s) == nil {
		return s
	}
	return string(id)
}

// cancelRun stops the job with id (a cancel frame); unknown ids are ignored.
func (l *Link) cancelRun(id json.RawMessage) {
	l.mu.Lock()
	cancel := l.runs[runKey(id)]
	l.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func validID(id json.RawMessage) bool {
	if len(id) == 0 {
		return false
	}
	var s string
	if json.Unmarshal(id, &s) == nil {
		return len(s) >= 1 && len(s) <= 128
	}
	var n json.Number
	return json.Unmarshal(id, &n) == nil
}

func nonNil(m []Model) []Model {
	if m == nil {
		return []Model{}
	}
	return m
}

func isSlowClose(err error) bool {
	switch int(websocket.CloseStatus(err)) {
	case CloseBadHello, CloseReplaced, CloseTooMany, CloseRevoked:
		return true
	}
	return false
}

func closeErr(err error) error {
	switch int(websocket.CloseStatus(err)) {
	case -1:
		return err
	case CloseRevoked:
		return errors.New("hub does not accept this node's key (4401): if the node was removed there, pair again; if its account is switched off, the node connects again when it is on")
	case CloseReplaced:
		return errors.New("another connection with this node's token replaced this one (4409)")
	case CloseBadHello:
		return errors.New("hub refused the hello (4400)")
	case CloseTooMany:
		return errors.New("hub's node limit reached (4429)")
	case CloseTimeout:
		return errors.New("hub timed the connection out (4408)")
	default:
		return fmt.Errorf("hub closed the connection (%d)", websocket.CloseStatus(err))
	}
}
