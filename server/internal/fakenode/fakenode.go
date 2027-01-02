// SPDX-License-Identifier: Apache-2.0

// Package fakenode is a minimal model node that speaks docs/NODE_PROTOCOL.md and serves stub models: embeddings
// derived from the SHA-256 of the input, or fixed labels. It backs cmd/fakenode and the hub's tests.
package fakenode

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

// Options configures a fake node.
type Options struct {
	HubURL     string // ws://host:port or wss://host (the /v1/nodes/connect path is added when missing)
	Token      string // node key
	Name       string
	AppVersion string
	Models     []protocol.Model
	Device     protocol.Device
	Dim        int           // embedding size (default 8)
	Latency    time.Duration // simulated inference time
	Benchmark  []protocol.BenchResult
	// Handle overrides the stub inference; return the result to send, or ok=false to send nothing.
	Handle func(c *websocket.Conn, run protocol.Run) (protocol.Result, bool)
	// OnWelcome is called with the hub's welcome.
	OnWelcome func(protocol.Welcome)
	// OnRecipes is called with every hub → node "recipes" frame; the statuses it returns are sent back as
	// "recipeStatus" frames (a real node would install, benchmark and then report).
	OnRecipes func(protocol.Recipes) []protocol.RecipeStatus
	// Probe is sent in hello (docs/DEVICE_PROBE.md).
	Probe json.RawMessage
	// Direct is advertised in hello and every heartbeat (docs/DIRECT.md).
	Direct *protocol.Direct
	// Outbox: every value received is sent to the hub as a JSON frame (e.g. a protocol.DirectUsage).
	Outbox <-chan any
	// OnFrame is called with every hub → node frame other than run and recipes (e.g. "tickets").
	OnFrame func(typ string, data []byte)
	// Protections are reported in hello (default: charging + idle, serving); NoProtections reports none, like a
	// node from before owner protections.
	Protections   *protocol.Protections
	NoProtections bool
	// HeartbeatEvery overrides the hub's heartbeatSec (tests).
	HeartbeatEvery time.Duration
	// Header is added to the WebSocket upgrade request (e.g. proxy headers in tests).
	Header http.Header
	Logger *slog.Logger
	// Features are announced in hello (protocol.FeatureChatStream, protocol.FeatureCancel); none by default, like
	// an older node.
	Features []string
	// ChatChunkDelay is slept after each streamed chat chunk; ChatDropAfter > 0 closes the connection instead of
	// sending that chunk (a node lost mid-stream).
	ChatChunkDelay time.Duration
	ChatDropAfter  int

	drop     func()
	canceled *sync.Map // run id → struct{}: the hub sent "cancel"
	// JobKey enables end-to-end sealing (docs/E2E.md): the bundle signed by DeviceKey (generated when nil) is sent
	// in hello, and sealed runs are opened, served by the stub and answered sealed.
	JobKey    *ecdh.PrivateKey
	DeviceKey ed25519.PrivateKey
	// Seen is called with every run frame before it is served (tests: what did the hub forward?).
	Seen func(protocol.Run)
	// AdvertiseBundle replaces the advertised bundle (tests: a node copying another node's bundle), and NoProof
	// skips the proof of possession after the welcome.
	AdvertiseBundle *sealing.JobKey
	NoProof         bool
	// NoSealedChat answers sealed runs of chat models with 415 before opening them, like kinherd-node up to 0.3.8.
	NoSealedChat bool
	// PerBuyer (with JobKey, and the features protocol.FeaturePerBuyerKeys and protocol.FeatureSealAlias) answers
	// jobKeyFor with keys derived from DeviceKey's seed for the buyer pseudonym, and opens sealed runs that carry a
	// buyer with that buyer's keys (docs/E2E.md §3, "Per-buyer keys"). BuyerDelay delays each answer (tests:
	// timeouts); BuyerAnswer, if set, replaces the answer (tests: a node that misbehaves; nil = send nothing).
	PerBuyer    bool
	BuyerDelay  time.Duration
	BuyerAnswer func(f protocol.JobKeyFor, hub string, keys *sealing.BuyerKeys) *protocol.BuyerJobKey

	node   string // the name from the welcome (the sealing binding)
	alias  string // the welcome's sealAlias (with protocol.FeatureSealAlias): also opened, and reported inside sealed answers
	replay *sealing.ReplayGuard
	buyers *sealing.BuyerKeys
	hub    string
}

