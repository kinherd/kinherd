// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// restRig is a hub with credits, buyers with a key each, and sellers' devices that count what reaches them.
type restRig struct {
	*env
	keys map[string]string
	jobs map[string]*ecdh.PrivateKey
	hits map[string]*atomic.Int64
}

func newRestRig(t *testing.T, mut func(*config.Config), buyers ...string) *restRig {
	t.Helper()
	e, _ := marketCreditsEnv(t, func(c *config.Config) {
		c.Timeouts.RequestSec = 1
		if mut != nil {
			mut(c)
		}
	})
	r := &restRig{env: e, keys: map[string]string{}, jobs: map[string]*ecdh.PrivateKey{}, hits: map[string]*atomic.Int64{}}
	for _, b := range buyers {
		o := e.owner(b)
		r.keys[b] = e.ownerKey(b+"-app", store.KindClient, o)
		e.grant(o, "1000")
	}
	return r
}

// device connects a device of owner; it is on the market unless private.
func (r *restRig) device(owner int64, name string, private bool, o fakenode.Options) int64 {
	r.t.Helper()
	n := &atomic.Int64{}
	o.Seen = func(protocol.Run) { n.Add(1) }
	job, id := r.sealedNode(owner, name, o)
	r.jobs[name], r.hits[name] = job, n
	if !private { // its model is stub-embed
		r.share(name, "stub-embed")
	}
	return id
}

// broken sends a request that the device cannot open.
func (r *restRig) broken(who, node string) resp {
	r.t.Helper()
	r.sealingKeys(r.keys[who], "stub-embed")
	env, _, err := sealing.SealRequest(r.jobs[node].PublicKey().Bytes(), sealing.Binding{Node: node, Model: "stub-embed"}, "image/jpeg", make([]byte, 2000), time.Now())
	if err != nil {
		r.t.Fatal(err)
	}
	env[len(env)-1] ^= 1
	return r.do("POST", "/v1/models/stub-embed/run", r.keys[who], env, "Content-Type", sealing.ContentType)
}

func (r *restRig) good(who, node string) (resp, map[string]any) {
	r.t.Helper()
	return r.sealedRunTo(r.keys[who], "stub-embed", node, r.jobs[node], 100)
}

