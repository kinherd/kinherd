// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/sealing"
)

type sealedKeys struct {
	Keys []struct {
		Node        string          `json:"node"`
		JobKey      sealing.JobKey  `json:"jobKey"`
		Fingerprint string          `json:"fingerprint"`
		Short       string          `json:"short"`
		Raw         json.RawMessage `json:"-"`
	} `json:"keys"`
}

func TestSealedRelay(t *testing.T) {
	e := newEnv(t, nil)
	job, _ := ecdh.X25519().GenerateKey(nil)
	_, dev, _ := ed25519.GenerateKey(nil)
	var mu sync.Mutex
	var seen []protocol.Run
	e.node("tv", fakenode.Options{JobKey: job, DeviceKey: dev, Seen: func(r protocol.Run) { mu.Lock(); seen = append(seen, r); mu.Unlock() }})
	waitJobKey(t, e, "tv")
	key := e.key("mac", "client", nil, 0)

	// The client fetches the job key, checks it against its out-of-band pin and seals.
	r := e.do("GET", "/v1/sealing/keys?model=stub-embed", key, nil)
	var ks sealedKeys
	if r.status != 200 || json.Unmarshal(r.body, &ks) != nil || len(ks.Keys) != 1 || ks.Keys[0].Node != "tv" {
		t.Fatalf("keys: %d %s", r.status, r.body)
	}
	k := ks.Keys[0]
	pin := sealing.Short(k.JobKey.Fingerprint())
	if k.Short != pin || k.JobKey.KID != sealing.KeyID(job.PublicKey().Bytes()) {
		t.Fatalf("key %+v", k)
	}
	if _, err := k.JobKey.Trust(time.Now(), "", false); err == nil {
		t.Fatal("unpinned key trusted by default")
	}
	if _, err := k.JobKey.Trust(time.Now(), pin, false); err != nil {
		t.Fatal(err)
	}
	pub, _ := k.JobKey.PublicKey()
	img := jpegBytes(t)
	env, pending, err := sealing.SealRequest(pub, sealing.Binding{Node: "tv", Model: "stub-embed"}, "image/jpeg", img, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r = e.do("POST", "/v1/models/stub-embed/run", key, env, "Content-Type", sealing.ContentType)
	if r.status != 200 {
		t.Fatalf("sealed run: %d %s", r.status, r.body)
	}
	out := r.json(t)
	if out["servedBy"] != "tv" || out["via"] != "test-hub" || out["output"] != nil {
		t.Fatalf("answer metadata %v", out)
	}
	renv, _ := base64.StdEncoding.DecodeString(out["sealed"].(string))
	ct, body, err := pending.OpenResponse(renv)
	if err != nil || ct != "application/json" {
		t.Fatalf("open: %v", err)
	}
	var inner map[string]any
	if json.Unmarshal(body, &inner) != nil || inner["output"] == nil {
		t.Fatalf("inner %s", body)
	}
	// The hub forwarded the envelope byte for byte, marked as sealed, and never looked inside.
	mu.Lock()
	if len(seen) != 1 || seen[0].ContentType != sealing.ContentType || seen[0].BodyB64 != base64.StdEncoding.EncodeToString(env) {
		t.Fatalf("forwarded %+v", seen)
	}
	mu.Unlock()
	if bytes.Contains(r.body, img[:32]) {
		t.Fatal("plaintext in the hub's answer")
	}

	// Replay of the same envelope: the node refuses it.
	r = e.do("POST", "/v1/models/stub-embed/run", key, env, "Content-Type", sealing.ContentType)
	if r.status != 409 || errCode(t, r) != "sealed_replay" {
		t.Fatalf("replay: %d %s", r.status, r.body)
	}
	// Bound to the model: the same kind of envelope for another binding does not open on the node.
	env2, _, _ := sealing.SealRequest(pub, sealing.Binding{Node: "tv", Model: "other"}, "image/jpeg", img, time.Now())
	if r = e.do("POST", "/v1/models/stub-embed/run", key, env2, "Content-Type", sealing.ContentType); r.status != 400 || errCode(t, r) != "sealed_invalid" {
		t.Fatalf("wrong binding: %d %s", r.status, r.body)
	}
	// A node error after opening keeps its code readable and its detail sealed.
	env3, p3, _ := sealing.SealRequest(pub, sealing.Binding{Node: "tv", Model: "stub-embed"}, "text/plain", []byte("hi"), time.Now())
	r = e.do("POST", "/v1/models/stub-embed/run", key, env3, "Content-Type", sealing.ContentType)
	if r.status != 415 || errCode(t, r) != "unsupported_media_type" || r.json(t)["error"].(map[string]any)["message"] != "sealed" {
		t.Fatalf("sealed error: %d %s", r.status, r.body)
	}
	renv, _ = base64.StdEncoding.DecodeString(r.json(t)["sealed"].(string))
	if _, b, err := p3.OpenResponse(renv); err != nil || !strings.Contains(string(b), "does not accept text/plain") {
		t.Fatalf("sealed error detail %s %v", b, err)
	}

	// Garbage with the sealed content type: refused at the hub, never forwarded.
	if r = e.do("POST", "/v1/models/stub-embed/run", key, img, "Content-Type", sealing.ContentType); r.status != 400 || errCode(t, r) != "sealed_invalid" {
		t.Fatalf("garbage: %d %s", r.status, r.body)
	}
	// Sealed to a key no node holds.
	other, _ := ecdh.X25519().GenerateKey(nil)
	env4, _, _ := sealing.SealRequest(other.PublicKey().Bytes(), sealing.Binding{Node: "tv", Model: "stub-embed"}, "image/jpeg", img, time.Now())
	if r = e.do("POST", "/v1/models/stub-embed/run", key, env4, "Content-Type", sealing.ContentType); r.status != 409 || errCode(t, r) != "job_key_unknown" {
		t.Fatalf("unknown key: %d %s", r.status, r.body)
	}
	// /v1/embed does not take sealed bodies.
	if r = e.do("POST", "/v1/embed", key, env, "Content-Type", sealing.ContentType); r.status != 415 {
		t.Fatalf("legacy embed: %d %s", r.status, r.body)
	}
	// Nor do the OpenAI-compatible endpoints (embeddings, chat).
	for _, path := range []string{"/openai/v1/embeddings", "/openai/v1/chat/completions"} {
		if r = e.do("POST", path, key, env, "Content-Type", sealing.ContentType); r.status != 415 {
			t.Fatalf("%s: %d %s", path, r.status, r.body)
		}
	}
	mu.Lock()
	if len(seen) != 4 { // the first run, the replay, the wrong binding, the text body: nothing else reached the node
		t.Fatalf("node saw %d runs", len(seen))
	}
	mu.Unlock()

	// The owner's node list shows the fingerprint to compare with the node's screen.
	nodes := e.do("GET", "/v1/nodes", adminKey, nil).json(t)["nodes"].([]any)
	sl, _ := nodes[0].(map[string]any)["sealing"].(map[string]any)
	if sl == nil || sl["short"] != pin || sl["kid"] != k.JobKey.KID {
		t.Fatalf("nodes sealing %v", nodes[0])
	}
}

func TestSealedNeedsJobKey(t *testing.T) {
	e := newEnv(t, nil)
	var mu sync.Mutex
	runs := 0
	e.node("tv", fakenode.Options{Seen: func(protocol.Run) { mu.Lock(); runs++; mu.Unlock() }}) // no job key
	key := e.key("mac", "client", nil, 0)
	r := e.do("GET", "/v1/sealing/keys?model=stub-embed", key, nil)
	if r.status != 200 || !bytes.Contains(r.body, []byte(`"keys":[]`)) {
		t.Fatalf("keys: %d %s", r.status, r.body)
	}
	job, _ := ecdh.X25519().GenerateKey(nil)
	env, _, _ := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: "tv", Model: "stub-embed"}, "image/jpeg", jpegBytes(t), time.Now())
	if r = e.do("POST", "/v1/models/stub-embed/run", key, env, "Content-Type", sealing.ContentType); r.status != 409 || errCode(t, r) != "job_key_unknown" {
		t.Fatalf("no job key: %d %s", r.status, r.body)
	}
	mu.Lock()
	n := runs
	mu.Unlock()
	if n != 0 {
		t.Fatal("a sealed body reached a node without a job key")
	}
	if r = e.do("GET", "/v1/sealing/keys?model=nope", key, nil); r.status != 404 {
		t.Fatalf("unknown model: %d", r.status)
	}
	if r = e.do("GET", "/v1/sealing/keys", key, nil); r.status != 400 {
		t.Fatalf("no model: %d", r.status)
	}
	// Unsealed jobs keep working.
	if r = e.do("POST", "/v1/models/stub-embed/run", key, jpegBytes(t), "Content-Type", "image/jpeg"); r.status != 200 {
		t.Fatalf("plain run: %d %s", r.status, r.body)
	}
}

