// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// chatPkgFiles is a signed chat package: manifest.json + model.gguf.
func chatPkgFiles(t *testing.T, priv ed25519.PrivateKey, id, version string) map[string][]byte {
	t.Helper()
	model := []byte("gguf weights of " + id)
	sum := sha256.Sum256(model)
	m := map[string]any{"schema": 1, "id": id, "version": version, "task": protocol.TaskChat, "file": "model.gguf",
		"sha256": hex.EncodeToString(sum[:]), "runtime": "llama.cpp", "accelerators": []any{"cpu"}, "memoryMB": 900}
	doc, _ := signing.Normalize(m)
	_, _ = signing.Sign(doc.(map[string]any), priv)
	b, _ := json.Marshal(doc)
	return map[string][]byte{"manifest.json": b, "model.gguf": model}
}

func manifestSum(files map[string][]byte) string {
	sum := sha256.Sum256(files["manifest.json"])
	return hex.EncodeToString(sum[:])
}

// Another owner's job never reaches a chat model without positive evidence that it is a signed package: the node
// reports the SHA-256 of the signed manifest it loaded and it equals the manifest of id@version in the hub's
// package store. A local GGUF model, an older node without the digest, or a wrong digest under a package's name
// stays with its owner, who keeps using it; other owners do not see it in the node list either. Models of other
// tasks are unchanged.
func TestChatModelsSharedOnlyWhenSigned(t *testing.T) {
	for _, mode := range []string{"listings", "credits"} {
		t.Run(mode, func(t *testing.T) {
			priv, trust := publisher(t)
			var e *env
			if mode == "credits" {
				e, _ = marketCreditsEnv(t, trust)
				e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"stub-embed":1,"llm":1,"llm-local":1,"llm-old":1,"llm-spoof":1}}`)
			} else {
				e = newMarketEnv(t, trust)
			}
			bob, carol := e.owner("bob"), e.owner("carol")
			pkgs := map[string]map[string][]byte{}
			for _, id := range []string{"llm", "llm-local", "llm-old", "llm-spoof"} {
				pkgs[id] = chatPkgFiles(t, priv, id, "1")
			}
			signed := fakenode.ChatModel("llm")
			signed.ManifestSHA256 = manifestSum(pkgs["llm"])
			local := fakenode.ChatModel("llm-local")
			local.Local, local.ManifestSHA256 = true, manifestSum(pkgs["llm-local"])
			spoof := fakenode.ChatModel("llm-spoof")
			spoof.ManifestSHA256 = manifestSum(pkgs["llm"]) // another package's manifest
			e.chatNode(carol, "carol.gpu", fakenode.Options{Models: []protocol.Model{signed, local, fakenode.ChatModel("llm-old"), spoof,
				fakenode.DefaultModels()[0]}, Features: streaming})
			for _, m := range []string{"llm", "llm-local", "llm-old", "llm-spoof", "stub-embed"} {
				e.list("carol.gpu", m, 1000, store.VisibilityMarket)
			}
			if mode == "credits" {
				e.grant(bob, "5")
			} else {
				_ = e.st.Grant(bob, credits.Unit, "g", "")
			}
			offered := func(owner int64, id string) string {
				t.Helper()
				p := &auth.Principal{Name: "k", Kind: store.KindClient, Owner: owner, Reach: store.ReachMarket}
				os, _ := e.srv.offers(buyer{p: p, pref: store.RoutingBalanced}, id, e.srv.nodes.Candidates(id))
				var names []string
				for _, o := range os {
					names = append(names, o.node)
				}
				return strings.Join(names, ",")
			}
			bobKey := e.ownerKey("bob-app", "client", bob)
			listed := func() string {
				t.Helper()
				var l struct {
					Nodes []struct{ Models []string }
				}
				_ = json.Unmarshal(e.do("GET", "/v1/nodes", bobKey, nil).body, &l)
				var ids []string
				for _, n := range l.Nodes {
					ids = append(ids, n.Models...)
				}
				return strings.Join(ids, ",")
			}
			if got := offered(bob, "llm"); got != "" {
				t.Fatalf("chat model without a stored package offered to another owner: %q", got)
			}
			if got := listed(); got != "stub-embed" {
				t.Fatalf("bob's node list: %q", got)
			}
			if got := offered(bob, "stub-embed"); got != "carol.gpu" {
				t.Fatalf("other tasks: %q", got)
			}
			for _, id := range []string{"llm", "llm-local", "llm-old", "llm-spoof"} {
				if got := offered(carol, id); got != "carol.gpu" {
					t.Fatalf("own %s: %q", id, got)
				}
			}
			for _, id := range []string{"llm", "llm-local", "llm-old", "llm-spoof"} {
				if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgs[id]), "Content-Type", "application/x-tar"); r.status != 201 {
					t.Fatalf("upload %s: %d %s", id, r.status, r.body)
				}
			}
			if got := offered(bob, "llm"); got != "carol.gpu" {
				t.Fatalf("signed chat model not offered: %q", got)
			}
			for _, id := range []string{"llm-local", "llm-old", "llm-spoof"} {
				if got := offered(bob, id); got != "" {
					t.Fatalf("%s offered to another owner: %q", id, got)
				}
			}
			if got := listed(); got != "llm,stub-embed" {
				t.Fatalf("bob's node list after upload: %q", got)
			}
			if mode == "listings" { // end to end: the chat endpoint
				body := []byte(`{"model":"llm-old","messages":[{"role":"user","content":"hi"}]}`)
				if r := e.do("POST", "/openai/v1/chat/completions", bobKey, body); r.status != 404 {
					t.Fatalf("unsigned chat model for another owner: %d %s", r.status, r.body)
				}
				carolKey := e.ownerKey("carol-app", "client", carol)
				if r := e.do("POST", "/openai/v1/chat/completions", carolKey, body); r.status != 200 {
					t.Fatalf("own chat model: %d %s", r.status, r.body)
				}
			}
		})
	}
}

func TestShareable(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	files := chatPkgFiles(t, priv, "x", "1")
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	sum := manifestSum(files)
	s := e.srv
	for _, c := range []struct {
		mo   protocol.Model
		want bool
	}{
		{protocol.Model{ID: "x", Version: "1", Task: "image-embedding"}, true},
		{protocol.Model{ID: "x", Version: "1", Task: protocol.TaskChat, ManifestSHA256: sum}, true},
		{protocol.Model{ID: "x", Version: "1", Task: protocol.TaskChat}, false},
		{protocol.Model{ID: "x", Version: "2", Task: protocol.TaskChat, ManifestSHA256: sum}, false},
		{protocol.Model{ID: "x", Version: "1", Task: protocol.TaskChat, ManifestSHA256: strings.Repeat("0", 64)}, false},
		{protocol.Model{ID: "x", Version: "1", Task: protocol.TaskChat, ManifestSHA256: sum, Local: true}, false},
	} {
		if got := s.shareable(c.mo); got != c.want {
			t.Errorf("%+v: %v", c.mo, got)
		}
	}
	// the lookup is cached; a delete clears the cache
	if r := e.do("DELETE", "/v1/admin/packages/x/1", adminKey, nil); r.status != 200 {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	if s.shareable(protocol.Model{ID: "x", Version: "1", Task: protocol.TaskChat, ManifestSHA256: sum}) {
		t.Error("deleted package still shareable")
	}
}

// A lookup that raced with a package upload or delete is not cached.
func TestStoreManifestGeneration(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	s := e.srv
	s.mcache.mu.Lock()
	gen := s.mcache.manifestGen
	s.mcache.mu.Unlock()
	if sum, _ := s.storeManifest("x", "1"); sum != "" {
		t.Fatal(sum)
	}
	files := chatPkgFiles(t, priv, "x", "1")
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	s.mcache.mu.Lock()
	if s.mcache.manifestGen == gen {
		t.Error("upload did not bump the generation")
	}
	s.mcache.mu.Unlock()
	if sum, _ := s.storeManifest("x", "1"); sum != manifestSum(files) {
		t.Fatalf("after upload: %q", sum)
	}
	// the race: an invalidation (upload or delete) lands while a lookup reads the store; its result is not cached
	afterManifestRead = s.invalidateMarketCache
	_, _ = s.storeManifest("y", "1")
	afterManifestRead = nil
	s.mcache.mu.Lock()
	_, cached := s.mcache.manifests["y@1"]
	s.mcache.mu.Unlock()
	if cached {
		t.Fatal("a lookup that raced with an invalidation was cached")
	}
	_, _ = s.storeManifest("y", "1")
	s.mcache.mu.Lock()
	_, cached = s.mcache.manifests["y@1"]
	s.mcache.mu.Unlock()
	if !cached {
		t.Fatal("a quiet lookup was not cached")
	}
}

// A store read error is neither shared nor cached; "not found" is cached.
func TestStoreManifestReadError(t *testing.T) {
	e := newEnv(t, nil)
	s := e.srv
	dir := filepath.Join(s.pkgs.Dir(), "z", "1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".index.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sum, _ := s.storeManifest("z", "1"); sum != "" {
		t.Fatal(sum)
	}
	_, _ = s.storeManifest("none", "1")
	s.mcache.mu.Lock()
	_, cachedErr := s.mcache.manifests["z@1"]
	_, cachedMissing := s.mcache.manifests["none@1"]
	s.mcache.mu.Unlock()
	if cachedErr || !cachedMissing {
		t.Fatalf("read error cached %v, not found cached %v", cachedErr, cachedMissing)
	}
}

// A phone runs another owner's chat only sealed and says so in its hello. An unsealed chat of a group's member then goes to the
// computer with the same model, and without one it is refused with the reason. The owner and sealed requests still get the phone.
func TestUnsealedChatsPassOverAPhone(t *testing.T) {
	priv, trust := publisher(t)
	e := newMarketEnv(t, trust)
	files := chatPkgFiles(t, priv, "talk", "1")
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	talk := fakenode.ChatModel("talk")
	talk.ManifestSHA256 = manifestSum(files)
	bob, carol, dan := e.owner("bob"), e.owner("carol"), e.owner("dan")
	_ = e.st.Grant(bob, credits.Unit, "g", "")
	phone := atomic.Int64{}
	job, _ := e.sealedNode(carol, "carol.phone", fakenode.Options{Models: []protocol.Model{talk}, Features: []string{protocol.FeatureSealedOthers},
		Seen: func(protocol.Run) { phone.Add(1) }})
	e.list("carol.phone", "talk", 1000, store.VisibilityMarket) // the cheaper one
	bobKey, carolKey := e.ownerKey("bob-app", "client", bob), e.ownerKey("carol-app", "client", carol)
	ask := func(key string) resp {
		return e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"talk","messages":[{"role":"user","content":"hi"}]}`))
	}
	if r := ask(bobKey); r.status != 412 || errCode(t, r) != "sealing_required" || phone.Load() != 0 {
		t.Errorf("only the phone: %d %s", r.status, r.body)
	}
	if r := ask(carolKey); r.status != 200 || phone.Load() != 1 {
		t.Errorf("its owner: %d %s", r.status, r.body)
	}
	if r, _ := e.sealedRunTo(bobKey, "talk", "carol.phone", job, 100); phone.Load() != 2 { // no chat in it: the phone refuses what it opened
		t.Errorf("sealed: %d %s", r.status, r.body)
	}
	e.chatNode(dan, "dan.pc", fakenode.Options{Models: []protocol.Model{talk}})
	e.list("dan.pc", "talk", 2000, store.VisibilityMarket)
	eventually(t, "the computer has the model too", func() bool { return len(e.srv.nodes.Candidates("talk")) == 2 })
	for range 5 {
		if r := ask(bobKey); r.status != 200 {
			t.Errorf("phone and computer: %d %s", r.status, r.body)
		}
	}
	if phone.Load() != 2 {
		t.Errorf("the phone got %d requests, want 2", phone.Load())
	}
}