// leave sends a good request and goes away while the device works on it.
func (r *restRig) leave(who, node string) {
	r.t.Helper()
	r.sealingKeys(r.keys[who], "stub-embed")
	env, _, _ := sealing.SealRequest(r.jobs[node].PublicKey().Bytes(), sealing.Binding{Node: node, Model: "stub-embed"}, "image/jpeg", make([]byte, 100), time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	before := r.hits[node].Load()
	go func() {
		for r.hits[node].Load() == before && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	req, _ := http.NewRequestWithContext(ctx, "POST", r.ts.URL+"/v1/models/stub-embed/run", bytes.NewReader(env))
	req.Header.Set("Authorization", "Bearer "+r.keys[who])
	req.Header.Set("Content-Type", sealing.ContentType)
	if res, err := http.DefaultClient.Do(req); err == nil {
		res.Body.Close()
		r.t.Fatalf("the answer came before the buyer left: %d", res.StatusCode)
	}
	eventually(r.t, "the run has ended", func() bool {
		r.srv.mcache.mu.Lock()
		defer r.srv.mcache.mu.Unlock()
		return r.srv.mcache.inFlight[node] == 0
	})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

func (r *restRig) listed(who string) string {
	r.t.Helper()
	st, ks, res := r.sealingKeys(r.keys[who], "stub-embed")
	if st != 200 {
		return fmt.Sprintf("%d %s", st, errCode(r.t, res))
	}
	return strings.Join(nodesOf(ks), ",")
}

// later lets d pass for what the hub remembers.
func (r *restRig) later(d time.Duration) {
	b := &r.srv.mcache.rests
	b.mu.Lock()
	defer b.mu.Unlock()
	back := func(t *time.Time) {
		if !t.IsZero() {
			*t = t.Add(-d)
		}
	}
	for k, x := range b.now.runs {
		for i := range x.buyer {
			back(&x.buyer[i])
		}
		for i := range x.device {
			back(&x.device[i])
		}
		b.now.runs[k] = x
	}
	for k, x := range b.now.nodes {
		for i := range x.away {
			back(&x.away[i].until)
		}
		for i := range x.served {
			back(&x.served[i].until)
		}
		b.now.nodes[k] = x
	}
}

// wantRest checks a refusal that says when to come back.
func wantRest(t *testing.T, what string, r resp, why string) {
	t.Helper()
	if s, err := strconv.Atoi(r.header.Get("Retry-After")); r.status != 429 || err != nil || s < 1 || s > 600 ||
		errCode(t, r) != "rate_limited" || !strings.Contains(string(r.body), why) || !strings.Contains(string(r.body), "Try again in ") {
		t.Errorf("%s: %d %q %s", what, r.status, r.header.Get("Retry-After"), r.body)
	}
}

// Requests that reach a stranger's device and cost the buyer nothing, because of the buyer: after five of them the device
// rests for this buyer, and only for this one.
func TestBuyersRunsForNothing(t *testing.T) {
	slow := fakenode.Options{Latency: 200 * time.Millisecond}
	for name, c := range map[string]struct {
		o    fakenode.Options
		send func(r *restRig, who, node string)
	}{
		"cannot be opened": {send: func(r *restRig, who, node string) {
			if a := r.broken(who, node); a.status != 400 || errCode(t, a) != "sealed_invalid" {
				t.Errorf("a broken request: %d %s", a.status, a.body)
			}
		}},
		"the buyer leaves": {o: slow, send: (*restRig).leave},
		"a wrong request": {o: fakenode.Options{Models: textModelAs("stub-embed")}, send: func(r *restRig, who, node string) {
			if a, _ := r.good(who, node); a.status != 415 { // an image for a model that takes text
				t.Errorf("a wrong request: %d %s", a.status, a.body)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestRig(t, nil, "bob", "eve")
			r.device(r.owner("carol"), "carol.tv", false, c.o)
			for range restBuyerRuns {
				c.send(r, "bob", "carol.tv")
			}
			const why = "5 of your requests reached the device and cost nothing"
			a, _ := r.good("bob", "carol.tv")
			wantRest(t, "the next run", a, why)
			if n := r.hits["carol.tv"].Load(); n != restBuyerRuns {
				t.Errorf("%d requests reached the device", n)
			}
			_, _, a = r.sealingKeys(r.keys["bob"], "stub-embed")
			wantRest(t, "the key list", a, why)
			wantRest(t, "the route", r.do("POST", "/v1/route", r.keys["bob"], []byte(`{"model":"stub-embed"}`)), why)
			if a := r.do("POST", "/v1/models/stub-embed/run", r.keys["bob"], jpegBytes(t), "Content-Type", "image/jpeg"); a.status != 412 {
				t.Errorf("plaintext: %d %s", a.status, a.body)
			}
			if a := r.do("GET", "/v1/models/stub-embed", r.keys["bob"], nil); a.status != 200 {
				t.Errorf("the model is gone: %d %s", a.status, a.body)
			}
			if got := r.listed("eve"); got != "carol.tv" {
				t.Errorf("another buyer: %q", got)
			}
			if rows := r.srv.marketRows(); len(rows) != 1 {
				t.Errorf("the public market: %+v", rows)
			}
			r.device(r.owner("dan"), "dan.pc", false, fakenode.Options{})
			if got := r.listed("bob"); got != "dan.pc" {
				t.Errorf("with another device: %q", got)
			}
			if a, _ := r.good("bob", "carol.tv"); a.status != 409 || errCode(t, a) != "job_key_unknown" || !strings.Contains(string(a.body), why) {
				t.Errorf("the run on the device that rests: %d %s", a.status, a.body)
			}
			if a, m := r.good("bob", "dan.pc"); a.status != 200 || m["charged"] != 1.0 {
				t.Errorf("the run on the other device: %d %s", a.status, a.body)
			}
			r.later(restWindow)
			if got := r.listed("bob"); !strings.Contains(got, "carol.tv") {
				t.Errorf("after the time: %q", got)
			}
			r.creditsOK()
		})
	}
}

// The device that rests leaves no other that the buyer can use: the key list and a run say why and when to come back, and
// never send the buyer to a list without a device.
func TestRestsWithNoOtherDeviceToUse(t *testing.T) {
	const rests, busy, tooFew = "429 rate_limited: 5 of your requests reached the device and cost nothing", "429 busy", "402 insufficient_credits: costs 7 credits"
	chat := fakenode.ChatModel("stub-embed")
	chat.ManifestSHA256 = "the digest in the package store"
	for name, c := range map[string]struct {
		mut        func(*config.Config)
		other      fakenode.Options
		noKey      bool
		carol, dan credits.Micro // what they ask from then on; 0: the suggested price, 1
		limit      string
		busy       bool
		route      bool // it says the same; the others leave it a device to name
		want       string
	}{
		"no job key": {noKey: true, want: rests},
		"no job key for this buyer": {mut: func(c *config.Config) { c.Market.PerBuyerKeys, c.Market.PerBuyerTimeoutMS = true, 100 },
			other: fakenode.Options{Features: []string{protocol.FeaturePerBuyerKeys, protocol.FeatureSealAlias}}, want: rests},
		"refuses sealed chats": {other: fakenode.Options{Models: []protocol.Model{chat},
			Device: protocol.Device{Manufacturer: "Example", Model: "pc", SoC: "x", OS: "Linux 6.8.0", RAMMB: 1024}}, want: rests},
		"above the limit":                          {dan: 7, limit: "3", route: true, want: rests},
		"above the balance":                        {dan: 7, limit: "50", want: rests},
		"above the balance, and so is the resting": {carol: 6, dan: 7, limit: "50", want: tooFew},
		"only the resting, above the balance":      {noKey: true, carol: 6, limit: "50", want: rests},
		"busy":                                     {mut: func(c *config.Config) { c.Market.NodeInFlight = 1 }, busy: true, want: busy},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestRig(t, c.mut)
			bob := r.owner("bob")
			r.keys["bob"] = r.ownerKey("bob-app", store.KindClient, bob)
			r.grant(bob, "5")
			r.device(r.owner("carol"), "carol.tv", false, fakenode.Options{})
			for range restBuyerRuns {
				r.broken("bob", "carol.tv")
			}
			if c.noKey {
				_, tok, err := r.st.CreateKey(r.cfg.KeyPepper, store.NewKey{Name: "dan.pc", Kind: store.KindNode, Owner: r.owner("dan")})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				go func() {
					_ = fakenode.Run(ctx, fakenode.Options{HubURL: r.ts.URL, Token: tok, Name: "dan.pc", Models: fakenode.DefaultModels()})
				}()
				eventually(t, "dan.pc is there", func() bool { return len(r.srv.nodes.Candidates("stub-embed")) == 2 })
			} else {
				r.srv.mcache.mu.Lock()
				r.srv.mcache.manifests = map[string]manifestEntry{chat.ID + "@" + chat.Version: {sha256: chat.ManifestSHA256, task: chat.Task, exp: time.Now().Add(time.Hour)}}
				r.srv.mcache.mu.Unlock()
				r.device(r.owner("dan"), "dan.pc", true, c.other)
			}
			r.list("carol.tv", "stub-embed", c.carol*credits.Unit, store.VisibilityMarket)
			r.list("dan.pc", "stub-embed", c.dan*credits.Unit, store.VisibilityMarket)
			if c.busy {
				r.srv.acquireInFlight("dan.pc")
			}
			var hdr []string
			if c.limit != "" {
				hdr = []string{"X-Max-Price", c.limit}
			}
			list := r.do("GET", "/v1/sealing/keys?model=stub-embed", r.keys["bob"], nil, hdr...)
			run, _ := r.sealedRunOnly(r.keys["bob"], "stub-embed", "carol.tv", r.jobs["carol.tv"], 100, hdr...)
			answers := map[string]resp{"the key list": list, "the run": run}
			if c.route {
				answers["the route"] = r.do("POST", "/v1/route", r.keys["bob"], []byte(`{"model":"stub-embed"}`), hdr...)
			}
			for what, a := range answers {
				code, words, _ := strings.Cut(c.want, ": ")
				if got := fmt.Sprintf("%d %s", a.status, errCode(t, a)); got != code || !strings.Contains(string(a.body), words) {
					t.Errorf("%s: %d %s, want %s", what, a.status, a.body, c.want)
				}
				if wait := a.header.Get("Retry-After"); (wait != "") != (a.status == 429) || (wait == "1") != c.busy {
					t.Errorf("%s: Retry-After %q", what, wait)
				}
			}
			if n := r.hits["carol.tv"].Load(); n != restBuyerRuns {
				t.Errorf("%d requests reached the device", n)
			}
		})
	}
}

// A device that is only busy is not missing: the key list says so, as a run on it does.
func TestKeyListOfABusyDevice(t *testing.T) {
	r := newRestRig(t, func(c *config.Config) { c.Market.NodeInFlight = 1 }, "bob")
	r.device(r.owner("carol"), "carol.tv", false, fakenode.Options{})
	r.srv.acquireInFlight("carol.tv")
	_, _, a := r.sealingKeys(r.keys["bob"], "stub-embed")
	if a.status != 429 || errCode(t, a) != "busy" || a.header.Get("Retry-After") != "1" {
		t.Errorf("busy: %d %q %s", a.status, a.header.Get("Retry-After"), a.body)
	}
	r.srv.releaseInFlight("carol.tv")
	if got := r.listed("bob"); got != "carol.tv" {
		t.Errorf("free again: %q", got)
	}
}

// A refused run gives its slot of the resting device back before the hub asks the other devices for their keys.
func TestRefusedRunTakesNoSlotOfARestingDevice(t *testing.T) {
	r := newRestRig(t, func(c *config.Config) {
		c.Market.NodeInFlight, c.Market.PerBuyerKeys, c.Market.PerBuyerTimeoutMS = 2, true, 1000
	}, "bob", "eve")
	r.device(r.owner("carol"), "carol.tv", false, fakenode.Options{})
	for range restBuyerRuns {
		r.broken("bob", "carol.tv")
	}
	r.sealingKeys(r.keys["eve"], "stub-embed") // tells her the price
	asked := make(chan struct{}, 1)
	r.device(r.owner("dan"), "dan.pc", false, fakenode.Options{ // never sends a key for a buyer
		Features: []string{protocol.FeaturePerBuyerKeys, protocol.FeatureSealAlias},
		OnFrame: func(typ string, _ []byte) {
			if typ == protocol.TypeJobKeyFor {
				asked <- struct{}{}
			}
		}})
	r.srv.acquireInFlight("carol.tv") // a run of somebody else
	refused := make(chan resp, 1)
	go func() {
		a, _ := r.sealedRunOnly(r.keys["bob"], "stub-embed", "carol.tv", r.jobs["carol.tv"], 100)
		refused <- a
	}()
	select {
	case <-asked:
	case a := <-refused:
		t.Fatalf("dan.pc was not asked: %d %s", a.status, a.body)
	}
	if a, _ := r.sealedRunOnly(r.keys["eve"], "stub-embed", "carol.tv", r.jobs["carol.tv"], 100); a.status != 200 {
		t.Errorf("another buyer meanwhile: %d %s", a.status, a.body)
	}
	wantRest(t, "the refused run", <-refused, "5 of your requests reached the device and cost nothing")
	r.srv.mcache.mu.Lock()
	defer r.srv.mcache.mu.Unlock()
	if n := r.srv.mcache.inFlight["carol.tv"]; n != 1 {
		t.Errorf("%d slots of the device are taken, want 1", n)
	}
}

func textModelAs(id string) []protocol.Model {
	m := textModel()
	m[0].ID = id
	return m
}

// silent takes every job and says nothing.
func silent(*websocket.Conn, protocol.Run) (protocol.Result, bool) { return protocol.Result{}, false }

// A device that takes jobs and does not answer as it should rests for the buyer after three of them, and for everybody
// only when two buyers saw it.
func TestDevicesThatDoNotAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		handle func(*websocket.Conn, protocol.Run) (protocol.Result, bool)
		status int
	}{
		"says nothing":       {silent, 504},
		"answers not sealed": {failingHandler(200, `{"output":{}}`), 200},
		"answers no object":  {failingHandler(200, `[1]`), 502},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestRig(t, nil, "bob", "eve", "frank")
			r.device(r.owner("carol"), "carol.tv", false, fakenode.Options{Handle: c.handle})
			use := func(who string) {
				t.Helper()
				for range restDeviceRuns {
					if a, _ := r.good(who, "carol.tv"); a.status != c.status {
						t.Fatalf("%s: %d %s", who, a.status, a.body)
					}
				}
			}
			use("bob")
			const mine, all = "the device did not answer 3 of your requests", "the device did not answer requests of several accounts"
			_, _, a := r.sealingKeys(r.keys["bob"], "stub-embed")
			wantRest(t, "bob's key list", a, mine)
			if got := r.listed("eve"); got != "carol.tv" {
				t.Errorf("one buyer took the device off the market: %q", got)
			}
			if rows := r.srv.marketRows(); len(rows) != 1 {
				t.Errorf("the public market after one buyer: %+v", rows)
			}
			r.later(time.Minute)
			use("eve")
			_, _, a = r.sealingKeys(r.keys["frank"], "stub-embed")
			wantRest(t, "frank's key list", a, all)
			a, _ = r.sealedRunOnly(r.keys["frank"], "stub-embed", "carol.tv", r.jobs["carol.tv"], 100)
			if a.status != 409 { // he was never told a price
				t.Errorf("frank's run: %d %s", a.status, a.body)
			}
			if rows := r.srv.marketRows(); len(rows) != 0 {
				t.Errorf("the public market after two buyers: %+v", rows)
			}
			r.later(restWindow - time.Minute) // bob's runs are over, eve's are not
			if got := r.listed("frank"); got != "carol.tv" {
				t.Errorf("when only one buyer is left: %q", got)
			}
			if got := r.listed("eve"); got != "429 rate_limited" {
				t.Errorf("eve: %q", got)
			}
			r.later(time.Minute)
			if got := r.listed("eve"); got != "carol.tv" {
				t.Errorf("after the time: %q", got)
			}
		})
	}
}

