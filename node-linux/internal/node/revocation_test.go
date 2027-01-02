// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/runtime"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// revList builds a list signed by priv (nil: unsigned).
func revList(t *testing.T, priv ed25519.PrivateKey, serial int64, issued, notAfter time.Time, pkgs []map[string]any, recipes []map[string]any) json.RawMessage {
	t.Helper()
	doc := map[string]any{"type": "revocations", "schema": 1, "serial": serial,
		"issuedAt": issued.UTC().Format(trust.TimeLayout), "notAfter": notAfter.UTC().Format(trust.TimeLayout)}
	if pkgs != nil {
		a := []any{}
		for _, p := range pkgs {
			a = append(a, p)
		}
		doc["packages"] = a
	}
	if recipes != nil {
		a := []any{}
		for _, r := range recipes {
			a = append(a, r)
		}
		doc["recipes"] = a
	}
	if priv != nil {
		c, err := trust.SignedBytes(doc)
		if err != nil {
			t.Fatal(err)
		}
		doc["signature"] = map[string]any{"keyId": pubKey(priv).KeyID, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c))}
	}
	b, _ := json.Marshal(doc)
	return b
}

func revFrame(list json.RawMessage) []byte {
	b, _ := json.Marshal(map[string]any{"type": "revocations", "list": list})
	return b
}

type revEnv struct {
	p     config.Paths
	creds *config.Credentials
	log   *slog.Logger
	a, c  ed25519.PrivateKey
	n     *Node
}

func newRevEnv(t *testing.T) *revEnv {
	t.Helper()
	a, c := seedKey(1), seedKey(200)
	dir := t.TempDir()
	e := &revEnv{p: config.Paths{Config: filepath.Join(dir, "c"), Data: filepath.Join(dir, "d"), State: filepath.Join(dir, "s")},
		creds: &config.Credentials{Publishers: []trust.Key{pubKey(a)}, PairedAt: "2026-11-01T00:00:00Z", Token: "sk-node"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)), a: a, c: c}
	writePackage(t, e.p.Models(), "pkg-a", testPackage(t, "pkg-a", a))
	writePackage(t, e.p.Models(), "pkg-b", testPackage(t, "pkg-b", a))
	e.n = e.start(t)
	return e
}

func (e *revEnv) start(t *testing.T) *Node {
	t.Helper()
	n, err := New(e.p, config.Defaults(), e.creds, e.log, "test")
	if err != nil {
		t.Fatal(err)
	}
	n.LoadInstalled()
	markLoaded(n)
	n.serving.Store(true)
	return n
}

func run(n *Node, model string, other bool) (int, string) {
	st, body, _ := n.Run(hub.WithOtherOwner(context.Background(), &other), model, "image/jpeg", []byte{1})
	return st, string(body)
}

// A list signed by a trusted key unloads and quarantines what it names at once (reason "revoked by list serial N"),
// drops it from the hub's model list, marks the applied recipe it names revoked and drops its tweaks. A restart
// keeps it in quarantine and the list in force.
func TestRevocationListQuarantines(t *testing.T) {
	e := newRevEnv(t)
	n := e.n
	if got := modelIDs(n); got != "pkg-a,pkg-b" {
		t.Fatalf("models before = %s", got)
	}
	n.saveRecipeState(recipeState{ID: "r", Version: 2, Status: "applied", SignedBy: pubKey(e.a).KeyID, At: time.Now(),
		Models: map[string]runtime.LoadOptions{"pkg-b": {Threads: 2}}})
	now := time.Now()
	list := revList(t, e.a, 3, now.Add(-time.Minute), now.Add(7*24*time.Hour), []map[string]any{{"id": "pkg-a", "version": "1.0"}},
		[]map[string]any{{"id": "r", "version": "*"}})
	n.Frame(hub.TypeRevocations, revFrame(list), nil)

	if got := modelIDs(n); got != "pkg-b" {
		t.Errorf("models after = %s", got)
	}
	if st, _ := run(n, "pkg-a", false); st != 404 {
		t.Errorf("job for the revoked model = %d", st)
	}
	if _, err := os.Stat(filepath.Join(e.p.Models(), "pkg-a")); !os.IsNotExist(err) {
		t.Errorf("pkg-a still installed: %v", err)
	}
	q := n.Status().Quarantined
	if len(q) != 1 || q[0].ID != "pkg-a" || q[0].Reason != "revoked by list serial 3" {
		t.Fatalf("quarantine = %+v", q)
	}
	if rs := n.readRecipeState(); rs.Status != "revoked" || rs.Models != nil || rs.Notes != "revoked by list serial 3" {
		t.Errorf("recipe = %+v", rs)
	}
	st := n.Status().Revocations
	if st == nil || st.Serial != 3 || st.OtherOwners != "serving" || !st.HubPublishes {
		t.Errorf("status = %+v", st)
	}

	// restart: still revoked, and a copy put back on disk by hand is quarantined before it loads
	writePackage(t, e.p.Models(), "pkg-a", testPackage(t, "pkg-a", e.a))
	n2 := e.start(t)
	if got := modelIDs(n2); got != "pkg-b" {
		t.Errorf("models after restart = %s", got)
	}
	if q := n2.Status().Quarantined; len(q) != 2 {
		t.Errorf("quarantine after restart = %+v", q)
	}
	if st := n2.Status().Revocations; st.Serial != 3 {
		t.Errorf("status after restart = %+v", st)
	}
}

