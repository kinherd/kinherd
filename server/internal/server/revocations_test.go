// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/revocation"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
)

func revDoc(t *testing.T, priv ed25519.PrivateKey, serial int64, issued, notAfter time.Time, pkgs []revocation.Package, recipes []revocation.Recipe) []byte {
	t.Helper()
	doc := revocation.New(serial, issued, notAfter, pkgs, recipes, "")
	if priv != nil {
		if _, err := revocation.Sign(doc, priv); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.Marshal(doc)
	return b
}

type frames struct {
	mu   sync.Mutex
	revs []protocol.Revocations
	runs []protocol.Run
	wel  []protocol.Welcome
}

func (f *frames) opts(o fakenode.Options) fakenode.Options {
	o.OnFrame = func(typ string, data []byte) {
		if typ == protocol.TypeRevocations {
			var r protocol.Revocations
			_ = json.Unmarshal(data, &r)
			f.mu.Lock()
			f.revs = append(f.revs, r)
			f.mu.Unlock()
		}
	}
	o.OnWelcome = func(w protocol.Welcome) { f.mu.Lock(); f.wel = append(f.wel, w); f.mu.Unlock() }
	o.Seen = func(r protocol.Run) { f.mu.Lock(); f.runs = append(f.runs, r); f.mu.Unlock() }
	return o
}

func (f *frames) lastSerial() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.revs) == 0 {
		return -1
	}
	l, err := revocation.Parse(f.revs[len(f.revs)-1].List)
	if err != nil {
		return 0
	}
	return l.Serial
}