// DefaultModels is one stub image-embedding model.
func DefaultModels() []protocol.Model {
	return []protocol.Model{{ID: "stub-embed", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"}}
}

func (o *Options) defaults() {
	if o.Name == "" {
		o.Name = "fakenode"
	}
	if o.AppVersion == "" {
		o.AppVersion = "fakenode-0.1"
	}
	if o.Models == nil {
		o.Models = DefaultModels()
	}
	if o.Dim <= 0 {
		o.Dim = 8
	}
	if o.Device.Manufacturer == "" {
		o.Device = protocol.Device{Manufacturer: "Example", Model: "Fake Node", SoC: "virtual", OS: "linux", RAMMB: 1024, Accelerators: []string{"cpu"}}
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
}

// URL returns the connect URL for a hub base URL.
func URL(hub string) string {
	hub = strings.TrimRight(hub, "/")
	switch {
	case strings.HasPrefix(hub, "http://"):
		hub = "ws://" + strings.TrimPrefix(hub, "http://")
	case strings.HasPrefix(hub, "https://"):
		hub = "wss://" + strings.TrimPrefix(hub, "https://")
	}
	if !strings.HasSuffix(hub, "/v1/nodes/connect") {
		hub += "/v1/nodes/connect"
	}
	return hub
}

// Run connects once and serves until the connection ends or ctx is cancelled.
func Run(ctx context.Context, o Options) error {
	o.defaults()
	h := o.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	h.Set("Authorization", "Bearer "+o.Token)
	c, resp, err := websocket.Dial(ctx, URL(o.HubURL), &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		if resp != nil {
			return fmt.Errorf("connect: HTTP %d: %w", resp.StatusCode, err)
		}
		return fmt.Errorf("connect: %w", err)
	}
	defer c.CloseNow()
	o.drop = func() { _ = c.CloseNow() }
	o.canceled = &sync.Map{}
	c.SetReadLimit(64 << 20) // a 10 MB image is ~13.4 MB of base64
	send := func(v any) error {
		b, _ := json.Marshal(v)
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return c.Write(wctx, websocket.MessageText, b)
	}
	prot := o.Protections
	if prot == nil && !o.NoProtections {
		prot = &protocol.Protections{RequireCharging: true, RequireIdle: true, IdleMinutes: 10, Serving: true}
	}
	if o.NoProtections {
		prot = nil
	}
	var jk *sealing.JobKey
	if o.JobKey != nil {
		if o.DeviceKey == nil {
			_, o.DeviceKey, _ = ed25519.GenerateKey(nil)
		}
		now := time.Now()
		jk = sealing.SignEd25519(o.JobKey.PublicKey(), o.DeviceKey, now, now.Add(7*24*time.Hour))
		o.replay = sealing.NewReplayGuard(0)
		if o.PerBuyer {
			if o.buyers, err = sealing.NewBuyerKeys(o.DeviceKey.Seed(), now, nil, 0); err != nil {
				return err
			}
		}
	}
	if o.AdvertiseBundle != nil {
		jk = o.AdvertiseBundle
	}
	if err := send(protocol.Hello{Type: protocol.TypeHello, Name: o.Name, AppVersion: o.AppVersion, Models: o.Models, Device: o.Device, Direct: o.Direct, Probe: o.Probe,
		Protections: prot, Features: o.Features, JobKey: jk}); err != nil {
		return err
	}
	_, data, err := c.Read(ctx)
	if err != nil {
		return fmt.Errorf("waiting for welcome: %w", err)
	}
	var w protocol.Welcome
	if json.Unmarshal(data, &w) != nil || w.Type != protocol.TypeWelcome {
		return errors.New("hub did not answer with welcome")
	}
	o.node, o.alias, o.hub = w.Node, w.SealAlias, w.Hub
	if jk != nil && w.SealingNonce != "" && !o.NoProof && o.DeviceKey != nil { // proof of possession (docs/E2E.md §2)
		sig := ed25519.Sign(o.DeviceKey, sealing.ProofMessage(w.Hub, w.SealingNonce, jk.KID))
		if err := send(protocol.JobKeyProof{Type: protocol.TypeJobKeyProof, KID: jk.KID, Sig: base64.StdEncoding.EncodeToString(sig)}); err != nil {
			return err
		}
	}
	o.Logger.Info("connected to hub", "hub", w.Hub, "as", w.Node, "heartbeatSec", w.HeartbeatSec)
	if o.OnWelcome != nil {
		o.OnWelcome(w)
	}
	if len(o.Benchmark) > 0 {
		if err := send(protocol.Benchmark{Type: protocol.TypeBenchmark, Results: o.Benchmark}); err != nil {
			return err
		}
	}
	every := o.HeartbeatEvery
	if every <= 0 {
		every = time.Duration(max(w.HeartbeatSec, 5)) * time.Second
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if send(protocol.Heartbeat{Type: protocol.TypeHeartbeat, Models: o.Models, Queue: 0, Direct: o.Direct}) != nil {
					return
				}
			case v := <-o.Outbox:
				if send(v) != nil {
					return
				}
			}
		}
	}()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		var env protocol.Envelope
		if json.Unmarshal(data, &env) != nil {
			continue
		}
		if env.Type == protocol.TypeRecipes {
			var rs protocol.Recipes
			if json.Unmarshal(data, &rs) == nil && o.OnRecipes != nil {
				for _, st := range o.OnRecipes(rs) {
					st.Type = protocol.TypeRecipeSt
					if err := send(st); err != nil {
						return err
					}
				}
			}
			continue
		}
		if env.Type == protocol.TypeJobKeyFor {
			if o.OnFrame != nil {
				o.OnFrame(env.Type, data)
			}
			var f protocol.JobKeyFor
			if json.Unmarshal(data, &f) == nil && o.buyers != nil {
				go func() {
					if o.BuyerDelay > 0 {
						time.Sleep(o.BuyerDelay)
					}
					if a := o.buyerJobKey(f); a != nil {
						_ = send(*a)
					}
				}()
			}
			continue
		}
		if env.Type == protocol.TypeCancel {
			var c protocol.Cancel
			if json.Unmarshal(data, &c) == nil {
				o.canceled.Store(c.ID, struct{}{})
			}
		}
		var run protocol.Run
		if json.Unmarshal(data, &run) != nil || run.Type != protocol.TypeRun {
			if o.OnFrame != nil {
				o.OnFrame(env.Type, data)
			}
			continue
		}
		go func(run protocol.Run) {
			var res protocol.Result
			ok := true
			if o.Seen != nil {
				o.Seen(run)
			}
			if o.Handle != nil {
				res, ok = o.Handle(c, run)
			} else if m := o.model(run.Model); m != nil && m.Task == protocol.TaskChat && !sealing.IsContentType(run.ContentType) {
				res, ok = o.chat(run, m, send)
			} else {
				res = o.stub(run)
			}
			if ok {
				res.Type, res.ID = protocol.TypeResult, run.ID
				_ = send(res)
			}
		}(run)
	}
}

