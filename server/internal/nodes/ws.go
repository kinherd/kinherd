// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

// WSConfig tunes WebSocket sessions.
type WSConfig struct {
	HeartbeatSec int           // told to the node in welcome
	Ping         time.Duration // WebSocket ping interval
	HelloTimeout time.Duration
	ReadLimit    int64
	Pending      bool // the node key awaits admin approval: the node is connected but never routed
	// Approved, if set, reads the approval of a Pending key again once the node is attached: one given since the request
	// was checked reached only the nodes attached then. An error ends the session, so the node tries again.
	Approved func() (bool, error)
	// KeyState, if set, looks the key up again once the session is known to the manager: a key disabled or revoked since
	// the request was authenticated closes only the sessions known then.
	KeyState func(keyID int64) KeyState
	// LAN: the node's link reached the hub over the owner's LAN (the LAN listener, or a private address without
	// Cloudflare on the main listener); relayed runs on it can be local (docs/SERVER.md, "Local only").
	LAN bool
}

// MaxFrame is the largest frame accepted from a node (a result with a large embedding, or a benchmark).
const MaxFrame = 16 << 20

// ServeWS upgrades the request and runs the session for node name (already authenticated with its node key) until
// the connection ends or ctx (the hub's lifetime) is cancelled. The node is routable from its hello until it
// disconnects or is silent for Offline.
func (m *Manager) ServeWS(ctx context.Context, w http.ResponseWriter, r *http.Request, name string, keyID int64, remoteIP string, cfg WSConfig) {
	// The HTTP server's read/write deadlines must not apply to a long-lived socket.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		slog.Warn("node websocket upgrade failed", "node", name, "err", err)
		return
	}
	if cfg.ReadLimit <= 0 {
		cfg.ReadLimit = MaxFrame
	}
	if cfg.HelloTimeout <= 0 {
		cfg.HelloTimeout = 15 * time.Second
	}
	if cfg.Ping <= 0 {
		cfg.Ping = 20 * time.Second
	}
	c.SetReadLimit(cfg.ReadLimit)
	m.session(ctx, c, name, keyID, remoteIP, cfg)
}

type wsSession struct {
	c       *websocket.Conn
	node    *Node
	mu      sync.Mutex // guards pending only, so result and chunk frames never wait for a write
	pending map[string]*pendingRun
	wmu     chan struct{} // cap 1: serialises messages (write); a channel, so a caller can stop waiting for it
	closed  chan struct{}
	once    sync.Once
	last    atomic.Int64  // unix nanos of the last frame or pong
	dropped bool          // its key was disabled or revoked before the node was attached (guarded by Manager.mu)
	grace   time.Duration // Manager.CancelGrace

	ctx                  context.Context // the session's own; cancel drops the link
	cancelSession        context.CancelFunc
	writeStall, writeMax time.Duration // Manager
}

// MaxStreamBuffer bounds the chunk bytes one streamed run may hold while its caller is slower than the node; a run
// beyond it fails (the client cannot keep up) instead of growing without limit.
const MaxStreamBuffer = 8 << 20

// pendingRun is one run waiting for its node: chunks (streamed runs) and then the result, in arrival order. The
// session's read loop appends; the run's goroutine drains, so a slow caller never blocks the node's other frames.
type pendingRun struct {
	mu       sync.Mutex
	items    []runItem
	bytes    int
	overflow bool
	notify   chan struct{} // cap 1: something was appended
}

type runItem struct {
	chunk  json.RawMessage
	result *protocol.Result
}

func newPendingRun() *pendingRun { return &pendingRun{notify: make(chan struct{}, 1)} }

func (p *pendingRun) push(it runItem) {
	p.mu.Lock()
	if it.chunk != nil {
		if p.bytes+len(it.chunk) > MaxStreamBuffer {
			p.overflow = true
			p.mu.Unlock()
			p.wake()
			return
		}
		p.bytes += len(it.chunk)
	}
	p.items = append(p.items, it)
	p.mu.Unlock()
	p.wake()
}

func (p *pendingRun) wake() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

// take returns what arrived since the last call.
func (p *pendingRun) take() ([]runItem, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	items := p.items
	p.items, p.bytes = nil, 0
	return items, p.overflow
}