func waitRev(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 300 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// An uploaded list must be signed by a key the hub trusts, unexpired and above every stored serial. Once in
// effect, the hub stops routing to, serving, listing and pushing what it names; the list goes to every connected
// node and is served at GET /v1/revocations; new welcomes say the hub publishes lists.
func TestRevocationListUploadAndServing(t *testing.T) {
	priv, trust := publisher(t)
	other, _ := publisher(t) // not trusted by the hub
	e := newEnv(t, trust)
	model := bytes.Repeat([]byte("m"), 100)
	for _, id := range []string{"pkg-a", "pkg-b"} {
		if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, priv, id, "1", model))); r.status != 201 {
			t.Fatalf("upload %s: %d %s", id, r.status, r.body)
		}
		if r := e.do("POST", "/v1/admin/recipes", adminKey, signedRecipe(t, priv, strings.ReplaceAll(revokeRecipe, "%ID%", id))); r.status != 201 {
			t.Fatalf("recipe %s: %d %s", id, r.status, r.body)
		}
	}
	var f frames
	e.node("pi", f.opts(fakenode.Options{Name: "pi"}))
	waitRev(t, "welcome", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.wel) == 1 })
	if f.wel[0].Revocations {
		t.Fatal("a hub without lists says it publishes them")
	}
	client := e.key("app", "client", []string{"*"}, 0)
	if r := e.do("POST", "/v1/models/stub-embed/run", client, jpegBytes(t)); r.status != 200 {
		t.Fatalf("run before: %d %s", r.status, r.body)
	}
	node := e.key("pi-files", "node", nil, 0)
	if r := e.do("GET", "/v1/revocations", node, nil); r.status != 200 || !strings.Contains(string(r.body), `"published":false`) {
		t.Fatalf("GET before: %d %s", r.status, r.body)
	}

	now := time.Now().UTC().Truncate(time.Second)
	pkgs := []revocation.Package{{ID: "pkg-a", Version: "1"}, {ID: "stub-embed", Version: revocation.Any}}
	recs := []revocation.Recipe{{ID: "pkg-a"}}
	for name, c := range map[string]struct {
		body   []byte
		status int
	}{
		"unsigned":  {revDoc(t, nil, 2, now, now.Add(time.Hour), pkgs, recs), 403},
		"untrusted": {revDoc(t, other, 2, now, now.Add(time.Hour), pkgs, recs), 403},
		"expired":   {revDoc(t, priv, 2, now.Add(-2*time.Hour), now.Add(-time.Hour), pkgs, recs), 400},
		"future":    {revDoc(t, priv, 2, now.Add(time.Hour), now.Add(2*time.Hour), pkgs, recs), 400},
		"invalid":   {[]byte(`{"type":"revocations"}`), 400},
	} {
		if r := e.do("POST", "/v1/admin/revocations", adminKey, c.body); r.status != c.status {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if e.srv.revocationsPublished() {
		t.Fatal("a refused upload counts as published")
	}
	r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 2, now, now.Add(24*time.Hour), pkgs, recs))
	if r.status != 201 || !strings.Contains(string(r.body), `"pushedTo":1`) {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	for _, serial := range []int64{1, 2} {
		if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, serial, now, now.Add(time.Hour), nil, nil)); r.status != 409 {
			t.Errorf("serial %d after 2: %d %s", serial, r.status, r.body)
		}
	}
	waitRev(t, "the pushed list", func() bool { return f.lastSerial() == 2 })

	// routing, files, listing, recipes
	if r := e.do("POST", "/v1/models/stub-embed/run", client, jpegBytes(t)); r.status != 404 {
		t.Errorf("run of a revoked model: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/packages/pkg-a/1/model.tflite", node, nil); r.status != 403 || !strings.Contains(string(r.body), "revocation list 2") {
		t.Errorf("revoked download: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/packages/pkg-b/1/model.tflite", node, nil); r.status != 200 {
		t.Errorf("other download: %d", r.status)
	}
	if r := e.do("GET", "/v1/packages", node, nil); strings.Contains(string(r.body), `"pkg-a"`) || !strings.Contains(string(r.body), `"pkg-b"`) {
		t.Errorf("node list: %s", r.body)
	}
	if r := e.do("GET", "/v1/packages/pkg-a/1", node, nil); r.status != 404 {
		t.Errorf("node get: %d", r.status)
	}
	if r := e.do("GET", "/v1/packages", adminKey, nil); !strings.Contains(string(r.body), `"revokedBy":2`) {
		t.Errorf("admin list: %s", r.body)
	}
	if got := matchedIDs(e.srv); got != "pkg-b" {
		t.Errorf("recipes offered = %s", got)
	}
	if r := e.do("GET", "/v1/revocations", node, nil); r.status != 200 || !strings.Contains(string(r.body), `"serial":2`) {
		t.Errorf("GET: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/revocations", client, nil); r.status != 403 {
		t.Errorf("client GET: %d", r.status)
	}
	if r := e.do("GET", "/v1/admin/revocations", adminKey, nil); r.status != 200 || !strings.Contains(string(r.body), `"published":true`) || strings.Contains(string(r.body), "otherOwnersRefused") {
		t.Errorf("admin GET: %d %s", r.status, r.body)
	}

	// a list signed by a key the hub does not trust (stored before a key removal) is skipped: the next lower counts
	bad := revDoc(t, other, 3, now, now.Add(time.Hour), nil, nil)
	l, _ := revocation.Parse(bad)
	if err := e.st.AddRevocationListStep(store.RevocationList{Serial: 3, Doc: string(l.Canonical()), Signer: "x", NotAfter: l.NotAfter}, 0); err != nil {
		t.Fatal(err)
	}
	e.srv.refreshRevocations()
	if got := e.srv.revList(); got == nil || got.Serial != 2 {
		t.Fatalf("effective list: %+v", got)
	}

	// a node that connects now is told the hub publishes lists, and gets the list
	var g frames
	e.node("pi2", g.opts(fakenode.Options{Name: "pi2", Models: []protocol.Model{{ID: "other-embed", Version: "1", Task: "image-embedding", Backend: "cpu", State: "loaded"}}}))
	waitRev(t, "second welcome", func() bool { return g.lastSerial() == 2 })
	if !g.wel[0].Revocations {
		t.Error("welcome without revocations")
	}
}

// After the first list, an expired list (or none signed by a trusted key) makes the hub refuse every other owner's
// job until a fresh list is uploaded; the owner's own jobs keep running. Runs for another owner say so in the frame.
func TestRevocationListExpiryFailsClosedForOtherOwners(t *testing.T) {
	for _, mode := range []string{"listings", "credits"} {
		t.Run(mode, func(t *testing.T) {
			priv, trust := publisher(t)
			var e *env
			if mode == "credits" {
				e, _ = marketCreditsEnv(t, trust)
				e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"stub-embed":1}}`)
			} else {
				e = newMarketEnv(t, trust)
			}
			bob, carol := e.owner("bob"), e.owner("carol")
			var f frames
			e.chatNode(carol, "carol.box", f.opts(fakenode.Options{Models: fakenode.DefaultModels(), Features: []string{protocol.FeatureRevocations}}))
			e.list("carol.box", "stub-embed", 1000, store.VisibilityMarket)
			if mode == "credits" {
				e.grant(bob, "5")
			} else {
				_ = e.st.Grant(bob, credits.Unit, "g", "")
			}
			offered := func(owner int64) string {
				t.Helper()
				p := &auth.Principal{Name: "k", Kind: store.KindClient, Owner: owner, Reach: store.ReachMarket}
				os, _ := e.srv.offers(buyer{p: p, pref: store.RoutingBalanced}, "stub-embed", e.srv.nodes.Candidates("stub-embed"))
				var names []string
				for _, o := range os {
					names = append(names, o.node)
				}
				return strings.Join(names, ",")
			}
			if offered(bob) != "carol.box" || offered(carol) != "carol.box" {
				t.Fatalf("before: bob %q carol %q", offered(bob), offered(carol))
			}
			bobKey, carolKey := e.ownerKey("bob-app", "client", bob), e.ownerKey("carol-app", "client", carol)
			if mode == "listings" {
				if r, _ := e.run(bobKey); r.status != 200 {
					t.Fatalf("bob before: %d %s", r.status, r.body)
				}
				if r, _ := e.run(carolKey); r.status != 200 {
					t.Fatalf("carol before: %d %s", r.status, r.body)
				}
				f.mu.Lock()
				if len(f.runs) != 2 || !f.runs[0].OtherOwner || f.runs[1].OtherOwner {
					t.Fatalf("otherOwner in run frames: %+v", f.runs)
				}
				f.mu.Unlock()
			}
			// a list that has expired, stored directly (an upload would be refused)
			now := time.Now().UTC().Truncate(time.Second)
			old := revDoc(t, priv, 1, now.Add(-48*time.Hour), now.Add(-time.Hour), nil, nil)
			l, _ := revocation.Parse(old)
			if err := e.st.AddRevocationListStep(store.RevocationList{Serial: 1, Doc: string(l.Canonical()), Signer: signing.KeyID(priv.Public().(ed25519.PublicKey)), NotAfter: l.NotAfter}, 0); err != nil {
				t.Fatal(err)
			}
			e.srv.refreshRevocations()
			if why := e.srv.revocationsStale(time.Now()); !strings.Contains(why, "expired") {
				t.Fatalf("stale: %q", why)
			}
			if offered(bob) != "" || offered(carol) != "carol.box" {
				t.Fatalf("expired: bob %q carol %q", offered(bob), offered(carol))
			}
			if mode == "listings" {
				if r, _ := e.run(bobKey); r.status == 200 {
					t.Fatalf("bob with an expired list: %d", r.status)
				}
				if r, _ := e.run(carolKey); r.status != 200 {
					t.Fatalf("carol with an expired list: %d %s", r.status, r.body)
				}
			}
			if r := e.do("GET", "/v1/admin/revocations", adminKey, nil); !strings.Contains(string(r.body), "otherOwnersRefused") {
				t.Errorf("admin GET: %s", r.body)
			}
			if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 2, now, now.Add(7*24*time.Hour), nil, nil)); r.status != 201 {
				t.Fatalf("fresh list: %d %s", r.status, r.body)
			}
			if offered(bob) != "carol.box" {
				t.Fatalf("fresh: bob %q", offered(bob))
			}
		})
	}
}

// Two loads at once (an upload beside a trust refresh) do not put an older list back: each reads the stored lists only
// when the other is done, so a list stored while it waits counts.
func TestRevocationListsAreReadInTurn(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	e.srv.revs.loading.Lock() // another load is under way
	done := make(chan struct{})
	go func() { defer close(done); e.srv.loadRevocations() }()
	time.Sleep(100 * time.Millisecond) // long enough for a load that does not wait to have read the lists
	now := time.Now().UTC().Truncate(time.Second)
	l, err := revocation.Parse(revDoc(t, priv, 1, now, now.Add(time.Hour), nil, nil))
	if err == nil {
		err = e.st.AddRevocationListStep(store.RevocationList{Serial: l.Serial, Doc: string(l.Canonical()), NotAfter: l.NotAfter}, revocation.MaxStep)
	}
	e.srv.revs.loading.Unlock()
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if cur := e.srv.revList(); cur == nil || cur.Serial != 1 {
		t.Fatalf("list in effect %+v, want the one stored meanwhile", cur)
	}
}

// A list whose serial jumps more than MaxStep above the stored one is refused, so one huge serial cannot lock every
// later list out.
func TestRevocationSerialStepIsCapped(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	now := time.Now().UTC().Truncate(time.Second)
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1<<53, now, now.Add(time.Hour), nil, nil)); r.status != 400 || !strings.Contains(string(r.body), "jumps more than 1000") {
		t.Fatalf("2^53: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1001, now, now.Add(time.Hour), nil, nil)); r.status != 400 {
		t.Fatalf("1001 from 0: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1000, now, now.Add(time.Hour), nil, nil)); r.status != 201 {
		t.Fatalf("1000: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 2000, now, now.Add(time.Hour), nil, nil)); r.status != 201 {
		t.Fatalf("2000 after 1000: %d %s", r.status, r.body)
	}
}

// Removing the key that signed the newest list does not un-revoke: its entries stay enforced (with a warning) until a
// fresh list from a trusted key is uploaded.
func TestRemovedSignerDoesNotUnrevoke(t *testing.T) {
	a, trustA := publisher(t)
	b, trustB := publisher(t)
	e := newEnv(t, func(c *config.Config) { trustA(c); trustB(c) })
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, a, "pkg-a", "1", bytes.Repeat([]byte("m"), 100)))); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, a, 1, now, now.Add(24*time.Hour), nil, nil)); r.status != 201 {
		t.Fatal(r.status)
	}
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, b, 2, now, now.Add(24*time.Hour), []revocation.Package{{ID: "pkg-a", Version: "1"}}, nil)); r.status != 201 {
		t.Fatal(r.status)
	}
	node := e.key("pi", "node", nil, 0)
	if r := e.do("GET", "/v1/packages/pkg-a/1/model.tflite", node, nil); r.status != 403 {
		t.Fatalf("revoked: %d", r.status)
	}
	keys := e.srv.keys.Keys()
	delete(keys, signing.KeyID(b.Public().(ed25519.PublicKey)))
	e.srv.keys.Set(keys) // B is no longer trusted: list 1 (by A) is in force again
	e.srv.refreshRevocations()
	if l := e.srv.revList(); l == nil || l.Serial != 1 {
		t.Fatalf("in force: %+v", l)
	}
	if r := e.do("GET", "/v1/packages/pkg-a/1/model.tflite", node, nil); r.status != 403 {
		t.Fatalf("un-revoked by removing the signer: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/admin/revocations", adminKey, nil); !strings.Contains(string(r.body), "signed by a removed key") {
		t.Fatalf("admin: %s", r.body)
	}
	if why := e.srv.revocationsStale(time.Now()); !strings.Contains(why, "upload a fresh list now") {
		t.Fatalf("stale signer must fail closed for other owners: %q", why)
	}
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, a, 3, now, now.Add(24*time.Hour), nil, nil)); r.status != 201 {
		t.Fatal(r.status)
	}
	if r := e.do("GET", "/v1/packages/pkg-a/1/model.tflite", node, nil); r.status != 200 {
		t.Fatalf("after a fresh list: %d", r.status)
	}
}

// Once the hub publishes lists, other owners' jobs go only to nodes that announce the "revocations" feature.
func TestOldNodesGetNoOtherOwnersOnceListsArePublished(t *testing.T) {
	priv, trust := publisher(t)
	e := newMarketEnv(t, trust)
	bob, carol := e.owner("bob"), e.owner("carol")
	e.chatNode(carol, "carol.old", fakenode.Options{Models: fakenode.DefaultModels()})
	e.list("carol.old", "stub-embed", 1000, store.VisibilityMarket)
	offered := func(owner int64) string {
		p := &auth.Principal{Name: "k", Kind: store.KindClient, Owner: owner, Reach: store.ReachMarket}
		os, _ := e.srv.offers(buyer{p: p, pref: store.RoutingBalanced}, "stub-embed", e.srv.nodes.Candidates("stub-embed"))
		var n []string
		for _, o := range os {
			n = append(n, o.node)
		}
		return strings.Join(n, ",")
	}
	if offered(bob) != "carol.old" {
		t.Fatalf("before: %q", offered(bob))
	}
	now := time.Now().UTC().Truncate(time.Second)
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1, now, now.Add(24*time.Hour), nil, nil)); r.status != 201 {
		t.Fatal(r.status)
	}
	if offered(bob) != "" || offered(carol) != "carol.old" {
		t.Fatalf("after: bob %q carol %q", offered(bob), offered(carol))
	}
}

// A hub that starts with an unreadable trust chain still loads its stored lists: it enforces them and refuses other
// owners (fail closed). A newest list that no longer parses fails closed too.
func TestRevocationsAtStartWithBrokenTrustChain(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	now := time.Now().UTC().Truncate(time.Second)
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1, now, now.Add(24*time.Hour), []revocation.Package{{ID: "stub-embed", Version: "*"}}, nil)); r.status != 201 {
		t.Fatal(r.status)
	}
	if _, err := e.st.DB().Exec(`ALTER TABLE trust_updates RENAME TO trust_updates_gone`); err != nil {
		t.Fatal(err)
	}
	s2 := New(e.cfg, e.st, Build{Version: "test", Commit: "x"})
	t.Cleanup(s2.Drain)
	if !s2.revocationsPublished() || s2.revocationsStale(time.Now()) == "" {
		t.Fatalf("published %v, stale %q", s2.revocationsPublished(), s2.revocationsStale(time.Now()))
	}
	if !s2.modelRevoked(protocol.Model{ID: "stub-embed", Version: "1"}) {
		t.Fatal("stored list not enforced")
	}
	if _, err := e.st.DB().Exec(`ALTER TABLE trust_updates_gone RENAME TO trust_updates`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB().Exec(`UPDATE revocation_lists SET doc = '{broken' WHERE serial = 1`); err != nil {
		t.Fatal(err)
	}
	e.srv.refreshRevocations()
	if why := e.srv.revocationsStale(time.Now()); !strings.Contains(why, "no longer parses") {
		t.Fatalf("broken newest list: %q", why)
	}
}