// The serial never goes back; a different list under the same serial, an expired list, one from the future, one
// unsigned or signed by a key the node does not trust are refused; the same list again only confirms it.
func TestRevocationSerialNeverGoesBack(t *testing.T) {
	e := newRevEnv(t)
	n := e.n
	now := time.Now()
	week := now.Add(7 * 24 * time.Hour)
	if _, err := n.acceptRevocations(revList(t, e.a, 5, now.Add(-time.Hour), week, nil, nil), now); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		raw  json.RawMessage
		want error
	}{
		"lower":     {revList(t, e.a, 4, now, week, []map[string]any{{"id": "pkg-a", "version": "*"}}, nil), trust.ErrRevStale},
		"same":      {revList(t, e.a, 5, now, week, []map[string]any{{"id": "pkg-a", "version": "*"}}, nil), trust.ErrRevStale},
		"expired":   {revList(t, e.a, 6, now.Add(-48*time.Hour), now.Add(-time.Hour), nil, nil), trust.ErrRevExpired},
		"future":    {revList(t, e.a, 6, now.Add(time.Hour), week, nil, nil), trust.ErrRevNotYet},
		"unsigned":  {revList(t, nil, 6, now, week, nil, nil), trust.ErrRevUntrusted},
		"untrusted": {revList(t, e.c, 6, now, week, nil, nil), trust.ErrRevUntrusted},
	} {
		if _, err := n.acceptRevocations(c.raw, now); !errors.Is(err, c.want) {
			t.Errorf("%s: want %v, got %v", name, c.want, err)
		}
	}
	if n.rev.file.Serial != 5 || len(n.slots) != 2 {
		t.Fatalf("serial %d, slots %d", n.rev.file.Serial, len(n.slots))
	}
	n.rev.file.CheckedAt = now.Add(-time.Hour)
	later := now.Add(time.Minute)
	if changed, err := n.acceptRevocations(revList(t, e.a, 5, now.Add(-time.Hour), week, nil, nil), later); err != nil || changed || !n.rev.file.CheckedAt.Equal(later) {
		t.Fatalf("confirm: %v %v %v", changed, err, n.rev.file.CheckedAt)
	}
	// a restart does not lower it either
	n2 := e.start(t)
	if _, err := n2.acceptRevocations(revList(t, e.a, 4, now, week, nil, nil), now); !errors.Is(err, trust.ErrRevStale) {
		t.Fatalf("after restart: %v", err)
	}
	// a new pairing starts over (another hub has its own serials)
	e.creds.PairedAt = "2026-12-01T00:00:00Z"
	n3 := e.start(t)
	if _, err := n3.acceptRevocations(revList(t, e.a, 1, now, week, nil, nil), now); err != nil {
		t.Fatalf("new pairing: %v", err)
	}
}