func (m *Manager) session(parent context.Context, c *websocket.Conn, name string, keyID int64, ip string, cfg WSConfig) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	s := &wsSession{c: c, pending: map[string]*pendingRun{}, wmu: make(chan struct{}, 1), closed: make(chan struct{}), grace: m.CancelGrace,
		ctx: ctx, cancelSession: cancel, writeStall: m.writeStall, writeMax: m.writeMax}
	defer s.close(int(websocket.StatusNormalClosure), "")
	// Track the session from the start of the handshake, so a revoke closes it even before it attaches.
	m.mu.Lock()
	if keyID != 0 && m.revoked[keyID] {
		m.mu.Unlock()
		s.close(CloseRevoked, "node key revoked")
		return
	}
	m.pending[s] = keyID
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.pending, s); m.mu.Unlock() }()
	if keyID != 0 && cfg.KeyState != nil && cfg.KeyState(keyID) != KeyActive {
		s.close(CloseRevoked, "node key disabled or revoked")
		return
	}
	// A revoke during the handshake calls s.close, whose Close handshake ends the pending hello Read. (Cancelling
	// the Read's context instead would drop the connection without the close frame.)

	hctx, hcancel := context.WithTimeout(ctx, cfg.HelloTimeout)
	typ, data, err := c.Read(hctx)
	hcancel()
	var hello protocol.Hello
	if err != nil || typ != websocket.MessageText || json.Unmarshal(data, &hello) != nil || hello.Type != protocol.TypeHello {
		s.close(protocol.CloseBadHello, "first frame must be a hello")
		return
	}
	models, err := m.sanitizeModels(hello.Models)
	if err != nil {
		s.close(protocol.CloseBadHello, err.Error())
		return
	}
	n := &Node{Name: name, KeyID: keyID, Source: SourceWebSocket, Label: trunc(hello.Name, 64), AppVersion: trunc(hello.AppVersion, 64),
		Device: sanitizeDevice(hello.Device), RemoteIP: ip, LANLink: cfg.LAN, t: s, pending: cfg.Pending}
	n.pendingFlag.Store(cfg.Pending)
	n.protect = sanitizeProtections(hello.Protections)
	n.features = sanitizeFeatures(hello.Features)
	nonce := n.offerJobKey(m.checkJobKey(name, hello.JobKey)) // routed only after its jobKeyProof (sealing.go)
	if hello.Direct != nil {
		if d, err := sanitizeDirect(hello.Direct); err != nil {
			slog.Warn("node direct advertisement ignored", "node", name, "err", err)
		} else {
			n.direct = d
		}
	}
	s.node = n
	s.wmu <- struct{}{} // the node can be reached once it is attached: whoever writes to it waits until the welcome is out
	old, also, err := m.attach(n, models)
	if errors.Is(err, ErrRevoked) {
		s.close(CloseRevoked, "node key revoked")
		return
	}
	if err != nil {
		s.close(protocol.CloseTooMany, err.Error())
		return
	}
	if old != nil {
		old.t.close(protocol.CloseReplaced, "replaced by a new connection from the same node")
	}
	for _, o := range also {
		o.t.close(protocol.CloseReplaced, "replaced by a new connection with the same node key")
	}
	defer m.detach(n)
	if cfg.Pending && cfg.Approved != nil {
		ok, err := cfg.Approved()
		if err != nil {
			s.close(int(websocket.StatusTryAgainLater), "could not check this node's approval; try again")
			return
		}
		if ok {
			m.Approve(keyID)
		}
	}
	wf := protocol.Welcome{Type: protocol.TypeWelcome, Hub: m.cfg.HubName, HeartbeatSec: cfg.HeartbeatSec,
		Node: name, MaxInFlight: m.cfg.MaxInFlight, Pending: n.Pending(), LAN: m.LAN(), SealingNonce: nonce, RoutesOnServing: true}
	if m.Revocations != nil {
		wf.Revocations = m.Revocations()
	}
	if m.SealAlias != nil && n.HasFeature(protocol.FeatureSealAlias) {
		wf.SealAlias = m.SealAlias(name, keyID)
	}
	if m.TicketKeys != nil {
		if keys := m.TicketKeys(); len(keys) > 0 {
			wf.Tickets, wf.TicketKeys = &keys[0], keys
		}
	}
	welcome, _ := json.Marshal(wf)
	err = s.writeNow(welcome)
	<-s.wmu
	if err != nil {
		return
	}
	logIP := ip
	if m.cfg.LogIP != nil {
		logIP = m.cfg.LogIP(ip)
	}
	slog.Info("node connected", "node", name, "label", n.Label, "ip", logIP, "models", len(models), "appVersion", n.AppVersion)
	s.last.Store(time.Now().UnixNano())
	if m.OnWelcome != nil {
		go m.OnWelcome(n)
	}
	if len(hello.Probe) > 0 && m.OnProbe != nil {
		go m.OnProbe(n, hello.Probe)
	}

	go s.watchdog(ctx, cancel, cfg.Ping, m.cfg.Offline)
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			slog.Info("node disconnected", "node", name, "err", closeReason(err))
			return
		}
		s.last.Store(time.Now().UnixNano())
		if typ != websocket.MessageText {
			continue
		}
		m.handleFrame(n, s, data)
	}
}

