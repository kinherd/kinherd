// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ecdh"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/store"
)

// Prices in credits mode: what a device asks, what a key was told, what it pays (shown.go).

// priceHub is a hub in credits mode with one device of carol's, shared for credits, and bob who uses it.
type priceHub struct {
	*env
	l      *marketLedger
	bob    int64
	app    string // bob's key
	lister string // carol's key, which may change her listings
	node   string
	job    *ecdh.PrivateKey
	table  int
}

func newPriceHub(t *testing.T, suggested string, mut func(*config.Config)) *priceHub {
	t.Helper()
	e, l := marketCreditsEnv(t, func(c *config.Config) {
		c.DefaultRatePerMinute, c.Sealing.RatePerSec, c.Sealing.NodeRatePerSec = 1_000_000, 0, 0
		if mut != nil {
			mut(c)
		}
	})
	h := &priceHub{env: e, l: l, bob: e.owner("bob"), node: "carol.tv"}
	carol := e.owner("carol")
	h.app, h.lister = e.ownerKey("bob-app", "client", h.bob), e.ownerKey("carol-app", "client", carol, ScopeListingsWrite)
	h.suggest(suggested)
	h.job, _ = e.sealedNode(carol, h.node, fakenode.Options{})
	h.share(h.node, "stub-embed")
	e.grant(h.bob, "100000")
	return h
}

// suggest pushes a table with another price.
func (h *priceHub) suggest(price string) {
	h.t.Helper()
	h.table++
	h.pushTable(fmt.Sprintf(`{"version":"s%d","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":%s}}`, h.table, price))
}

// tell lists the job keys for app: "10 40 100" (the prices of the one device), "free", "nothing" or the refusal.
func (h *priceHub) tell(app, query string, hdr ...string) string {
	h.t.Helper()
	r := h.do("GET", "/v1/sealing/keys?model=stub-embed"+query, app, nil, hdr...)
	if r.status != 200 {
		return fmt.Sprint(r.status, " ", errCode(h.t, r))
	}
	var out struct {
		Keys []struct {
			Price struct {
				Own, Shared bool
				Credits     credits.Prices
			}
		}
	}
	if err := json.Unmarshal(r.body, &out); err != nil || len(out.Keys) > 1 {
		h.t.Fatalf("%v %s", err, r.body)
	}
	if len(out.Keys) == 0 {
		return "nothing"
	}
	p := out.Keys[0].Price
	if p.Own || p.Shared {
		return "free"
	}
	return fmt.Sprint(p.Credits[credits.SizeS], " ", p.Credits[credits.SizeM], " ", p.Credits[credits.SizeL])
}

// Body sizes of the three classes.
var bodyOf = map[credits.SizeClass]int{credits.SizeS: 100, credits.SizeM: envelopeOver(credits.SmallMax), credits.SizeL: envelopeOver(credits.MediumMax)}

// pay runs a request on the device without fetching the keys first: the credits it cost, or the refusal.
func (h *priceHub) pay(app string, c credits.SizeClass, hdr ...string) string {
	h.t.Helper()
	r, a := h.sealedRunOnly(app, "stub-embed", h.node, h.job, bodyOf[c], hdr...)
	if r.status != 200 {
		return fmt.Sprint(r.status, " ", errCode(h.t, r))
	}
	return fmt.Sprint(a["charged"])
}

// ask sets the device's price for a small request.
func (h *priceHub) ask(price string) {
	h.t.Helper()
	p, err := credits.Parse(price)
	if err != nil {
		h.t.Fatal(err)
	}
	h.list(h.node, "stub-embed", p, store.VisibilityMarket)
}

// limit gives bob's key a limit, or takes it away ("").
func (h *priceHub) limit(most string) {
	h.t.Helper()
	body := `{"clearMaxPrice":true}`
	if most != "" {
		body = `{"maxPrice":` + most + `}`
	}
	if r := h.do("PATCH", fmt.Sprintf("/v1/admin/keys/%d", keyIDOf(h.t, h.env, "bob-app")), adminKey, []byte(body)); r.status != 200 {
		h.t.Fatalf("limit: %d %s", r.status, r.body)
	}
}