// A device whose link breaks in the middle of three runs rests for the buyer when it is back.
func TestDevicesThatGoAway(t *testing.T) {
	r := newRestRig(t, nil, "bob")
	carol := r.owner("carol")
	hangUp := func(c *websocket.Conn, _ protocol.Run) (protocol.Result, bool) {
		_ = c.CloseNow()
		return protocol.Result{}, false
	}
	_, tok, err := r.st.CreateKey(r.cfg.KeyPepper, store.NewKey{Name: "carol.tv", Kind: store.KindNode, Owner: carol})
	if err != nil {
		t.Fatal(err)
	}
	job := newJobKey(t)
	for i := range restDeviceRuns {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			_ = fakenode.Run(ctx, fakenode.Options{HubURL: r.ts.URL, Token: tok, Name: "carol.tv", JobKey: job, Models: fakenode.DefaultModels(), Handle: hangUp})
		}()
		waitJobKey(t, r.env, "carol.tv")
		r.share("carol.tv", "stub-embed")
		if a, _ := r.sealedRunTo(r.keys["bob"], "stub-embed", "carol.tv", job, 100); a.status != 503 {
			t.Fatalf("run %d: %d %s", i, a.status, a.body)
		}
		cancel()
		eventually(t, "the device is gone", func() bool { return !r.srv.nodes.Has("stub-embed") })
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = fakenode.Run(ctx, fakenode.Options{HubURL: r.ts.URL, Token: tok, Name: "carol.tv", JobKey: job, Models: fakenode.DefaultModels()})
	}()
	waitJobKey(t, r.env, "carol.tv")
	if got := r.listed("bob"); got != "429 rate_limited" {
		t.Errorf("%q", got)
	}
}

