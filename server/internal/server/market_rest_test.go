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
	if !private {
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
		b.now.runs[k] = x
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

func textModelAs(id string) []protocol.Model {
	m := textModel()
	m[0].ID = id
	return m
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
	} {
		t.Run(name, func(t *testing.T) {
			f := newFriends(t)
			f.device(f.alice, "alice.pc", true, fakenode.Options{Handle: bad.handle})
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
		})
	}
}

// friends is a restRig in which alice is in a group of bob.
type friends struct {
	*restRig
	alice, bob, group int64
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
	f := &friends{restRig: &restRig{env: e, keys: map[string]string{}, jobs: map[string]*ecdh.PrivateKey{}, hits: map[string]*atomic.Int64{}}}
	for _, h := range []string{"alice", "bob"} {
		e.acctBrowser().register(newAuthenticator(), h, "")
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
		{"served", routed{status: 200}, nil, true, sideNobody},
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

// The memory has a fixed size and its window moves.
func TestRestBook(t *testing.T) {
	var b restBook
	t0 := time.Now()
	at := func(m float64) time.Time { return t0.Add(time.Duration(m * float64(time.Minute))) }
	for i := range restBuyerRuns {
		b.note(1, 9, sideBuyer, at(float64(i)))
	}
	if r := b.of(1, 9, at(9.5)); r.why != restBuyer || !r.until.Equal(at(10)) || r.minutes(at(9.5)) != "1 minute" || r.minutes(at(6.5)) != "4 minutes" {
		t.Errorf("five runs: %+v", r)
	}
	if r := b.of(1, 9, at(10)); r.why != restNot {
		t.Errorf("the first one is ten minutes old: %+v", r)
	}
	b.note(1, 9, sideBuyer, at(10))
	if r := b.of(1, 9, at(10)); !r.until.Equal(at(11)) {
		t.Errorf("again five in ten minutes: %+v", r)
	}
	for i := range int64(3 * restPairs) {
		for range restBuyerRuns {
			b.note(100+i, i, sideBuyer, at(12))
		}
	}
	if n := len(b.now.runs) + len(b.old.runs); n > 2*restPairs {
		t.Errorf("%d remembered", n)
	}
	last := int64(3*restPairs - 1)
	if r := b.of(100+last, last, at(12)); r.why != restBuyer {
		t.Errorf("the newest pair: %+v", r)
	}
	old := slices.Collect(maps.Keys(b.old.runs))[0] // moves along when it is used again
	b.note(old.buyer, old.node, sideBuyer, at(13))
	if r := b.of(old.buyer, old.node, at(22.5)); r.why != restNot {
		t.Errorf("only one of its runs is left: %+v", r)
	}
	if r := b.of(old.buyer, old.node, at(21)); r.why != restBuyer {
		t.Errorf("its runs were forgotten: %+v", r)
	}
}