func closeReason(err error) string {
	if st := websocket.CloseStatus(err); st != -1 {
		return fmt.Sprintf("closed %d", st)
	}
	return err.Error()
}

func (m *Manager) handleFrame(n *Node, s *wsSession, data []byte) {
	var env protocol.Envelope
	if json.Unmarshal(data, &env) != nil {
		slog.Debug("node sent a non-JSON frame", "node", n.Name)
		return
	}
	switch env.Type {
	case protocol.TypeHeartbeat, protocol.TypeHello:
		var hb protocol.Heartbeat
		if json.Unmarshal(data, &hb) != nil {
			return
		}
		var models []protocol.Model
		if hb.Models != nil {
			var err error
			if models, err = m.sanitizeModels(hb.Models); err != nil {
				slog.Warn("node heartbeat with bad models ignored", "node", n.Name, "err", err)
				return
			}
		}
		q := hb.Queue
		var d *directInfo
		set := false
		if hb.Direct != nil {
			var err error
			if d, err = sanitizeDirect(hb.Direct); err != nil {
				slog.Warn("node direct advertisement ignored", "node", n.Name, "err", err)
			} else {
				set = true
			}
		}
		if hb.JobKey != nil {
			if k := m.checkJobKey(n.Name, hb.JobKey); k != nil {
				m.rotateJobKey(n, k)
			}
		}
		if hb.Protections != nil {
			m.setProtections(n, sanitizeProtections(hb.Protections))
		}
		m.touchDirect(n, models, &q, d, set)
	case protocol.TypeResult:
		var r protocol.Result
		if json.Unmarshal(data, &r) != nil || r.ID == "" {
			return
		}
		s.mu.Lock()
		p := s.pending[r.ID]
		delete(s.pending, r.ID)
		s.mu.Unlock()
		if p != nil {
			p.push(runItem{result: &r})
		}
		m.touch(n, nil, nil)
	case protocol.TypeChunk:
		var c protocol.Chunk
		if json.Unmarshal(data, &c) != nil || c.ID == "" || len(c.Data) == 0 || c.Data[0] != '{' {
			return
		}
		s.mu.Lock()
		p := s.pending[c.ID]
		s.mu.Unlock()
		if p != nil {
			p.push(runItem{chunk: c.Data})
		}
	case protocol.TypeBenchmark:
		var b protocol.Benchmark
		if json.Unmarshal(data, &b) != nil {
			return
		}
		if m.OnBenchmark != nil {
			m.OnBenchmark(n, b)
		}
	case protocol.TypeRecipeSt:
		var st protocol.RecipeStatus
		if json.Unmarshal(data, &st) != nil || st.Recipe == "" {
			return
		}
		st.Recipe, st.Status, st.Notes = trunc(st.Recipe, 64), trunc(st.Status, 16), trunc(st.Notes, 2000)
		if m.OnRecipeStatus != nil {
			m.OnRecipeStatus(n, st)
		}
	case protocol.TypeJobKeyProof:
		var p protocol.JobKeyProof
		if json.Unmarshal(data, &p) == nil {
			b, _ := json.Marshal(m.proveJobKey(n, p))
			// Written from the read loop, under wmu: the only write that can hold up reading.
			wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = s.write(wctx, b)
			cancel()
		}
	case protocol.TypeBuyerJobKey:
		var a protocol.BuyerJobKey
		if json.Unmarshal(data, &a) == nil && a.Buyer != "" {
			m.buyerJobKey(n, a) // in the read loop: at most one answer per pending request is verified
		}
	case protocol.TypeDirectUse:
		var u protocol.DirectUsage
		if json.Unmarshal(data, &u) != nil || len(u.Items) == 0 {
			return
		}
		if n.Pending() {
			slog.Info("directUsage ignored: node awaits approval", "node", n.Name)
			return
		}
		if len(u.Items) > MaxDirectUsageItems {
			u.Items = u.Items[:MaxDirectUsageItems]
		}
		if m.OnDirectUsage != nil {
			m.OnDirectUsage(n, u)
		}
	default:
		slog.Debug("node sent an unknown frame type", "node", n.Name, "type", trunc(env.Type, 32))
	}
}