// The same on a hub with credits, for a phone that is shared in a group.
func TestUnsealedChatsPassOverAPhoneInAGroup(t *testing.T) {
	priv, trust := publisher(t)
	f := newFriends(t, trust)
	files := chatPkgFiles(t, priv, "talk", "1")
	if r := f.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	talk := fakenode.ChatModel("talk")
	talk.ManifestSHA256 = manifestSum(files)
	phone := f.device(f.bob, "bob.phone", true, fakenode.Options{Models: []protocol.Model{talk}, Features: []string{protocol.FeatureSealedOthers}})
	f.shareWithAlice(phone, "talk")
	ask := func() resp {
		return f.do("POST", "/openai/v1/chat/completions", f.keys["alice"], []byte(`{"model":"talk","messages":[{"role":"user","content":"hi"}]}`))
	}
	if r := ask(); r.status != 412 || errCode(t, r) != "sealing_required" {
		t.Errorf("only the phone: %d %s", r.status, r.body)
	}
	pc := f.device(f.bob, "bob.pc", true, fakenode.Options{Models: []protocol.Model{talk}})
	f.shareWithAlice(pc, "talk")
	for range 5 {
		if r := ask(); r.status != 200 {
			t.Errorf("phone and computer: %d %s", r.status, r.body)
		}
	}
	if n := f.hits["bob.phone"].Load(); n != 0 {
		t.Errorf("the phone got %d unsealed chats", n)
	}
	if r, _ := f.sealedRunTo(f.keys["alice"], "talk", "bob.phone", f.jobs["bob.phone"], 100); f.hits["bob.phone"].Load() != 1 {
		t.Errorf("sealed: %d %s", r.status, r.body)
	}
}