func (h *priceHub) want(what, got, want string) {
	h.t.Helper()
	if got != want {
		h.t.Errorf("%s: %s, want %s", what, got, want)
	}
}

// later makes everything a key was told d older.
func (h *priceHub) later(d time.Duration) {
	m := &h.srv.mcache
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.shown {
		e.at, e.until, e.free = e.at.Add(-d), e.until.Add(-d), e.free.Add(-d)
		m.shown[k] = e
	}
}

// forget is a restart of the hub, as far as prices go.
func (h *priceHub) forget() {
	h.srv.mcache.mu.Lock()
	h.srv.mcache.shown = nil
	h.srv.mcache.mu.Unlock()
}

// A table with a higher price does not raise what a key was just told.
func TestToldPriceOutlivesTheTable(t *testing.T) {
	h := newPriceHub(t, "2", nil)
	h.want("no list yet", h.pay(h.app, "S"), "409 job_key_unknown")
	h.want("list", h.tell(h.app, ""), "2 8 32")
	h.suggest("5")
	for c, p := range map[credits.SizeClass]string{"S": "2", "M": "8", "L": "32"} {
		h.want("after the raise, "+string(c), h.pay(h.app, c), p)
	}
	h.want("new list", h.tell(h.app, ""), "5 20 80")
	h.want("another program with the same key", h.pay(h.app, "S"), "2")
	h.later(15 * time.Minute)
	h.want("15 minutes later", h.pay(h.app, "S"), "5")
	h.suggest("3")
	h.want("a lower table", h.pay(h.app, "S"), "3")
	h.suggest("6")
	h.later(15 * time.Minute)
	h.want("raised, and told long ago", h.pay(h.app, "S"), "409 job_key_unknown")
	h.want("new list", h.tell(h.app, ""), "6 24 96")
	h.want("run", h.pay(h.app, "S"), "6")
	h.suggest("7")
	h.forget()
	h.want("the hub forgot", h.pay(h.app, "S"), "409 job_key_unknown")
	h.want("new list", h.tell(h.app, ""), "7 28 100")
	h.want("run", h.pay(h.app, "S"), "7")
	if holds, settles, releases := h.l.counts(); holds != 8 || settles != 8 || releases != 0 {
		t.Errorf("%d holds, %d settled, %d released", holds, settles, releases)
	}
	h.creditsOK()
}

// Every device asks its own price: in the key list, in the order of the cheapest, against its owner's earn cap and in
// the ledger.
func TestEachDeviceHasItsPrice(t *testing.T) {
	h := newPriceHub(t, "10", func(c *config.Config) { c.Market.MaxEarnPerDay, c.Market.PairSharePercent = 15, 100 })
	h.srv.setLedger(h.st) // with the real caps
	dan := h.owner("dan")
	job, _ := h.sealedNode(dan, "dan.pc", fakenode.Options{})
	h.sealedNode(h.owner("eve"), "eve.pc", fakenode.Options{})
	h.list("carol.tv", "stub-embed", 9*credits.Unit, store.VisibilityMarket)
	h.list("dan.pc", "stub-embed", 4_500_000, store.VisibilityMarket)
	h.list("eve.pc", "stub-embed", 16*credits.Unit, store.VisibilityMarket) // more than an owner may earn in a day
	r := h.do("GET", "/v1/sealing/keys?model=stub-embed", h.app, nil, "X-Routing", "cheapest")
	var out struct{ Keys []keyBundle }
	if json.Unmarshal(r.body, &out) != nil || len(out.Keys) != 2 || fmt.Sprint(out.Keys[0].Price, out.Keys[1].Price) != "map[credits:map[L:72 M:18 S:4.5]] map[credits:map[L:100 M:36 S:9]]" {
		t.Errorf("list: %s", r.body)
	}
	before := h.balance(h.bob)
	h.want("carol", h.pay(h.app, "S"), "9")
	h.node, h.job = "dan.pc", job
	h.want("dan", h.pay(h.app, "S"), "4.5")
	if paid := before - h.balance(h.bob); paid != 13_500_000 {
		t.Errorf("bob paid %s", paid)
	}
	if got := h.balance(dan); got != 3_825_000 { // 85 %
		t.Errorf("dan got %s", got)
	}
	h.creditsOK()
}