// RunForever reconnects with exponential backoff (1 s … 60 s) until ctx ends.
func RunForever(ctx context.Context, o Options) {
	o.defaults()
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := Run(ctx, o)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		o.Logger.Warn("disconnected from hub, reconnecting", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (o *Options) model(id string) *protocol.Model {
	for i := range o.Models {
		if o.Models[i].ID == id {
			return &o.Models[i]
		}
	}
	return nil
}

func errorBody(code, msg string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": msg}})
	return b
}

func (o *Options) stub(run protocol.Run) protocol.Result {
	var model *protocol.Model
	for i := range o.Models {
		if o.Models[i].ID == run.Model {
			model = &o.Models[i]
		}
	}
	if model == nil {
		return protocol.Result{Status: 404, Body: errorBody("model_not_found", "no model \""+run.Model+"\" on this node")}
	}
	body, err := base64.StdEncoding.DecodeString(run.BodyB64)
	if err != nil || len(body) == 0 {
		return protocol.Result{Status: 400, Body: errorBody("bad_request", "body is not valid base64")}
	}
	if sealing.IsContentType(run.ContentType) {
		if o.NoSealedChat && model.Task == protocol.TaskChat {
			return protocol.Result{Status: 415, Body: errorBody("unsupported_media_type", "sealed bodies are not accepted for chat models yet")}
		}
		return o.sealed(run, body)
	}
	text := strings.HasPrefix(run.ContentType, "text/")
	if text != (model.Task == "text-embedding") {
		return protocol.Result{Status: 415, Body: errorBody("unsupported_media_type", "model "+model.ID+" does not accept "+run.ContentType)}
	}
	start := time.Now()
	if o.Latency > 0 {
		time.Sleep(o.Latency)
	}
	out := map[string]any{}
	if model.Task == "image-classification" {
		out["labels"] = []map[string]any{{"label": "stub", "score": 0.9}, {"label": "other", "score": 0.1}}
	} else {
		out["embedding"] = Embedding(body, o.Dim)
	}
	ms := float64(time.Since(start).Microseconds()) / 1000
	b, _ := json.Marshal(map[string]any{
		"model": map[string]string{"id": model.ID, "version": model.Version}, "output": out, "ms": int(ms), "backend": model.Backend,
		"servedBy": o.Name, "timings": map[string]float64{"invoke": math.Round(ms*10) / 10, "total": math.Round(ms*10) / 10},
	})
	return protocol.Result{Status: 200, Body: b}
}

// Embedding is the stub's deterministic, L2-normalised vector for body.
func Embedding(body []byte, dim int) []float64 {
	v := make([]float64, dim)
	var norm float64
	seed := sha256.Sum256(body)
	for i := 0; i < dim; i++ {
		h := sha256.Sum256(append(seed[:], byte(i), byte(i>>8)))
		x := float64(int32(binary.BigEndian.Uint32(h[:4]))) / math.MaxInt32
		v[i] = x
		norm += x * x
	}
	norm = math.Sqrt(norm)
	for i := range v {
		v[i] = math.Round(v[i]/norm*1e6) / 1e6
	}
	return v
}

// sealed opens a sealed run, serves the inner body with the stub and seals the answer (docs/E2E.md §6).
func (o *Options) sealed(run protocol.Run, env []byte) protocol.Result {
	if o.JobKey == nil {
		return protocol.Result{Status: 409, Body: errorBody("job_key_unknown", "this node takes no sealed runs")}
	}
	bound := o.node
	if o.alias != "" && run.Bind == protocol.BindAlias { // docs/E2E.md §3 "Seller alias": only the name the hub says, no fallback
		bound = o.alias
	}
	var ring sealing.KeyRing = sealing.SingleKey{Priv: o.JobKey}
	if run.Buyer != "" { // per-buyer keys: that buyer's keys and alias only
		if o.buyers == nil || run.Bind != protocol.BindAlias || run.Alias == "" {
			return protocol.Result{Status: 409, Body: errorBody("job_key_unknown", "no per-buyer job keys for this run")}
		}
		ring, bound = o.buyers.Ring(run.Buyer), run.Alias
	}
	req, err := sealing.OpenRequest(ring, sealing.Binding{Node: bound, Model: run.Model}, env)
	if err == nil {
		err = o.replay.Check(req, time.Now())
	}
	if err != nil {
		return protocol.Result{Status: sealing.Status(err), Body: errorBody(sealing.Code(err), err.Error())}
	}
	inner := run
	inner.ContentType, inner.BodyB64 = req.ContentType, base64.StdEncoding.EncodeToString(req.Body)
	var res protocol.Result
	if m := o.model(run.Model); m != nil && m.Task == protocol.TaskChat { // sealed chat: one piece, never streamed
		inner.Stream = false
		res, _ = o.chat(inner, m, func(any) error { return nil })
	} else {
		res = o.stub(inner)
	}
	if (o.alias != "" || run.Buyer != "") && res.Status == 200 { // with the alias feature: servedBy is the name the request was bound to
		var m map[string]any
		if json.Unmarshal(res.Body, &m) == nil {
			m["servedBy"] = bound
			res.Body, _ = json.Marshal(m)
		}
	}
	renv, err := req.SealResponse("application/json", res.Body)
	if err != nil {
		return protocol.Result{Status: 500, Body: errorBody("internal", "sealing the answer failed")}
	}
	ans := map[string]any{"sealed": base64.StdEncoding.EncodeToString(renv)}
	if res.Status != 200 {
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(res.Body, &e)
		ans["error"] = map[string]string{"code": e.Error.Code, "message": "sealed"}
	}
	res.Body, _ = json.Marshal(ans)
	return res
}

// buyerJobKey answers a jobKeyFor with the buyer's v2 bundle and its proof (or BuyerAnswer's frame).
func (o *Options) buyerJobKey(f protocol.JobKeyFor) *protocol.BuyerJobKey {
	if o.BuyerAnswer != nil {
		return o.BuyerAnswer(f, o.hub, o.buyers)
	}
	a := &protocol.BuyerJobKey{Type: protocol.TypeBuyerJobKey, Buyer: f.Buyer, Nonce: f.Nonce}
	jk, err := o.buyers.Bundle(f.Buyer)
	if err == nil {
		a.Sig, err = o.buyers.Proof(o.hub, f.Nonce, f.Buyer, jk.KID)
	}
	if err != nil {
		a.Error = err.Error()
		return a
	}
	a.JobKey = jk
	return a
}