func TestSealedRoutesOnlyToKeyHolder(t *testing.T) {
	e := newEnv(t, nil)
	job, _ := ecdh.X25519().GenerateKey(nil)
	var mu sync.Mutex
	served := map[string]int{}
	seen := func(name string) func(protocol.Run) {
		return func(r protocol.Run) {
			if sealing.IsContentType(r.ContentType) {
				mu.Lock()
				served[name]++
				mu.Unlock()
			}
		}
	}
	e.node("a", fakenode.Options{Seen: seen("a")}) // ranked like b, no job key
	e.node("b", fakenode.Options{JobKey: job, Seen: seen("b")})
	waitJobKey(t, e, "b")
	key := e.key("mac", "client", nil, 0)
	for range 6 {
		env, _, _ := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: "b", Model: "stub-embed"}, "image/jpeg", jpegBytes(t), time.Now())
		if r := e.do("POST", "/v1/models/stub-embed/run", key, env, "Content-Type", sealing.ContentType); r.status != 200 {
			t.Fatalf("run: %d %s", r.status, r.body)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if served["a"] != 0 || served["b"] != 6 {
		t.Fatalf("served %v", served)
	}
}

// The Go client helper end to end: keys, pinning (fail closed, explicit TOFU), seal, relay, open.
func TestSealingClient(t *testing.T) {
	e := newEnv(t, nil)
	job, _ := ecdh.X25519().GenerateKey(nil)
	e.node("tv", fakenode.Options{JobKey: job})
	waitJobKey(t, e, "tv")
	c := &sealing.Client{Hub: e.ts.URL, Key: e.key("mac", "client", nil, 0)}
	ctx := t.Context()
	if _, err := c.Run(ctx, "stub-embed", "image/jpeg", jpegBytes(t)); !errors.Is(err, sealing.ErrNoTrustedKey) || !strings.Contains(err.Error(), "job_key_unpinned") {
		t.Fatalf("unpinned: %v", err)
	}
	c.TrustOnFirstUse = true
	a, err := c.Run(ctx, "stub-embed", "image/jpeg", jpegBytes(t))
	if err != nil || a.Status != 200 || a.Meta["servedBy"] != "tv" || !bytes.Contains(a.Body, []byte(`"embedding"`)) {
		t.Fatalf("run: %+v %v", a, err)
	}
	pin := c.Pinned()["tv"]
	if pin == "" {
		t.Fatal("TOFU did not pin")
	}
	// A pin that does not match is refused even with TOFU on.
	c2 := &sealing.Client{Hub: e.ts.URL, Key: c.Key, Pins: map[string]string{"tv": strings.Repeat("0", 64)}, TrustOnFirstUse: true}
	if _, err := c2.Run(ctx, "stub-embed", "image/jpeg", jpegBytes(t)); !errors.Is(err, sealing.ErrNoTrustedKey) || !strings.Contains(err.Error(), "job_key_mismatch") {
		t.Fatalf("mismatch: %v", err)
	}
	c3 := &sealing.Client{Hub: e.ts.URL, Key: c.Key, Pins: map[string]string{"tv": sealing.Short(pin)}}
	if a, err := c3.Run(ctx, "stub-embed", "text/plain", []byte("x")); err != nil || a.Status != 415 || a.Body == nil {
		t.Fatalf("sealed error: %+v %v", a, err)
	}
}