// An owner raises the price from 10 to 12 right after the list: whatever the key's limit, the run costs 10. After 15
// minutes the key pays 12 only when its limit allows it.
func TestRaiseAfterTheList(t *testing.T) {
	for _, limit := range []string{"", "11", "50"} {
		t.Run("limit "+limit, func(t *testing.T) {
			h := newPriceHub(t, "10", nil)
			h.ask("10")
			h.limit(limit)
			h.want("list", h.tell(h.app, ""), "10 40 100")
			h.ask("12")
			h.want("run", h.pay(h.app, "S"), "10")
			after, why := "12 48 100", "" // the list after the raise, and the reason when there is none
			if limit != "50" {
				after, why = "402 max_price_exceeded", "stub-embed costs 12 credits per request (size S) on the cheapest shared device, more than "
				if limit == "" {
					why += "the suggested price of 10; to allow more, set a limit for this key"
				} else {
					why += "your limit of 11"
				}
			}
			h.want("list after the raise", h.tell(h.app, ""), after)
			h.want("run on the older list", h.pay(h.app, "S"), "10")
			h.later(16 * time.Minute)
			if limit == "50" {
				h.want("16 minutes later", h.pay(h.app, "S"), "12")
			} else {
				h.want("16 minutes later", h.pay(h.app, "S"), "409 job_key_unknown")
			}
			h.want("list", h.tell(h.app, ""), after)
			if r := h.do("GET", "/v1/sealing/keys?model=stub-embed", h.app, nil); !strings.Contains(string(r.body), why) {
				t.Errorf("the list says %s, want %q", r.body, why)
			}
			for _, path := range []string{"/v1/models", "/v1/models/stub-embed"} {
				if r := h.do("GET", path, h.app, nil); r.status != 200 || !strings.Contains(string(r.body), `"stub-embed"`) {
					t.Errorf("%s of a key for which the model is too dear: %d %s", path, r.status, r.body)
				}
			}
			h.creditsOK()
		})
	}
}

// A lower price counts at once. What one key was told says nothing about another one; two programs that share a key
// both pay the lower of two prices they were told.
func TestToldPerKey(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	other := h.ownerKey("bob-other", "client", h.bob)
	h.ask("8")
	h.want("list", h.tell(h.app, ""), "8 32 100")
	h.ask("6")
	h.want("lower", h.pay(h.app, "S"), "6")
	h.ask("9")
	h.want("the other key", h.pay(other, "S"), "409 job_key_unknown")
	h.want("its list", h.tell(other, ""), "9 36 100")
	h.want("its run", h.pay(other, "S"), "9")
	h.want("the first key", h.pay(h.app, "S"), "8")
	h.later(10 * time.Minute)
	h.want("a second program lists", h.tell(h.app, ""), "9 36 100")
	h.want("the first one runs", h.pay(h.app, "S"), "8")
	h.later(6 * time.Minute)
	h.want("when its list is too old", h.pay(h.app, "S"), "9")
	h.creditsOK()
}