func newJobKey(t *testing.T) *ecdh.PrivateKey {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Nothing of this counts for the buyer's own devices, for a device shared with the buyer in a group, or for a model that
// the buyer pays for on a device it knows from a group.
func TestKnownDevicesNeverRest(t *testing.T) {
	for name, bad := range map[string]struct {
		handle func(*websocket.Conn, protocol.Run) (protocol.Result, bool)
		send   func(r *restRig, node string) resp
		status int
	}{
		"broken requests": {nil, func(r *restRig, node string) resp { return r.broken("alice", node) }, 400},
		"silent devices":  {failingHandler(200, `{"output":{}}`), func(r *restRig, node string) resp { a, _ := r.good("alice", node); return a }, 200},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFriends(t)
			pc := f.device(f.alice, "alice.pc", true, fakenode.Options{Handle: bad.handle})
			bob := f.device(f.bob, "bob.pi", true, fakenode.Options{Handle: bad.handle})
			f.shareWithAlice(bob, "*")
			tv := f.device(f.bob, "bob.tv", false, fakenode.Options{Handle: bad.handle})
			f.shareWithAlice(tv, "another") // she pays for stub-embed there
			for _, node := range []string{"alice.pc", "bob.pi", "bob.tv"} {
				for range restBuyerRuns + 1 {
					if a := bad.send(f.restRig, node); a.status != bad.status {
						t.Fatalf("%s: %d %s", node, a.status, a.body)
					}
				}
			}
			if got := f.listed("alice"); got != "alice.pc,bob.pi,bob.tv" {
				t.Errorf("%q", got)
			}
			if n := len(f.srv.mcache.rests.now.runs); n != 0 {
				t.Errorf("%d pairs remembered", n)
			}
			// a device that rests for everybody still works for those who know it
			for _, id := range []int64{pc, bob, tv} {
				for _, stranger := range []int64{1001, 1002} {
					for range restDeviceRuns {
						f.srv.mcache.rests.note(stranger, id, sideDevice, restWindow, time.Now())
					}
				}
			}
			if got := f.listed("alice"); got != "alice.pc,bob.pi,bob.tv" {
				t.Errorf("resting for everybody: %q", got)
			}
			for _, node := range []string{"alice.pc", "bob.pi", "bob.tv"} {
				if a := bad.send(f.restRig, node); a.status != bad.status {
					t.Errorf("resting for everybody, %s: %d %s", node, a.status, a.body)
				}
			}
		})
	}
}