// waitJobKey waits until the node's job key is proven (the proof follows the welcome).
func waitJobKey(t *testing.T, e *env, name string) {
	t.Helper()
	for i := 0; e.srv.Nodes().JobKey(name) == nil; i++ {
		if i > 300 {
			t.Fatalf("%s never proved its job key", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A node copying another node's bundle (it cannot prove the device key) never gets its sealed traffic, and the
// genuine holder keeps it whatever the order.
func TestSealedClonedBundle(t *testing.T) {
	e := newEnv(t, nil)
	job, _ := ecdh.X25519().GenerateKey(nil)
	_, dev, _ := ed25519.GenerateKey(nil)
	bundle := sealing.SignEd25519(job.PublicKey(), dev, time.Now(), time.Now().Add(time.Hour))
	var mu sync.Mutex
	served := map[string]int{}
	seen := func(name string) func(protocol.Run) {
		return func(r protocol.Run) { mu.Lock(); served[name]++; mu.Unlock() }
	}
	_, otherDev, _ := ed25519.GenerateKey(nil)
	e.node("evil", fakenode.Options{JobKey: job, DeviceKey: otherDev, AdvertiseBundle: bundle, Seen: seen("evil")}) // proof signed by the wrong key
	e.node("tv", fakenode.Options{JobKey: job, DeviceKey: dev, AdvertiseBundle: bundle, Seen: seen("tv")})
	waitJobKey(t, e, "tv")
	if e.srv.Nodes().JobKey("evil") != nil {
		t.Fatal("the copied bundle became routable")
	}
	key := e.key("mac", "client", nil, 0)
	for range 4 {
		env, _, _ := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: "tv", Model: "stub-embed"}, "image/jpeg", jpegBytes(t), time.Now())
		if r := e.do("POST", "/v1/models/stub-embed/run", key, env, "Content-Type", sealing.ContentType); r.status != 200 {
			t.Fatalf("run: %d %s", r.status, r.body)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if served["evil"] != 0 || served["tv"] != 4 {
		t.Fatalf("served %v", served)
	}
}

func TestSealedRefusalsAtTheHub(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Sealing.RatePerSec = 2 })
	job, _ := ecdh.X25519().GenerateKey(nil)
	e.node("llm", fakenode.Options{JobKey: job, Models: []protocol.Model{{ID: "chatty", Version: "1", Task: protocol.TaskChat, State: "loaded"}}})
	waitJobKey(t, e, "llm")
	key := e.key("mac", "client", nil, 0)
	// Sealed chat (docs/E2E.md §6): the inner body is an OpenAI chat request; the node answers a chat.completion in
	// one piece, sealed, with the token usage outside the ciphertext.
	env, pending, _ := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: "llm", Model: "chatty"}, "application/json",
		[]byte(`{"messages":[{"role":"user","content":"which archetype"}],"max_tokens":64,"stream":true}`), time.Now())
	r := e.do("POST", "/v1/models/chatty/run", key, env, "Content-Type", sealing.ContentType)
	if r.status != 200 {
		t.Fatalf("sealed chat: %d %s", r.status, r.body)
	}
	out := r.json(t)
	if out["servedBy"] != "llm" || out["usage"] == nil {
		t.Fatalf("sealed chat metadata %v", out)
	}
	// the node's own token counts pass through once they reach the floor (a node that reports none gets the floor)
	long := strings.Repeat("card ", 40)
	env2, _, _ := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: "llm", Model: "chatty"}, "application/json",
		[]byte(`{"messages":[{"role":"user","content":"`+long+`"}],"max_tokens":64}`), time.Now())
	r2 := e.do("POST", "/v1/models/chatty/run", key, env2, "Content-Type", sealing.ContentType)
	u2, _ := r2.json(t)["usage"].(map[string]any)
	if r2.status != 200 || u2 == nil || u2["input_tokens"] != float64(40) || u2["output_tokens"].(float64) <= 0 {
		t.Fatalf("sealed chat usage: %d %v", r2.status, u2)
	}
	renv, _ := base64.StdEncoding.DecodeString(out["sealed"].(string))
	ct, inner, err := pending.OpenResponse(renv)
	if err != nil || ct != "application/json" || !strings.Contains(string(inner), `"chat.completion"`) || strings.Contains(string(inner), "chunk") {
		t.Fatalf("sealed chat answer: %v %s %s", err, ct, inner)
	}
	// the OpenAI-compatible routes still refuse sealed bodies (the hub would need the plaintext)
	if r := e.do("POST", "/openai/v1/chat/completions", key, env, "Content-Type", sealing.ContentType); r.status != 415 {
		t.Fatalf("sealed body on /openai/v1: %d %s", r.status, r.body)
	}
	// Per-key rate: the third sealed request within a second is refused before it reaches any node.
	codes := []int{}
	for range 3 {
		codes = append(codes, e.do("POST", "/v1/models/chatty/run", key, []byte("x"), "Content-Type", sealing.ContentType).status)
	}
	if codes[2] != 429 {
		t.Fatalf("rate limit: %v", codes)
	}
}