// Who allows what: nothing said is the suggested price of the size, a header says yes to more, and a key's limit cannot
// be raised by the program.
func TestPriceLimits(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.ask("100")
	const more, far = "X-Max-Price", "100"
	h.want("nothing said", h.tell(h.app, ""), "402 max_price_exceeded")
	h.want("header 100", h.tell(h.app, "", more, far), "100 100 100")
	h.want("run, header 100", h.pay(h.app, "S", more, far), "100")
	h.want("run, nothing said", h.pay(h.app, "S"), "402 max_price_exceeded")
	h.want("run, header 99", h.pay(h.app, "S", more, "99"), "402 max_price_exceeded")
	h.limit("10")
	h.want("limit 10, header 100", h.tell(h.app, "", more, far), "402 max_price_exceeded")
	h.want("limit 10, header 100, run", h.pay(h.app, "S", more, far), "402 max_price_exceeded")
	h.ask("10")
	h.want("at the limit", h.pay(h.app, "S", more, far), "10")
	h.want("a lower header", h.pay(h.app, "S", more, "9.99"), "402 max_price_exceeded")
	h.want("medium", h.pay(h.app, "M", more, far), "402 max_price_exceeded")
	if holds, _, releases := h.l.counts(); holds != 2 || releases != 0 {
		t.Errorf("%d holds, %d released: a refused run held something", holds, releases)
	}
	r := h.do("POST", "/v1/route", h.app, []byte(`{"model":"stub-embed","maxPrice":9}`))
	if r.status != 402 || errCode(t, r) != "max_price_exceeded" {
		t.Errorf("route: %d %s", r.status, r.body)
	}
	h.limit("0")
	h.want("limit 0", h.tell(h.app, "", more, far), "402 max_price_exceeded")
	h.creditsOK()
}

// The list is for the size of the request to come: at 12 a small and a medium request cost more than suggested, a large
// one meets the cap for both prices.
func TestListForASize(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.ask("12")
	const list = "12 48 100"
	for query, want := range map[string]string{
		"": "402 max_price_exceeded", "&bytes=": "402 max_price_exceeded", "&bytes=x": "402 max_price_exceeded", "&bytes=-5": "402 max_price_exceeded",
		"&bytes=65536": "402 max_price_exceeded", "&bytes=65537": "402 max_price_exceeded", "&bytes=1048576": "402 max_price_exceeded",
		"&bytes=1048577": list, "&bytes=99999999999999999999": list,
	} {
		h.want("list "+query, h.tell(h.app, query), want)
	}
	h.want("small", h.pay(h.app, "S"), "402 max_price_exceeded")
	r, _ := h.sealedRunOnly(h.app, "stub-embed", h.node, h.job, bodyOf["M"])
	if want := "stub-embed costs 48 credits per request (size M) on node " + h.aliasOf(h.node) + ", more than the suggested price of 40; to allow more, set a limit for this key"; r.status != 402 || !strings.Contains(string(r.body), want) {
		t.Errorf("medium: %d %s", r.status, r.body)
	}
	h.want("large", h.pay(h.app, "L"), "100")
	h.want("medium with a limit", h.pay(h.app, "M", "X-Max-Price", "48"), "48")

	// What the balance covers counts for the size too.
	poor := h.owner("poor")
	key := h.ownerKey("poor-app", "client", poor)
	h.grant(poor, "20")
	h.ask("9")
	h.want("small", h.tell(key, ""), "9 36 100")
	r = h.do("GET", "/v1/sealing/keys?model=stub-embed&bytes=200000", key, nil)
	if r.status != 402 || !strings.Contains(string(r.body), "stub-embed costs 36 credits per request (size M) on the cheapest shared device and you have 20 available") {
		t.Errorf("medium with 20 credits: %d %s", r.status, r.body)
	}
	h.creditsOK()
}