// friends is a restRig in which alice is in a group of bob.
type friends struct {
	*restRig
	alice, bob, group int64
	browsers          map[string]*acctBrowser
}

func newFriends(t *testing.T, mut ...func(*config.Config)) *friends {
	t.Helper()
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration, c.Groups.Enabled = store.RegistrationOpen, true
		c.Market.Enabled, c.Market.PriceTable, c.Market.MinPrice, c.Market.MaxPrice = true, true, 1, 100
		for _, m := range mut {
			m(c)
		}
	})
	installMarketLedger(e)
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"stub-embed":1}}`)
	f := &friends{restRig: &restRig{env: e, keys: map[string]string{}, jobs: map[string]*ecdh.PrivateKey{}, hits: map[string]*atomic.Int64{}}, browsers: map[string]*acctBrowser{}}
	for _, h := range []string{"alice", "bob"} {
		f.browsers[h] = e.acctBrowser()
		f.browsers[h].register(newAuthenticator(), h, "")
	}
	users, _ := e.st.Users()
	for _, u := range users {
		if u.Handle == "alice" {
			f.alice = u.Owner
		} else {
			f.bob = u.Owner
		}
	}
	g, err := e.st.CreateGroup(f.bob, "Family")
	if err == nil {
		err = e.st.InviteToGroup(f.bob, g.ID, "alice")
	}
	if err == nil {
		err = e.st.AnswerGroupInvite(f.alice, g.ID, true)
	}
	if err != nil {
		t.Fatal(err)
	}
	f.group = g.ID
	_, f.keys["alice"], err = e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice-app", Kind: store.KindClient, Owner: f.alice,
		Scopes: []string{"*"}, Reach: store.ReachMarket, Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	e.grant(f.alice, "1000")
	return f
}

func (f *friends) shareWithAlice(node int64, models ...string) {
	f.t.Helper()
	if err := f.st.ShareNode(f.bob, f.group, node, models); err != nil {
		f.t.Fatal(err)
	}
}

// Requests at the same moment pass the limit by at most what the device runs at once.
func TestRestsHoldForRequestsAtOnce(t *testing.T) {
	const slots = 3
	r := newRestRig(t, func(c *config.Config) {
		c.Market.NodeInFlight, c.Sealing.RatePerSec, c.Sealing.NodeRatePerSec, c.DefaultRatePerMinute = slots, 1e5, 1e5, 1e5
	}, "bob")
	r.device(r.owner("carol"), "carol.tv", false, fakenode.Options{Handle: func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
		time.Sleep(20 * time.Millisecond)
		return protocol.Result{Status: 400, Body: json.RawMessage(`{"error":{"code":"sealed_invalid","message":"x"}}`)}, true
	}})
	r.sealingKeys(r.keys["bob"], "stub-embed")
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			for range 500 { // until it rests; before, the device is often busy
				if a, _ := r.sealedRunOnly(r.keys["bob"], "stub-embed", "carol.tv", r.jobs["carol.tv"], 100); strings.Contains(string(a.body), "Try again in") {
					return
				}
				time.Sleep(time.Millisecond)
			}
			t.Error("the device never rests")
		})
	}
	wg.Wait()
	if n := r.hits["carol.tv"].Load(); n < restBuyerRuns || n > restBuyerRuns+slots-1 {
		t.Errorf("%d requests reached the device, want %d to %d", n, restBuyerRuns, restBuyerRuns+slots-1)
	}
}

// Every ending of a run that reached a device belongs to one side: the table of docs/CREDITS.md.
func TestSidesOfARun(t *testing.T) {
	e := newEnv(t, nil)
	answer := func(status int, code string) routed {
		o, _ := jsonobj.Parse([]byte(`{"error":{"code":"` + code + `","message":"m"}}`))
		return routed{status: status, obj: o}
	}
	for _, c := range []struct {
		name   string
		out    routed
		f      *apierr.Failure
		sealed bool
		want   runSide
	}{
		{"served", routed{status: 200}, nil, true, sideServed},
		{"200, not sealed", routed{status: 200}, nil, false, sideDevice},
		{"the buyer left", routed{}, apierr.Fail(apierr.ClientClosed, ""), false, sideBuyer},
		{"the time limit", routed{}, apierr.Fail(apierr.Timeout, ""), false, sideDevice},
		{"the link broke", routed{}, apierr.Fail(apierr.Unavailable, ""), false, sideDevice},
		{"no JSON", routed{}, apierr.Fail(apierr.PeerUnavailable, ""), false, sideDevice},
		{"sealed_invalid", answer(400, "sealed_invalid"), nil, false, sideBuyer},
		{"sealed_stale", answer(400, "sealed_stale"), nil, false, sideBuyer},
		{"sealed_replay", answer(409, "sealed_replay"), nil, false, sideBuyer},
		{"bad_request", answer(400, "bad_request"), nil, false, sideBuyer},
		{"payload_too_large", answer(413, "payload_too_large"), nil, false, sideBuyer},
		{"unsupported_media_type", answer(415, "unsupported_media_type"), nil, false, sideBuyer},
		{"a key it proved", answer(409, "job_key_unknown"), nil, false, sideDevice},
		{"model_not_found", answer(404, "model_not_found"), nil, false, sideDevice},
		{"internal", answer(500, "internal"), nil, false, sideDevice},
		{"timeout", answer(504, "timeout"), nil, false, sideDevice},
		{"busy", answer(429, "busy"), nil, false, sideNobody},
		{"unavailable", answer(503, "unavailable"), nil, false, sideNobody},
	} {
		if got := e.srv.sideOf(&reqInfo{node: "n"}, c.out, c.f, c.sealed); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	if got := e.srv.sideOf(&reqInfo{}, routed{}, apierr.Fail(apierr.Busy, ""), false); got != sideNobody {
		t.Errorf("nothing reached a device: %d", got)
	}
	e.srv.draining.Store(true)
	if got := e.srv.sideOf(&reqInfo{node: "n"}, routed{}, apierr.Fail(apierr.Unavailable, ""), false); got != sideNobody {
		t.Errorf("the hub stops: %d", got)
	}
}

// The memory has a fixed size, its window moves, and one buyer never counts as two.
func TestRestBook(t *testing.T) {
	var b restBook
	t0 := time.Now()
	at := func(m float64) time.Time { return t0.Add(time.Duration(m * float64(time.Minute))) }
	for i := range restBuyerRuns {
		b.note(1, 9, sideBuyer, restWindow, at(float64(i)))
	}
	if r := b.of(1, 9, at(9.5)); r.why != restBuyer || !r.until.Equal(at(10)) || r.minutes(at(9.5)) != "1 minute" || r.minutes(at(6.5)) != "4 minutes" {
		t.Errorf("five runs: %+v", r)
	}
	if r := b.of(1, 9, at(10)); r.why != restNot {
		t.Errorf("the first one is ten minutes old: %+v", r)
	}
	b.note(1, 9, sideBuyer, restWindow, at(10))
	if r := b.of(1, 9, at(10)); !r.until.Equal(at(11)) {
		t.Errorf("again five in ten minutes: %+v", r)
	}
	for i := range 20 {
		b.note(2, 8, sideDevice, restWindow, at(float64(i)/10))
	}
	if r := b.of(3, 8, at(2)); r.why != restNot {
		t.Errorf("one buyer for everybody: %+v", r)
	}
	for range restDeviceRuns {
		b.note(4, 8, sideDevice, restWindow, at(5))
	}
	if r := b.of(0, 8, at(5)); r.why != restAll || !r.until.Equal(at(11.7)) { // as long as the first of the two
		t.Errorf("two buyers: %+v", r)
	}
	for range restDeviceRuns { // a third buyer takes the place of the one that ends first
		b.note(5, 8, sideDevice, restWindow, at(8))
	}
	if r := b.of(0, 8, at(12)); r.why != restAll || !r.until.Equal(at(15)) {
		t.Errorf("three buyers: %+v", r)
	}
	for _, m := range []float64{3, 8, 8} { // a fourth one, whose own rest ends before those two, changes nothing
		b.note(6, 8, sideDevice, restWindow, at(m))
	}
	if r := b.of(0, 8, at(12)); r.why != restAll || !r.until.Equal(at(15)) {
		t.Errorf("four buyers: %+v", r)
	}
	for i := range int64(3 * restPairs) {
		b.note(100+i, i, sideDevice, restWindow, at(12))
		b.note(100+i, i, sideDevice, restWindow, at(12))
		b.note(100+i, i, sideDevice, restWindow, at(12))
	}
	size := func(what string) {
		t.Helper()
		if runs, nodes := len(b.now.runs)+len(b.old.runs), len(b.now.nodes)+len(b.old.nodes); runs > 2*restPairs || nodes > 2*restPairs {
			t.Errorf("%s: %d pairs and %d devices remembered", what, runs, nodes)
		}
	}
	size("silent devices")
	last := int64(3*restPairs - 1)
	if r := b.of(100+last, last, at(12)); r.why != restDevice {
		t.Errorf("the newest pair: %+v", r)
	}
	old := slices.Collect(maps.Keys(b.old.runs))[0] // moves along when it is used again
	b.note(old.buyer, old.node, sideDevice, restWindow, at(13))
	if r := b.of(old.buyer, old.node, at(22.5)); r.why != restNot {
		t.Errorf("only one of its runs is left: %+v", r)
	}
	if r := b.of(old.buyer, old.node, at(21)); r.why != restDevice {
		t.Errorf("its runs were forgotten: %+v", r)
	}
	for i := range int64(3 * restPairs) {
		b.note(7, i, sideServed, restWindow, at(14))
	}
	size("devices that serve")
}

// A device that is silent for the whole time limit of 300 s rests after three chats too, one after the other. Three pictures or
// short chats count for ten minutes each, as ever.
func TestSilentChatsReachARest(t *testing.T) {
	var b restBook
	now := time.Now()
	for i := range restDeviceRuns {
		if r := b.of(1, 9, now); r.why != restNot {
			t.Fatalf("it rests after %d chats: %+v", i, r)
		}
		now = now.Add(300 * time.Second) // the next one begins at once
		b.note(1, 9, sideDevice, countsFor(true, 300*time.Second), now)
	}
	if r := b.of(1, 9, now); r.why != restDevice || r.minutes(now) != "10 minutes" {
		t.Errorf("after three chats: %+v", r)
	}
	if r := b.of(1, 9, now.Add(10*time.Minute)); r.why != restNot {
		t.Errorf("ten minutes later: %+v", r)
	}
	b.note(1, 9, sideDevice, restWindow, now) // it ends before the three do
	if r := b.of(1, 9, now); r.minutes(now) != "10 minutes" {
		t.Errorf("a short run ended the rest sooner: %+v", r)
	}
	for _, c := range []struct {
		chat bool
		took time.Duration
		want time.Duration
	}{{true, 300 * time.Second, 20 * time.Minute}, {true, time.Second, restWindow}, {false, 300 * time.Second, restWindow}} {
		if got := countsFor(c.chat, c.took); got != c.want {
			t.Errorf("chat %v, %v: counts for %v, want %v", c.chat, c.took, got, c.want)
		}
	}
}

// The hub counts a chat by the time it really took.
func TestRunCountsForTheTimeItTook(t *testing.T) {
	priv, trust := publisher(t)
	r := newRestRig(t, func(c *config.Config) { trust(c); c.OpenAI.ChatTimeoutSec = 1 }, "bob")
	r.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":1,"talk":1}}`)
	files := chatPkgFiles(t, priv, "talk", "1")
	if a := r.do("POST", "/v1/admin/packages", adminKey, tarBytes(files), "Content-Type", "application/x-tar"); a.status != 201 {
		t.Fatalf("upload: %d %s", a.status, a.body)
	}
	talk := fakenode.ChatModel("talk")
	talk.ManifestSHA256 = manifestSum(files)
	rests := &r.srv.mcache.rests
	job, _ := r.sealedNode(r.owner("carol"), "carol.pc", fakenode.Options{Models: []protocol.Model{talk, fakenode.DefaultModels()[0]}, Handle: silent,
		Seen: func(protocol.Run) { // five minutes ago
			rests.mu.Lock()
			defer rests.mu.Unlock()
			for _, runs := range rests.running {
				runs[0].began = runs[0].began.Add(-299 * time.Second)
			}
		}})
	for model, want := range map[string]time.Duration{"talk": 20 * time.Minute, "stub-embed": restWindow} {
		r.share("carol.pc", model)
		if a, _ := r.sealedRunTo(r.keys["bob"], model, "carol.pc", job, 100); a.status != 504 {
			t.Fatalf("%s: %d %s", model, a.status, a.body)
		}
		rests.mu.Lock()
		var got time.Duration
		for _, x := range rests.now.runs { // bob's, the only pair
			got = time.Until(slices.MaxFunc(x.device[:], time.Time.Compare))
		}
		rests.now.runs = nil
		rests.mu.Unlock()
		if got < want-10*time.Second || got > want+10*time.Second {
			t.Errorf("%s counts for %v, want %v", model, got, want)
		}
	}
}