// Before the hub ever publishes a list nothing changes. Once it does (welcome "revocations", or a list), a missing,
// expired, unconfirmed (older than the max age) or no-longer-trusted list stops jobs for other owners, and only
// those; status says why.
func TestRevocationMaxAgeStopsOtherOwnersOnly(t *testing.T) {
	e := newRevEnv(t)
	n := e.n
	if st, b := run(n, "pkg-a", true); st == 503 { // past every check (the stand-in runtime then refuses the body)
		t.Fatalf("no rule before any list: %d %s", st, b)
	}
	if s := n.Status().Revocations; s.OtherOwners != "" {
		t.Fatalf("status before = %+v", s)
	}
	n.Welcomed(hub.Welcome{Revocations: true})
	blocked := func(want bool, why string) {
		t.Helper()
		st, b := run(n, "pkg-a", true)
		if (st == 503 && strings.Contains(b, "jobs of other owners are refused")) != want {
			t.Fatalf("%s: other owner %d %s", why, st, b)
		}
		if st, b := run(n, "pkg-a", false); st == 503 {
			t.Fatalf("%s: own job refused: %s", why, b)
		}
		if s := n.Status().Revocations; (s.OtherOwners == "refused") != want || (want && s.Reason == "") {
			t.Fatalf("%s: status %+v", why, s)
		}
	}
	blocked(true, "hub publishes, no list yet")
	now := time.Now()
	if err := n.Keys.Replace([]trust.Key{pubKey(e.a), pubKey(e.c)}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.acceptRevocations(revList(t, e.c, 1, now.Add(-time.Hour), now.Add(48*time.Hour), nil, nil), now); err != nil {
		t.Fatal(err)
	}
	blocked(false, "fresh list")
	n.rev.file.CheckedAt = now.Add(-25 * time.Hour)
	blocked(true, "not confirmed for 25 h")
	n.Settings.RevocationMaxAgeHours = 48
	blocked(false, "max age 48 h")
	n.rev.list.NotAfter = now.Add(-time.Second)
	blocked(true, "expired")
	n.rev.list.NotAfter = now.Add(time.Hour)
	if err := n.Keys.Replace([]trust.Key{pubKey(e.a)}); err != nil { // the list's signer is no longer trusted
		t.Fatal(err)
	}
	blocked(true, "signer removed")
	if err := n.Keys.Replace([]trust.Key{pubKey(e.a), pubKey(e.c)}); err != nil {
		t.Fatal(err)
	}
	blocked(false, "signer back")
	// a confirmation in the future (clock moved back, edited file) does not count
	n.rev.file.CheckedAt = now.Add(time.Hour)
	blocked(true, "confirmed in the future")
	// a run frame without "otherOwner" counts as another owner's while the rule refuses them
	if st, b, _ := n.Run(context.Background(), "pkg-a", "image/jpeg", []byte{1}); st != 503 || !strings.Contains(string(b), "other owners") {
		t.Fatalf("missing otherOwner: %d %s", st, b)
	}
}

// A list whose serial jumps more than RevMaxStep above the held one is refused; a node without a list takes any.
func TestRevocationSerialStepIsCapped(t *testing.T) {
	e := newRevEnv(t)
	now := time.Now()
	week := now.Add(7 * 24 * time.Hour)
	if _, err := e.n.acceptRevocations(revList(t, e.a, 5000, now, week, nil, nil), now); err != nil {
		t.Fatalf("first list, any serial: %v", err)
	}
	for _, s := range []int64{1 << 53, 6001} {
		if _, err := e.n.acceptRevocations(revList(t, e.a, s, now, week, nil, nil), now); !errors.Is(err, trust.ErrRevInvalid) {
			t.Fatalf("serial %d: %v", s, err)
		}
	}
	if _, err := e.n.acceptRevocations(revList(t, e.a, 6000, now, week, nil, nil), now); err != nil {
		t.Fatalf("6000: %v", err)
	}
}

// The node asks GET /v1/revocations itself (after a welcome and every few minutes) with its node token.
func TestFetchRevocations(t *testing.T) {
	e := newRevEnv(t)
	now := time.Now()
	list := revList(t, e.a, 7, now.Add(-time.Minute), now.Add(24*time.Hour), []map[string]any{{"id": "pkg-b", "version": "*"}}, nil)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/revocations" || r.Header.Get("Authorization") != "Bearer sk-node" {
			http.Error(w, "no", 403)
			return
		}
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"published": true, "list": list})
	}))
	defer srv.Close()
	e.creds.WSURL = "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/nodes/connect"
	if err := e.n.fetchRevocations(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || e.n.rev.file.Serial != 7 || modelIDs(e.n) != "pkg-a" {
		t.Fatalf("calls %d serial %d models %s", calls.Load(), e.n.rev.file.Serial, modelIDs(e.n))
	}
	if q := e.n.Status().Quarantined; len(q) != 1 || q[0].ID != "pkg-b" {
		t.Fatalf("quarantine %+v", q)
	}
	// the loop fetches after a welcome
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		e.n.revocationLoop(ctx, e.n.welcomed)
	}()
	defer func() { cancel(); <-ended }() // it may still write the list it fetched
	e.n.Welcomed(hub.Welcome{})
	for i := 0; i < 200 && calls.Load() < 2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() < 2 {
		t.Fatal("no fetch after the welcome")
	}
	if _, err := os.Stat(filepath.Join(e.p.Models(), "pkg-b")); !os.IsNotExist(err) {
		t.Fatal("pkg-b still installed")
	}
}