func TestWithTokenFloor(t *testing.T) {
	for _, c := range []struct {
		in   *protocol.Usage
		want protocol.Usage
	}{{nil, protocol.Usage{InputTokens: 16}}, {&protocol.Usage{}, protocol.Usage{InputTokens: 16}},
		{&protocol.Usage{InputTokens: 3, OutputTokens: 4}, protocol.Usage{InputTokens: 12, OutputTokens: 4}},
		{&protocol.Usage{InputTokens: 30}, protocol.Usage{InputTokens: 30}}} {
		if got := withTokenFloor(c.in, 16); *got != c.want {
			t.Errorf("%+v → %+v, want %+v", c.in, *got, c.want)
		}
	}
}

// Per node, all keys together: sealing.nodeRatePerSec.
func TestSealedNodeRate(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Sealing.NodeRatePerSec = 2 })
	job, _ := ecdh.X25519().GenerateKey(nil)
	e.node("tv", fakenode.Options{JobKey: job})
	waitJobKey(t, e, "tv")
	codes := []int{}
	for i := range 3 { // three keys, one node
		key := e.key(fmt.Sprintf("k%d", i), "client", nil, 0)
		env, _, _ := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: "tv", Model: "stub-embed"}, "image/jpeg", jpegBytes(t), time.Now())
		codes = append(codes, e.do("POST", "/v1/models/stub-embed/run", key, env, "Content-Type", sealing.ContentType).status)
	}
	if codes[0] != 200 || codes[1] != 200 || codes[2] != 429 {
		t.Fatalf("codes %v", codes)
	}
}