// Two buyers who got no answer do not take a device off the market for everybody while it serves a third one.
func TestRestForEverybodyOnlyWhenNobodyIsServed(t *testing.T) {
	var b restBook
	t0 := time.Now()
	at := func(m float64) time.Time { return t0.Add(time.Duration(m * float64(time.Minute))) }
	want := func(what string, m float64, why restWhy) {
		t.Helper()
		if r := b.of(0, 8, at(m)); r.why != why {
			t.Errorf("%s: %+v, want %d", what, r, why)
		}
	}
	b.note(3, 8, sideServed, restWindow, at(0))
	for i := range restDeviceRuns {
		b.note(1, 8, sideDevice, restWindow, at(1+float64(i)))
		b.note(2, 8, sideDevice, restWindow, at(4+float64(i)))
	}
	want("a third buyer was served", 6, restNot)
	if r := b.of(1, 8, at(6)); r.why != restDevice {
		t.Errorf("one of the two: %+v", r)
	}
	want("that is ten minutes ago", 10.5, restAll)
	b.note(1, 8, sideServed, restWindow, at(10.6))
	b.note(2, 8, sideServed, restWindow, at(10.6))
	want("only the two themselves were served", 10.7, restAll)
	b.note(3, 8, sideServed, restWindow, at(10.7))
	b.note(1, 8, sideServed, restWindow, at(10.8))
	b.note(2, 8, sideServed, restWindow, at(10.8))
	want("the third one again", 10.9, restNot)
}