func signedRecipeDoc(t *testing.T, priv ed25519.PrivateKey, id string, version int) json.RawMessage {
	t.Helper()
	doc := map[string]any{"schema": 1, "id": id, "version": version, "title": "t", "node": map[string]any{"adapter": "linux"},
		"models": []any{map[string]any{"id": "pkg-a", "version": "1.0"}}}
	c, err := trust.SignedBytes(doc)
	if err != nil {
		t.Fatal(err)
	}
	doc["signature"] = map[string]any{"keyId": pubKey(priv).KeyID, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c))}
	b, _ := json.Marshal(doc)
	return b
}

// A recipe the list names is never chosen (status "revoked" to the hub), and one that was waiting when the list
// arrived is stopped right before it would apply.
func TestRevokedRecipeNotApplied(t *testing.T) {
	e := newRevEnv(t)
	n := e.n
	on := true
	n.Settings.AutoApplyRecipes = &on
	n.serving.Store(false) // recipes wait for an idle machine
	now := time.Now()
	if _, err := n.acceptRevocations(revList(t, e.a, 1, now.Add(-time.Minute), now.Add(time.Hour), nil, []map[string]any{{"id": "r", "version": 1}, {"id": "w", "version": "*"}}), now); err != nil {
		t.Fatal(err)
	}
	var sent []hub.RecipeStatus
	send := func(v any) error {
		if s, ok := v.(hub.RecipeStatus); ok {
			sent = append(sent, s)
		}
		return nil
	}
	frame, _ := json.Marshal(map[string]any{"type": "recipes", "recipes": []json.RawMessage{signedRecipeDoc(t, e.a, "r", 1)}})
	n.onRecipes(frame, send)
	if n.pendingRc != nil || len(sent) != 1 || sent[0].Status != "revoked" || sent[0].Recipe != "r" {
		t.Fatalf("pending %v, sent %+v", n.pendingRc != nil, sent)
	}
	// waiting before the list named it: stopped in applyPendingRecipe
	n.mu.Lock()
	n.pendingRc, n.recipeSend = signedRecipeDoc(t, e.a, "w", 3), send
	n.mu.Unlock()
	n.applyPendingRecipe()
	if len(sent) != 2 || sent[1].Status != "revoked" || sent[1].Recipe != "w" {
		t.Fatalf("sent %+v", sent)
	}
	if rs := n.readRecipeState(); rs.ID != "w" || rs.Status != "revoked" {
		t.Fatalf("state %+v", rs)
	}
}

// A revoked chat model's llama-server is stopped and stays off when the node serves again.
func TestRevokedChatModelStopsLlamaServer(t *testing.T) {
	e := newRevEnv(t)
	set := config.Defaults()
	set.LLM = []llm.Config{{ID: "qwen-chat", URL: "http://127.0.0.1:1"}}
	n, err := New(e.p, set, e.creds, e.log, "test")
	if err != nil {
		t.Fatal(err)
	}
	n.SetDecision(guest.Decision{Serving: true})
	if !n.llms[0].Active() {
		t.Fatal("not active while serving")
	}
	now := time.Now()
	if _, err := n.acceptRevocations(revList(t, e.a, 1, now.Add(-time.Minute), now.Add(time.Hour), []map[string]any{{"id": "qwen-chat", "version": "*"}}, nil), now); err != nil {
		t.Fatal(err)
	}
	n.enforceRevocations()
	if n.llms[0].Active() {
		t.Fatal("llama-server still active")
	}
	n.SetDecision(guest.Decision{Serving: false})
	n.SetDecision(guest.Decision{Serving: true})
	if n.llms[0].Active() {
		t.Fatal("re-activated after a pause")
	}
	if a := n.Chat(context.Background(), "qwen-chat", []byte(`{}`), nil); a.Status != 503 {
		t.Fatalf("chat: %d", a.Status)
	}
}