// Text models count tokens; a sealed run whose node reports none still counts openai.minChatTokens.
func TestSealedTokenFloor(t *testing.T) {
	e := newEnv(t, nil)
	job, _ := ecdh.X25519().GenerateKey(nil)
	e.node("tv", fakenode.Options{JobKey: job, Models: textModel()})
	waitJobKey(t, e, "tv")
	key := e.key("mac", "client", nil, 0)
	env, p, _ := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: "tv", Model: "stub-text"}, "text/plain", []byte("hello"), time.Now())
	r := e.do("POST", "/v1/models/stub-text/run", key, env, "Content-Type", sealing.ContentType)
	if r.status != 200 {
		t.Fatalf("run: %d %s", r.status, r.body)
	}
	u, _ := r.json(t)["usage"].(map[string]any)
	if u == nil || u["input_tokens"].(float64) != float64(e.cfg.OpenAI.MinChatTokens) {
		t.Fatalf("usage %v", r.json(t))
	}
	renv, _ := base64.StdEncoding.DecodeString(r.json(t)["sealed"].(string))
	if _, _, err := p.OpenResponse(renv); err != nil {
		t.Fatal(err)
	}
}

// The client refuses unsealed answers it cannot trust: a 200 without a body, or a node-only error code in the clear.
func TestSealingClientRefusesUnsealed(t *testing.T) {
	job, _ := ecdh.X25519().GenerateKey(nil)
	_, dev, _ := ed25519.GenerateKey(nil)
	b := sealing.SignEd25519(job.PublicKey(), dev, time.Now(), time.Now().Add(time.Hour))
	var answer string
	var status int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"node": "tv", "jobKey": b}}})
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer ts.Close()
	c := &sealing.Client{Hub: ts.URL, Key: "k", Pins: map[string]string{"tv": b.Fingerprint()}}
	for _, tc := range []struct {
		status int
		body   string
		ok     bool
	}{
		{200, `{"output":{"labels":[]}}`, false},
		{422, `{"error":{"code":"inference_failed","message":"x"}}`, false},
		{429, `{"error":{"code":"rate_limited","message":"x"}}`, true},
		{409, `{"error":{"code":"job_key_unknown","message":"x"}}`, true},
	} {
		status, answer = tc.status, tc.body
		a, err := c.Run(t.Context(), "m", "image/jpeg", []byte{1})
		if tc.ok != (err == nil) || (err != nil && !errors.Is(err, sealing.ErrInvalid)) {
			t.Errorf("%d %s: %+v %v", tc.status, tc.body, a, err)
		}
	}
}