// The same on a hub: the device answers one buyer and is silent to two others.
func TestDeviceThatServesOthersStaysOnTheMarket(t *testing.T) {
	r := newRestRig(t, nil, "bob", "eve", "frank", "dan")
	var silent atomic.Bool
	job, _ := r.sealedNode(r.owner("carol"), "carol.tv", fakenode.Options{Seen: func(protocol.Run) {
		if silent.Load() {
			time.Sleep(1500 * time.Millisecond) // longer than the hub waits
		}
	}})
	r.jobs["carol.tv"] = job
	r.share("carol.tv", "stub-embed")
	if a, _ := r.good("frank", "carol.tv"); a.status != 200 {
		t.Fatalf("frank: %d %s", a.status, a.body)
	}
	silent.Store(true)
	for _, who := range []string{"bob", "eve"} {
		for range restDeviceRuns {
			if a, _ := r.good(who, "carol.tv"); a.status != 504 {
				t.Fatalf("%s: %d %s", who, a.status, a.body)
			}
		}
	}
	for who, want := range map[string]string{"bob": "429 rate_limited", "eve": "429 rate_limited", "frank": "carol.tv", "dan": "carol.tv"} {
		if got := r.listed(who); got != want {
			t.Errorf("%s: %q, want %q", who, got, want)
		}
	}
	if rows := r.srv.marketRows(); len(rows) != 1 {
		t.Errorf("the public market: %+v", rows)
	}
}