// watchdog pings every interval and closes the connection after offline without any frame or pong.
func (s *wsSession) watchdog(ctx context.Context, cancel context.CancelFunc, every, offline time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.closed:
			return
		case <-t.C:
			pctx, pc := context.WithTimeout(ctx, every)
			if err := s.c.Ping(pctx); err == nil {
				s.last.Store(time.Now().UnixNano())
			}
			pc()
			if time.Since(time.Unix(0, s.last.Load())) > offline {
				slog.Warn("node silent, disconnecting", "node", s.node.Name, "offline", offline)
				s.close(protocol.CloseTimeout, "no traffic")
				cancel()
				return
			}
		}
	}
}

// writeFragment is the size of the pieces a large message is sent in. Pings and pongs go out between them, so a run
// frame on a slow link does not end the connection (the WebSocket library gives a pong 5 s, so a link needs about
// 0.4 Mbit/s). Each piece costs CPU: with 64 KB a large image took the hub a good tenth more.
const writeFragment = 256 << 10

// write sends one message. ctx bounds only the wait for the link: the library closes the whole connection when the
// context of a write ends, so a started message is finished under the session's own context, whatever happens to its
// caller. That caller waits for the end of the write and keeps its slot meanwhile, as the link is in use. The link is
// dropped when a piece makes no progress for writeStall or the message takes longer than writeMax.
func (s *wsSession) write(ctx context.Context, b []byte) error {
	select {
	case s.wmu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closed:
		return net.ErrClosed
	}
	defer func() { <-s.wmu }()
	if ctx.Err() != nil { // both were ready
		return ctx.Err()
	}
	return s.writeNow(b)
}

// writeNow is write for a caller that holds wmu.
func (s *wsSession) writeNow(b []byte) error {
	wctx, cancel := context.WithTimeout(s.ctx, s.writeMax)
	defer cancel()
	stall := time.AfterFunc(s.writeStall, cancel)
	defer stall.Stop()
	var err error
	if len(b) <= writeFragment {
		err = s.c.Write(wctx, websocket.MessageText, b)
	} else {
		err = s.writeFragments(wctx, b, stall)
	}
	if err != nil && !errors.Is(err, net.ErrClosed) {
		// The message is cut: the library would let nothing else follow it, while pings still pass.
		s.cancelSession()
	}
	return err
}

func (s *wsSession) writeFragments(ctx context.Context, b []byte, stall *time.Timer) error {
	w, err := s.c.Writer(ctx, websocket.MessageText)
	if err != nil {
		return err
	}
	for len(b) > 0 {
		n := min(len(b), writeFragment)
		if _, err := w.Write(b[:n]); err != nil {
			return err
		}
		b = b[n:]
		stall.Reset(s.writeStall)
	}
	return w.Close()
}