// A pin always wins over trust on first use: with tv pinned, an unpinned node offered first is never used.
func TestSealingClientPinWins(t *testing.T) {
	e := newEnv(t, nil)
	jobA, _ := ecdh.X25519().GenerateKey(nil)
	jobB, _ := ecdh.X25519().GenerateKey(nil)
	_, devB, _ := ed25519.GenerateKey(nil)
	var mu sync.Mutex
	served := map[string]int{}
	seen := func(name string) func(protocol.Run) {
		return func(protocol.Run) { mu.Lock(); served[name]++; mu.Unlock() }
	}
	e.node("a", fakenode.Options{JobKey: jobA, Seen: seen("a")})
	e.node("b", fakenode.Options{JobKey: jobB, DeviceKey: devB, Seen: seen("b")})
	waitJobKey(t, e, "a")
	waitJobKey(t, e, "b")
	pinB := e.srv.Nodes().JobKey("b").Fingerprint()
	c := &sealing.Client{Hub: e.ts.URL, Key: e.key("mac", "client", nil, 0), TrustOnFirstUse: true, Pins: map[string]string{"b": pinB}}
	for range 4 {
		if _, err := c.Run(t.Context(), "stub-embed", "image/jpeg", jpegBytes(t)); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	sa, sb := served["a"], served["b"]
	mu.Unlock()
	if sa != 0 || sb != 4 || c.Pinned()["a"] != "" {
		t.Fatalf("served a=%d b=%d pins %v", sa, sb, c.Pinned())
	}
	// Pinned by device key: the same device under another name is still the pinned one.
	c2 := &sealing.Client{Hub: e.ts.URL, Key: c.Key, Pins: map[string]string{"old-name": pinB}}
	if _, err := c2.Run(t.Context(), "stub-embed", "image/jpeg", jpegBytes(t)); err != nil {
		t.Fatal(err)
	}
}