// groupHub is a priceHub whose device also belongs to a trusted group with the buyer.
func newGroupHub(t *testing.T) (h *priceHub, shareModels func(string)) {
	t.Helper()
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Groups.Enabled = true
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice = 1, 100
		c.DefaultRatePerMinute, c.Sealing.RatePerSec, c.Sealing.NodeRatePerSec = 1_000_000, 0, 0
	})
	h = &priceHub{env: e, l: installMarketLedger(e), node: "carol.pi"}
	h.suggest("10")
	carol, bob := e.acctBrowser(), e.acctBrowser()
	carol.register(newAuthenticator(), "carol", "")
	bob.register(newAuthenticator(), "bob", "")
	users, err := e.st.Users()
	if err != nil {
		t.Fatal(err)
	}
	owner := map[string]int64{}
	for _, u := range users {
		owner[u.Handle] = u.Owner
	}
	h.bob = owner["bob"]
	job, keyID := e.sealedNode(owner["carol"], h.node, fakenode.Options{})
	h.job = job
	h.share(h.node, "stub-embed")
	h.lister = e.ownerKey("carol-app", "client", owner["carol"], ScopeListingsWrite)
	_, h.app, err = e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "bob-app", Kind: store.KindClient, Owner: h.bob, Scopes: []string{"*"},
		Reach: store.ReachMarket, Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	e.grant(h.bob, "1000000")
	token := carol.csrf("/account/groups")
	carol.form("/account/groups/create", token, url.Values{"name": {"Family"}})
	gs, err := e.st.GroupsOf(owner["carol"])
	if err != nil || len(gs) != 1 {
		t.Fatalf("group: %v %v", gs, err)
	}
	gid := itoa64(gs[0].ID)
	carol.form("/account/groups/invite", token, url.Values{"group": {gid}, "handle": {"bob"}})
	bob.form("/account/groups/join", bob.csrf("/account/groups"), url.Values{"group": {gid}})
	return h, func(models string) {
		t.Helper()
		if r, body := carol.form("/account/groups/share", token, url.Values{"group": {gid}, "key": {itoa64(keyID)}, "models": {models}}); r.StatusCode >= 400 {
			t.Fatalf("share: %d %s", r.StatusCode, body)
		}
	}
}

// A group share of one model ends while another stays, so the device keeps its name and its job key. Who was told it is
// free never pays for it on that word: it is not for sale to that key for 15 minutes.
func TestToldFreeIsNotCharged(t *testing.T) {
	h, share := newGroupHub(t)
	other := h.ownerKey("bob-other", "client", h.bob)
	share("stub-embed,another")
	h.want("shared", h.tell(h.app, ""), "free")
	h.want("shared", h.pay(h.app, "S"), "0")
	before := h.balance(h.bob)
	share("another")
	for range 2 {
		r, _ := h.sealedRunOnly(h.app, "stub-embed", h.node, h.job, 100)
		if r.status != 409 || errCode(t, r) != "job_key_unknown" || !strings.Contains(string(r.body), "node carol.pi was free for this key until a moment ago") {
			t.Errorf("the old list: %d %s", r.status, r.body)
		}
		h.want("list", h.tell(h.app, ""), "nothing")
		h.later(7 * time.Minute)
	}
	if r := h.do("GET", "/v1/models", h.app, nil); !strings.Contains(string(r.body), `"stub-embed"`) {
		t.Errorf("the model is gone: %s", r.body)
	}
	if holds, _, _ := h.l.counts(); holds != 0 || h.balance(h.bob) != before {
		t.Errorf("%d holds, balance %s of %s", holds, h.balance(h.bob), before)
	}
	h.want("a key that was told nothing", h.tell(other, ""), "10 40 100")
	h.later(time.Minute)
	h.want("15 minutes later", h.pay(h.app, "S"), "409 job_key_unknown")
	h.want("list", h.tell(h.app, ""), "10 40 100")
	h.want("run", h.pay(h.app, "S"), "10")
	share("stub-embed,another")
	h.want("shared again", h.pay(h.app, "S"), "0")
	h.creditsOK()
}