func (s *wsSession) close(code int, reason string) {
	s.once.Do(func() {
		close(s.closed)
		go func() { _ = s.c.Close(websocket.StatusCode(code), reason) }()
	})
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *wsSession) run(ctx context.Context, model, contentType string, body []byte) (Answer, error) {
	select {
	case <-s.closed:
		return Answer{}, fmt.Errorf("%w: node disconnected", ErrTransport)
	default:
	}
	id := newID()
	p := newPendingRun()
	s.mu.Lock()
	s.pending[id] = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()
	onChunk := streamOf(ctx)
	stream := onChunk != nil && s.node != nil && s.node.HasFeature(protocol.FeatureChatStream)
	bind, buyer, alias := "", "", ""
	if contentType == sealing.ContentType && s.node != nil && s.node.HasFeature(protocol.FeatureSealAlias) {
		bind = sealBindOf(ctx)                                      // the one name this sealed request opens with (docs/E2E.md §3, "Seller alias")
		if b, a := sealBuyerOf(ctx); b != "" && s.node.perBuyer() { // per-buyer keys (buyerkeys.go): that buyer's alias
			bind, buyer, alias = protocol.BindAlias, b, a
		}
	}
	frame, _ := json.Marshal(protocol.Run{Type: protocol.TypeRun, ID: id, Model: model, ContentType: contentType,
		BodyB64: base64.StdEncoding.EncodeToString(body), Path: RunPath(clientLAN(ctx), s.node != nil && s.node.LANLink), Stream: stream, Bind: bind,
		Buyer: buyer, Alias: alias, OtherOwner: runOtherOwner(ctx)})
	if err := s.write(ctx, frame); err != nil {
		if ctx.Err() != nil {
			return Answer{}, ctxErr(ctx)
		}
		return Answer{}, fmt.Errorf("%w: send failed: %v", ErrTransport, err)
	}
	// drain hands what arrived to the caller; done = the result came (or the run must end).
	drain := func() (Answer, bool, error) {
		items, overflow := p.take()
		for _, it := range items {
			if it.result != nil {
				r := it.result
				if len(r.Body) == 0 || r.Body[0] != '{' {
					return Answer{Status: 502, Body: nil}, true, nil
				}
				return Answer{Status: r.Status, Body: r.Body, RetryAfter: r.RetryAfter, Usage: r.Usage}, true, nil
			}
			if !stream {
				continue // chunks nobody asked for
			}
			if err := onChunk(StreamChunk{Data: it.chunk}); err != nil {
				return s.stop(id, p), true, ErrCanceled
			}
		}
		if overflow {
			return s.stop(id, p), true, ErrCanceled
		}
		return Answer{}, false, nil
	}
	for {
		select {
		case <-p.notify:
			if a, done, err := drain(); done {
				return a, err
			}
		case <-s.closed:
			if a, done, err := drain(); done { // the result may have arrived just before the close
				return a, err
			}
			return Answer{}, fmt.Errorf("%w: node disconnected during the request", ErrTransport)
		case <-ctx.Done():
			return s.stop(id, p), ctxErr(ctx)
		}
	}
}

// stop cancels run id on the node and, for nodes with FeatureCancel, waits up to the manager's CancelGrace for its
// final result, whose usage (the tokens spent before the cancel) is returned in the Answer.
func (s *wsSession) stop(id string, p *pendingRun) Answer {
	if s.node == nil || !s.node.HasFeature(protocol.FeatureCancel) {
		return Answer{}
	}
	s.cancel(id)
	grace := 2 * time.Second
	if s.grace > 0 {
		grace = s.grace
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	for {
		items, _ := p.take()
		for _, it := range items {
			if it.result != nil {
				if it.result.Usage.Valid() {
					return Answer{Usage: it.result.Usage}
				}
				return Answer{}
			}
		}
		select {
		case <-p.notify:
		case <-s.closed:
			return Answer{}
		case <-t.C:
			return Answer{}
		}
	}
}

// cancel tells a node that announced FeatureCancel to stop run id (in the background, when the link is free).
func (s *wsSession) cancel(id string) {
	if s.node == nil || !s.node.HasFeature(protocol.FeatureCancel) {
		return
	}
	frame, _ := json.Marshal(protocol.Cancel{Type: protocol.TypeCancel, ID: id})
	go func() { _ = s.send(s.ctx, frame) }()
}

func sanitizeFeatures(in []string) []string {
	var out []string
	for _, f := range in {
		if len(out) == 16 {
			break
		}
		if f != "" && len(f) <= 32 {
			out = append(out, f)
		}
	}
	return out
}

// send writes one frame to the node (hub → node messages other than run).
func (s *wsSession) send(ctx context.Context, b []byte) error {
	select {
	case <-s.closed:
		return fmt.Errorf("%w: node disconnected", ErrTransport)
	default:
	}
	return s.write(ctx, b)
}

func sanitizeDevice(d protocol.Device) protocol.Device {
	d.Manufacturer, d.Model, d.SoC, d.OS = trunc(d.Manufacturer, 128), trunc(d.Model, 128), trunc(d.SoC, 128), trunc(d.OS, 128)
	d.OSVersion = trunc(d.OSVersion, 32)
	if len(d.ABI) > 8 {
		d.ABI = d.ABI[:8]
	}
	for i := range d.ABI {
		d.ABI[i] = trunc(d.ABI[i], 32)
	}
	if len(d.Accelerators) > 16 {
		d.Accelerators = d.Accelerators[:16]
	}
	for i := range d.Accelerators {
		d.Accelerators[i] = trunc(d.Accelerators[i], 32)
	}
	return d
}