// Of requests that a buyer sends at once, those that only wait behind the first do not count against the device.
func TestRunsBehindTheBuyersOwnDoNotCount(t *testing.T) {
	r := newRestRig(t, nil, "bob")
	r.device(r.owner("carol"), "carol.tv", false, fakenode.Options{Handle: silent})
	r.listed("bob")
	run := func() {
		if a, _ := r.sealedRunOnly(r.keys["bob"], "stub-embed", "carol.tv", r.jobs["carol.tv"], 100); a.status != 504 {
			t.Errorf("%d %s", a.status, a.body)
		}
	}
	for i := range restDeviceRuns {
		if got := r.listed("bob"); got != "carol.tv" {
			t.Fatalf("after %d times two runs at once: %q", i, got)
		}
		var wg sync.WaitGroup
		before := r.hits["carol.tv"].Load()
		wg.Go(run)
		eventually(t, "the first one is there", func() bool { return r.hits["carol.tv"].Load() > before })
		wg.Go(run)
		wg.Wait()
	}
	if got := r.listed("bob"); got != "429 rate_limited" {
		t.Errorf("the first of each two counts: %q", got)
	}
	if n := len(r.srv.mcache.rests.running); n != 0 {
		t.Errorf("%d pairs still have a run on its way", n)
	}
}

func TestTimeBehindOtherRuns(t *testing.T) {
	var b restBook
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	first, second, other := b.begin(1, 9, at(0)), b.begin(1, 9, at(10)), b.begin(2, 9, at(10))
	want := func(what string, r *restRun, s int, want bool) {
		t.Helper()
		if got := b.waited(r, at(s)); got != want {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	want("the first one", first, 60, false)
	want("the second while the first runs", second, 60, true)
	want("another buyer's", other, 60, false)
	b.end(first, at(60))
	want("50 of 90 seconds", second, 100, true)
	want("50 of 110 seconds", second, 120, false)

	for _, c := range []struct {
		status int
		f      *apierr.Failure
		want   bool
	}{{200, nil, false}, {504, nil, true}, {408, nil, true}, {500, nil, false}, {0, apierr.Fail(apierr.Timeout, ""), true}, {0, apierr.Fail(apierr.Unavailable, ""), false}} {
		if got := timedOut(routed{status: c.status}, c.f); got != c.want {
			t.Errorf("timed out, %d %v: %v", c.status, c.f, got)
		}
	}
}