// Random histories of one device and two keys, with free spells: no sealed run costs more than anything the key was
// told in the last 15 minutes, or than the device asks now, and it is refused only when the key was told too little.
func TestToldPricesRandom(t *testing.T) {
	sizes := credits.SizeClasses
	paid, refused := 0, 0
	for seed := range uint64(3000) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		s := &Server{}
		now := time.Unix(1_800_000_000, 0)
		type told struct {
			at     time.Time
			prices credits.Prices // nil: free
		}
		hist := map[int64][]told{}
		table := credits.PriceTable{Multipliers: map[credits.SizeClass]int64{"S": 1, "M": 4, "L": 16}, Max: 100}
		o := offer{keyID: 7, tier: tierPriced, prices: table.PricesAt(10)}
		for range 120 {
			now = now.Add(time.Duration(rnd.IntN(240)) * time.Second)
			key := int64(1 + rnd.IntN(2))
			switch rnd.IntN(6) {
			case 0:
				o.prices = table.PricesAt(credits.Micro(1 + rnd.IntN(20)))
			case 1:
				if o.tier == tierShared || rnd.IntN(4) == 0 {
					o.tier = tierPriced + tierShared - o.tier
				}
			case 2, 3:
				switch {
				case o.tier == tierShared:
					hist[key] = append(hist[key], told{at: now})
				case s.toldFree(key, "m", o, now):
					continue
				default:
					hist[key] = append(hist[key], told{now, o.prices})
				}
				s.noteShownPrice(key, "m", o, now)
			default:
				if o.tier == tierShared {
					continue
				}
				c := sizes[rnd.IntN(3)]
				got, ok := s.agreedPrices(key, "m", o, c, now)
				free, last := false, told{}
				for _, x := range hist[key] {
					fresh := now.Sub(x.at) < shownFor
					if x.prices == nil {
						free = free || fresh
						continue
					}
					last = x
					if ok && fresh && got[c] > x.prices[c] {
						t.Fatalf("seed %d: pays %d, was told %d %s ago", seed, got[c], x.prices[c], now.Sub(x.at))
					}
				}
				raised := last.prices != nil && now.Sub(last.at) >= shownFor && o.prices[c] > last.prices[c]
				if ok == (free || last.prices == nil || raised) || got[c] > o.prices[c] {
					t.Fatalf("seed %d: agreed %v on %d of %d; told free %v, last %v", seed, ok, got[c], o.prices[c], free, last)
				}
				if ok {
					paid++
				} else {
					refused++
				}
			}
		}
	}
	if paid < 10_000 || refused < 10_000 {
		t.Errorf("%d paid, %d refused", paid, refused)
	}
	t.Logf("%d paid, %d refused", paid, refused)
}

// The memory is bounded: at its cap it drops what no longer counts, and starts empty when most of it still does.
func TestToldPricesAreBounded(t *testing.T) {
	s, now := &Server{}, time.Unix(1_800_000_000, 0)
	prices := credits.Prices{"S": 1, "M": 4, "L": 16}
	note := func(key int64, tier int, at time.Time) {
		s.noteShownPrice(key, "m", offer{keyID: 7, tier: tier, prices: prices}, at)
	}
	old := now.Add(-shownFor)
	for key := range int64(shownMax) {
		switch {
		case key < 10:
			note(key, tierPriced, now)
		case key < 20:
			note(key, tierShared, now)
		case key%2 == 0:
			note(key, tierPriced, old)
		default:
			note(key, tierShared, old)
		}
	}
	note(5, tierPriced, now)
	if n := len(s.mcache.shown); n != shownMax {
		t.Fatalf("a known key at the cap: %d entries", n)
	}
	note(-1, tierPriced, now)
	if n := len(s.mcache.shown); n != 21 {
		t.Fatalf("one more entry: %d left, want the 20 that count and the new one", n)
	}
	for key := range int64(shownMax - 20) {
		note(1000+key, tierPriced, now)
	}
	if n := len(s.mcache.shown); n != 1 {
		t.Fatalf("all of them count: %d left, want the new one", n)
	}
	if _, ok := s.agreedPrices(5, "m", offer{keyID: 7, prices: prices}, "S", now); ok {
		t.Error("a forgotten price is still good")
	}
}