// A chat on somebody else's device from end to end: the owner switches the model on, another account buys one sealed answer
// and pays once, and the offer ends with the button or when the device says that it no longer runs the model in its sandbox.
func TestChatForCredits(t *testing.T) {
	priv, trust := publisher(t)
	e := accountEnv(t, func(c *config.Config) {
		trust(c)
		c.Accounts.Registration = store.RegistrationOpen
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent, c.Market.EarnPendingHours = 1, 100, 15, 24
	})
	e.srv.setLedger(e.st)
	e.srv.sameNetHook = func(string, string) bool { return false }
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"talk":4}}`)
	files := chatPkgFiles(t, priv, "talk", "1")
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	signed := fakenode.ChatModel("talk")
	signed.ManifestSHA256 = manifestSum(files)
	_, buyer := creditsUser(e, "alice")
	bob, seller := creditsUser(e, "bob")
	e.grant(buyer, "50")
	key := e.reachKey("alice.app", store.KindClient, buyer, store.ReachMarket)
	out := make(chan any, 1)
	job, _ := e.sealedNode(seller, "bob.pc", fakenode.Options{Models: []protocol.Model{signed}, Outbox: out})

	offered := func(what string, want bool) string {
		t.Helper()
		_, ks, _ := e.sealingKeys(key, "talk")
		if public := strings.Contains(string(e.do("GET", "/public/v1/market", "", nil).body), `"talk"`); public != want || (len(ks) == 1) != want {
			t.Fatalf("%s: on the market %v, keys %+v", what, public, ks)
		}
		if !want {
			return ""
		}
		return ks[0].Node
	}
	share := func() {
		t.Helper()
		bob.form("/account/credits/share", bob.csrf("/account/credits"), url.Values{"node": {"bob.pc"}, "model": {"talk"}, "on": {"1"}})
	}
	credit := func(owner int64) store.CreditSummary {
		t.Helper()
		sum, err := e.st.CreditSummary(owner, e.srv.earnPolicy(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	buy := func(node, id string) (resp, *sealing.Pending) {
		t.Helper()
		env, pending, err := sealing.SealRequest(job.PublicKey().Bytes(), sealing.Binding{Node: node, Model: "talk"}, "application/json",
			[]byte(`{"messages":[{"role":"user","content":"a private word"}]}`), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return e.do("POST", "/v1/models/talk/run", key, env, "Content-Type", sealing.ContentType, "X-Request-ID", id), pending
	}

	offered("before the owner shares it", false)
	share()
	node := offered("shared", true)
	r, pending := buy(node, "question-0001")
	var answer struct{ Sealed string }
	_ = json.Unmarshal(r.body, &answer)
	sealed, _ := decodeB64(answer.Sealed)
	if _, opened, err := pending.OpenResponse(sealed); r.status != 200 || err != nil || !strings.Contains(string(opened), "echo: a private word") || strings.Contains(string(r.body), "private word") {
		t.Fatalf("the answer: %d %v %s %s", r.status, err, opened, r.body)
	}
	if r, _ := buy(node, "question-0001"); r.status != 409 || !strings.Contains(string(r.body), "duplicate_request") {
		t.Errorf("the same request again: %d %s", r.status, r.body)
	}
	if b, s := credit(buyer), credit(seller); b.Available.String() != "46" || b.Held != 0 || s.Pending.String() != "3.4" {
		t.Errorf("the buyer has %s and %s held, the seller gets %s", b.Available, b.Held, s.Pending)
	}

	bob.form("/account/credits/stop", bob.csrf("/account/credits"), url.Values{})
	offered("stopped", false)
	if r, _ := buy(node, "question-0002"); r.status == 200 {
		t.Errorf("bought after the stop: %s", r.body)
	}
	share()
	offered("shared again", true)
	bare := fakenode.ChatModel("talk")
	bare.Local = true
	report := func(m protocol.Model) {
		t.Helper()
		out <- protocol.Heartbeat{Type: protocol.TypeHeartbeat, Models: []protocol.Model{m}}
		waitFor(t, "the report of the device", func() bool { mo, _, ok := e.srv.nodes.Model("talk"); return ok && mo.Local == m.Local })
	}
	report(bare)
	offered("without its sandbox", false)
	if r, _ := buy(node, "question-0003"); r.status == 200 {
		t.Errorf("bought without the sandbox: %s", r.body)
	}
	if _, page := bob.get("/account/credits"); !strings.Contains(page, onlyYou) {
		t.Errorf("the owner's page: %s", text(page))
	}
	report(signed)
	offered("with its sandbox again", true)
	if b := credit(buyer); b.Available.String() != "46" || b.Held != 0 {
		t.Errorf("afterwards the buyer has %s and %s held", b.Available, b.Held)
	}
	e.creditsOK()
}
