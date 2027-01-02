// SPDX-License-Identifier: Apache-2.0

package server

import (
	"cmp"
	"crypto/ecdh"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"regexp"
	"strings"
	"sync"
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

// key makes another key for bob; shared: it may use devices shared in a group.
func (h *priceHub) key(name string, shared bool) string {
	h.t.Helper()
	_, secret, err := h.st.CreateKey(h.cfg.KeyPepper, store.NewKey{Name: name, Kind: store.KindClient, Owner: h.bob, Scopes: []string{"*"},
		Reach: store.ReachMarket, Shared: shared})
	if err != nil {
		h.t.Fatal(err)
	}
	return secret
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

// put changes the device's listing with its owner's key; fields is JSON.
func (h *priceHub) put(fields string) resp {
	h.t.Helper()
	return h.do("PUT", "/v1/listings", h.lister, []byte(`{"node":"`+h.node+`","model":"stub-embed",`+fields+`}`))
}

// ask sets the device's price for a small request.
func (h *priceHub) ask(price string) {
	h.t.Helper()
	if r := h.put(`"price":` + price); r.status != 200 {
		h.t.Fatalf("price %s: %d %s", price, r.status, r.body)
	}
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
		e.free = e.free.Add(-d)
		for i := range e.told {
			e.told[i].until = e.told[i].until.Add(-d)
		}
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
	r := h.do("GET", "/v1/sealing/keys?model=stub-embed", h.app, nil, "X-Routing", "cheapest", "X-Max-Price", "100")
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
	other := h.key("bob-other", false)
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

// A table with a lower suggestion does not refuse a run at a price the key was just told. A limit of the key's own, or a
// header, counts as it is.
func TestToldPriceOutlivesALowerSuggestion(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.ask("10")
	h.want("list", h.tell(h.app, ""), "10 40 100")
	h.suggest("5")
	h.want("small", h.pay(h.app, "S"), "10")
	h.want("medium", h.pay(h.app, "M"), "40")
	h.want("a header", h.pay(h.app, "S", "X-Max-Price", "9"), "402 max_price_exceeded")
	h.limit("9")
	h.want("a limit", h.pay(h.app, "S"), "402 max_price_exceeded")
	h.limit("")
	h.want("new list", h.tell(h.app, ""), "402 max_price_exceeded")
	h.want("the older list", h.pay(h.app, "S"), "10")
	h.want("another program lists with a header", h.tell(h.app, "", "X-Max-Price", "50"), "10 40 100")
	h.want("the older list still", h.pay(h.app, "S"), "10")
	h.later(15 * time.Minute)
	h.want("15 minutes later", h.pay(h.app, "S"), "402 max_price_exceeded")
	h.ask("12")
	h.want("a list with a header", h.tell(h.app, "", "X-Max-Price", "50"), "12 48 100")
	h.want("a run without it", h.pay(h.app, "S"), "402 max_price_exceeded")
	h.forget() // the suggestion of then ends with its list, also when no other list came since
	h.ask("10")
	h.suggest("10")
	h.want("a list under the old table", h.tell(h.app, ""), "10 40 100")
	h.suggest("5")
	h.later(15 * time.Minute)
	h.want("15 minutes later, no other list", h.pay(h.app, "S"), "402 max_price_exceeded")
	h.creditsOK()
}

// Each price a key was told counts for its own 15 minutes, also when others were told meanwhile.
func TestEachToldPriceHasItsTime(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.limit("100")
	h.ask("4")
	h.want("list", h.tell(h.app, ""), "4 16 64")
	h.later(14 * time.Minute)
	h.ask("10")
	h.want("14:00, list", h.tell(h.app, ""), "10 40 100")
	h.later(50 * time.Second)
	h.ask("12")
	h.want("14:50, list", h.tell(h.app, ""), "12 48 100")
	h.want("14:50, run", h.pay(h.app, "S"), "4")
	h.later(30 * time.Second)
	h.want("15:20, run", h.pay(h.app, "S"), "10")
	h.later(13 * time.Minute)
	h.want("28:20, run", h.pay(h.app, "S"), "10")
	h.later(time.Minute)
	h.want("29:20, run", h.pay(h.app, "S"), "12")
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

// No price lets plaintext onto another account's device, so the answer is the same whatever the key may pay.
func TestPlaintextToADearDevice(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.ask("12")
	for _, limit := range []string{"", "5", "50"} {
		h.limit(limit)
		if r, _ := h.run(h.app); r.status != 412 || errCode(t, r) != "sealing_required" {
			t.Errorf("limit %q: %d %s", limit, r.status, r.body)
		}
	}
	h.limit("")
	h.want("the list", h.tell(h.app, ""), "402 max_price_exceeded")
	r := h.do("POST", "/v1/route", h.app, []byte(`{"model":"stub-embed"}`))
	if r.status != 402 || errCode(t, r) != "max_price_exceeded" {
		t.Errorf("route: %d %s", r.status, r.body)
	}
	h.sealedNode(h.bob, "bob.mac", fakenode.Options{})
	if r, a := h.run(h.app); r.status != 200 || a.ServedBy != "bob.mac" || a.Charged != 0 {
		t.Errorf("with an own device: %d %s", r.status, r.body)
	}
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

// What an owner may ask: nothing, the suggested price, or a price within the bounds with at most two digits that count.
func TestOwnerSetsThePrice(t *testing.T) {
	h := newPriceHub(t, "1.25", nil)
	h.limit("100")
	h.want("nothing set", h.tell(h.app, ""), "1.25 5 20")
	for price, list := range map[string]string{"12": "12 48 100", "4.5": "4.5 18 72", "100": "100 100 100", "1.25": "1.25 5 20", "1": "1 4 16", "0": "1.25 5 20"} {
		h.ask(price)
		h.want("at "+price, h.tell(h.app, ""), list)
	}
	h.ask("4.5")
	for _, price := range []string{"0.5", "101", "7.31", "-1", "1.26"} {
		r := h.put(`"price":` + price)
		if r.status != 400 || !strings.Contains(string(r.body), "price: 1 to 100 credits for a small request of stub-embed, with at most two digits that count, such as 12 or 4.5 (suggested: 1.25)") {
			t.Errorf("price %s: %d %s", price, r.status, r.body)
		}
	}
	h.want("after the refusals", h.tell(h.app, ""), "4.5 18 72")
	if r := h.put(`"pricePerSecond":3`); r.status != 200 || !strings.Contains(string(r.body), `"price":4.5,"pricePerSecond":0`) {
		t.Errorf("a price per second: %d %s", r.status, r.body)
	}

	// The owner's view names the suggestion and the bounds. Without a latency source: it comes from the price list.
	var own struct {
		Listings []struct {
			Price      credits.Micro
			Suggestion struct {
				Price, Low, High, PlatformMin, PlatformMax credits.Micro
				LatencySource, Explanation                 string
			}
		}
	}
	r := h.do("GET", "/v1/listings", h.lister, nil)
	if json.Unmarshal(r.body, &own) != nil || len(own.Listings) != 1 || fmt.Sprintf("%+v", own.Listings[0]) !=
		"{Price:4.5 Suggestion:{Price:1.25 Low:1.25 High:1.25 PlatformMin:1 PlatformMax:100 LatencySource: Explanation:the price list of this hub}}" {
		t.Errorf("own listings: %s", r.body)
	}
	// The public market has the prices owners ask.
	h.sealedNode(h.owner("dan"), "dan.pc", fakenode.Options{})
	h.share("dan.pc", "stub-embed")
	if rows := h.srv.marketRows(); len(rows) != 1 || rows[0].Listings != 2 || rows[0].MinPrice != 1_250_000 || rows[0].MaxPrice != 4_500_000 || rows[0].MedianPrice != 2_875_000 {
		t.Errorf("market: %+v", rows)
	}
}

// The owner's price is what a small request costs, also when the table multiplies S.
func TestPriceOfASmallRequest(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.limit("100")
	h.pushTable(`{"version":"double","sizeMultipliers":{"S":2,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":10}}`)
	h.want("nothing set", h.tell(h.app, ""), "20 40 100")
	if r := h.do("GET", "/v1/listings", h.lister, nil); !strings.Contains(string(r.body), `"suggestion":{"price":20,"low":20,"high":20,`) {
		t.Errorf("suggestion: %s", r.body)
	}
	if r := h.put(`"price":101`); r.status != 400 || !strings.Contains(string(r.body), "(suggested: 20)") {
		t.Errorf("101: %d %s", r.status, r.body)
	}
	for _, x := range [][2]string{{"20", "20 40 100"}, {"12", "12 24 96"}, {"1", "1 2 8"}, {"100", "100 100 100"}} {
		h.ask(x[0])
		h.want("at "+x[0], h.tell(h.app, ""), x[1])
	}
	if rows := h.srv.marketRows(); len(rows) != 1 || rows[0].MinPrice != 100*credits.Unit {
		t.Errorf("market: %+v", rows)
	}
	h.ask("12")
	h.later(15 * time.Minute)
	h.want("new list", h.tell(h.app, ""), "12 24 96")
	h.want("run", h.pay(h.app, "S"), "12")
	h.creditsOK()
}

// Bounds the operator lowers later: the nearest allowed price counts, the owner's own stays, and the switch still works.
func TestBoundsChangeLater(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.limit("100")
	h.ask("70")
	h.srv.cfg.Market.MaxPrice = 50
	h.want("above the new maximum", h.tell(h.app, ""), "50 100 100")
	h.want("run", h.pay(h.app, "S"), "50")
	for _, fields := range []string{`"enabled":false`, `"enabled":true`, `"visibility":"private"`, `"visibility":"market","price":70`} {
		if r := h.put(fields); r.status != 200 || !strings.Contains(string(r.body), `"price":70,`) {
			t.Errorf("%s: %d %s", fields, r.status, r.body)
		}
	}
	if r := h.put(`"price":60`); r.status != 400 || !strings.Contains(string(r.body), "price: 1 to 50 credits") {
		t.Errorf("60 of 50: %d %s", r.status, r.body)
	}
	h.want("switched on again", h.tell(h.app, ""), "50 100 100")
	h.srv.cfg.Market.ModelLimits = map[string]config.PriceLimit{"stub-embed": {Min: 10, Max: 10}}
	h.want("a fixed price", h.tell(h.app, ""), "10 40 100")
	if r := h.put(`"price":60`); r.status != 400 || !strings.Contains(string(r.body), "price: this hub fixes a small request of stub-embed at 10 credits") {
		t.Errorf("60 where 10 is fixed: %d %s", r.status, r.body)
	}
	h.srv.cfg.Market.ModelLimits = map[string]config.PriceLimit{"stub-embed": {Min: 80, Max: 90}}
	h.want("below the new minimum", h.tell(h.app, ""), "80 100 100")
	h.srv.cfg.Market.ModelLimits = map[string]config.PriceLimit{"stub-embed": {Min: 200, Max: 500}}
	h.want("bounds above the table's cap", h.tell(h.app, ""), "100 100 100")
}

// A price that the hub stored before it had credits and that no owner could set now gives way to the suggested one when the
// device goes on the market without a word about its price. One that an owner can set, or that is above the highest, stays.
func TestPriceFromBeforeCredits(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.limit("100")
	for _, c := range []struct {
		stored credits.Micro
		price  string
		list   string
	}{
		{7_514, "0", "10 40 100"}, {100, "0", "10 40 100"}, {7_514_000, "0", "10 40 100"},
		{10 * credits.Unit, "10", "10 40 100"}, {4_500_000, "4.5", "4.5 18 72"}, {credits.Unit, "1", "1 4 16"}, {120 * credits.Unit, "120", "100 100 100"},
	} {
		for _, share := range []string{`"visibility":"market"`, `"visibility":"market","enabled":true`,
			`"visibility":"market","enabled":true,"price":` + c.stored.String()} { // the app before 0.3.8 sends back the number it showed
			h.list(h.node, "stub-embed", c.stored, store.VisibilityPrivate)
			for _, body := range []string{share, strings.Split(share, `,"price"`)[0]} { // the second time it is shared already
				if r := h.put(body); r.status != 200 || !strings.Contains(string(r.body), `"price":`+c.price+`,`) {
					t.Errorf("%s: %d %s", c.stored, r.status, r.body)
				}
			}
			h.forget()
			h.want(c.stored.String(), h.tell(h.app, ""), c.list)
		}
	}
	// One that is on the market already, and a paused one that goes on again.
	for _, on := range []string{`"enabled":true`, `"enabled":true,"price":0.007514`} {
		h.list(h.node, "stub-embed", 7_514, store.VisibilityMarket)
		for _, x := range [][2]string{{on, "0.007514"}, {`"enabled":false`, "0.007514"}, {on, "0"}} {
			if r := h.put(x[0]); r.status != 200 || !strings.Contains(string(r.body), `"price":`+x[1]+`,`) {
				t.Errorf("%s: %d %s", x[0], r.status, r.body)
			}
		}
	}
}

// A model that leaves the price table is not for sale; when it comes back, its owner's price counts again.
func TestModelLeavesTheTable(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.ask("7")
	h.want("list", h.tell(h.app, ""), "7 28 100")
	h.pushTable(`{"version":"without","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"big":10}}`)
	h.want("run", h.pay(h.app, "S"), "404 model_not_found")
	h.want("list", h.tell(h.app, ""), "404 model_not_found")
	if r := h.put(`"visibility":"market"`); r.status != 400 || !strings.Contains(string(r.body), "has no price in this hub's price table") {
		t.Errorf("shared without a table price: %d %s", r.status, r.body)
	}
	for _, c := range []struct {
		body   string
		status int
	}{{`"enabled":false`, 200}, {`"visibility":"market","enabled":false,"price":7`, 200}, {`"visibility":"market","enabled":true`, 400}, {`"enabled":true`, 200}} {
		if r := h.put(c.body); r.status != c.status {
			t.Errorf("on the market without a table price, %s: %d %s", c.body, r.status, r.body)
		}
	}
	h.want("run", h.pay(h.app, "S"), "404 model_not_found")
	h.list(h.node, "other", 0, store.VisibilityPrivate)
	if r := h.do("PUT", "/v1/listings", adminKey, []byte(`{"node":"`+h.node+`","model":"other","visibility":"market","enabled":false}`)); r.status != 400 {
		t.Errorf("put on the market paused, without a table price: %d %s", r.status, r.body)
	}
	if r := h.put(`"visibility":"private","price":101`); r.status != 400 || !strings.Contains(string(r.body), "such as 12 or 4.5\"") {
		t.Errorf("a price without a suggestion: %d %s", r.status, r.body)
	}
	if rows := h.srv.marketRows(); len(rows) != 0 {
		t.Errorf("market: %+v", rows)
	}
	h.suggest("10")
	h.want("back", h.tell(h.app, ""), "7 28 100")
	h.want("run", h.pay(h.app, "S"), "7")

	// A price from before credits goes when the device is switched on again, also while the table lacks the model.
	h.list(h.node, "stub-embed", 7_514, store.VisibilityMarket)
	h.put(`"enabled":false`)
	h.pushTable(`{"version":"without2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"big":10}}`)
	if r := h.put(`"enabled":true`); r.status != 200 || !strings.Contains(string(r.body), `"price":0,`) {
		t.Errorf("an old price, resumed without a table price: %d %s", r.status, r.body)
	}
	h.suggest("10")
	h.forget()
	h.want("old price, back", h.tell(h.app, ""), "10 40 100")
	h.want("old price, run", h.pay(h.app, "S"), "10")
}

// An owner raises the price while 50 runs of one key are on their way, and another program of that key lists the new one:
// none of them holds or pays more than 10.
func TestRaiseWhileRunsGo(t *testing.T) {
	h := newPriceHub(t, "10", func(c *config.Config) { c.Nodes.MaxInFlight = 50 })
	h.limit("50")
	h.want("list", h.tell(h.app, ""), "10 40 100")
	before := h.balance(h.bob)
	var wg sync.WaitGroup
	paid := make([]string, 50)
	for i := range paid {
		wg.Go(func() {
			if i == 10 {
				h.ask("12")
				h.tell(h.app, "")
			}
			paid[i] = h.pay(h.app, "S")
		})
	}
	wg.Wait()
	for i, p := range paid {
		if p != "10" {
			t.Errorf("run %d: %s", i, p)
		}
	}
	for _, hold := range h.l.holds {
		if hold.Amount > 10*credits.Unit {
			t.Errorf("held %s", hold.Amount)
		}
	}
	if spent := before - h.balance(h.bob); spent != 500*credits.Unit {
		t.Errorf("spent %s", spent)
	}
	h.want("the list now", h.tell(h.app, ""), "12 48 100")
	h.creditsOK()
}

// A market that changes all the time, through the API and the ledger: prices, tables, fees, limits, free spells. No run
// costs more than the hub told its key in the last 15 minutes, than the device asks, or than the key's limit; it is
// refused for what it was told only when that is so; and every credit paid is earned or a fee.
func TestMarketRandom(t *testing.T) {
	type told struct {
		at        time.Time     // before the list
		prices    string        // of tell
		suggested credits.Micro // for a small request
	}
	said := map[string]int{}
	for seed := uint64(4); seed < 7; seed++ { // 4: a run on a free list older than 15 minutes, after an earlier price
		rnd := rand.New(rand.NewPCG(seed, 2))
		h, share := newGroupHub(t)
		one := func(of ...string) string { return of[rnd.IntN(len(of))] }
		micro := func(s string) credits.Micro {
			m, err := credits.Parse(s)
			if err != nil {
				t.Fatalf("%q: %v", s, err)
			}
			return m
		}
		at := func(prices string, c credits.SizeClass) credits.Micro { // what a list says a request of size c costs
			if prices == "free" {
				return 0
			}
			if len(strings.Fields(prices)) != 3 {
				t.Fatalf("not prices: %s", prices)
			}
			return micro(strings.Fields(prices)[map[credits.SizeClass]int{"S": 0, "M": 1, "L": 2}[c]])
		}
		// A key the hub never told anything shows what the device asks now.
		seen := h.key("looks", false)
		second := h.key("bob-second", false) // not for shared devices: for it nothing is ever free
		hist := map[string][]told{}
		limit, free, suggested, shift := "", false, credits.Micro(10*credits.Unit), time.Duration(0)
		clock := func() time.Time { return time.Now().Add(shift) }
		start := h.balance(h.bob)
		var spent credits.Micro
		for range 250 {
			key := one(h.app, h.app, second)
			c := credits.SizeClass(one("S", "S", "M", "L"))
			hdr, most := []string{}, micro(cmp.Or(limit, "-1"))
			if key == second {
				most = -1
			}
			if v := one("", "", "3", "40", "100"); v != "" {
				hdr = []string{"X-Max-Price", v}
				if most < 0 || micro(v) < most {
					most = micro(v)
				}
			}
			sized := func(small credits.Micro) credits.Micro {
				return min(small*map[credits.SizeClass]credits.Micro{"S": 1, "M": 4, "L": 16}[c], 100*credits.Unit)
			}
			unsaid := most < 0
			if unsaid {
				most = sized(suggested)
			}
			switch n := rnd.IntN(20); {
			case n < 2:
				h.ask(one("0", "1", "2.5", "7", "12", "40", "100"))
			case n < 3:
				v := one("3", "10", "20.5")
				suggested = micro(v)
				h.suggest(v)
			case n < 4:
				free = !free
				share(map[bool]string{true: "stub-embed,another", false: "another"}[free])
			case n < 5:
				limit = one("", "5", "50")
				h.limit(limit)
			case n < 6:
				if r := h.do("PUT", "/v1/admin/market", adminKey, []byte(`{"feePercent":`+one("0", "15", "33.33", "100")+`}`)); r.status != 200 {
					t.Fatal(string(r.body))
				}
			case n < 9:
				d := time.Duration(1+rnd.IntN(8)) * time.Minute
				h.later(d)
				shift += d
			case n < 14:
				before := clock()
				got := h.tell(key, fmt.Sprint("&bytes=", bodyOf[c]), hdr...)
				prices := len(strings.Fields(got)) == 3
				if prices || got == "free" {
					hist[key] = append(hist[key], told{before, got, suggested})
				}
				said["list "+map[bool]string{true: "prices", false: got}[prices]]++
			default:
				asks := at(h.tell(seen, "&bytes=0", "X-Max-Price", "1000"), c)
				got := h.pay(key, c, hdr...)
				now := clock()
				isFree := free && key == h.app
				var last told
				wasFree, low := false, credits.Max
				for _, x := range hist[key] {
					last = x
					if now.Sub(x.at) < shownFor { // it still counted when the hub decided
						wasFree = wasFree || x.prices == "free"
						low = min(low, at(x.prices, c))
						if unsaid { // what was suggested when it was told holds as long
							most = max(most, sized(x.suggested))
						}
					}
				}
				if strings.Contains(got, " ") {
					said["run "+got]++
				}
				switch {
				case isFree:
					if got != "0" {
						t.Fatalf("seed %d: a free run: %s", seed, got)
					}
				case got == "409 job_key_unknown":
					if last.prices != "" && last.prices != "free" && !wasFree && (now.Sub(last.at) < shownFor || asks <= at(last.prices, c)) {
						t.Fatalf("seed %d: refused at %s, told %v", seed, asks, last)
					}
				case got == "402 max_price_exceeded":
					if min(asks, low) <= most { // the hub may know a lower price, never a higher one
						t.Fatalf("seed %d: refused at %s (told %s), the limit is %s", seed, asks, low, most)
					}
				default:
					p := micro(got)
					if last.prices == "" || wasFree || p > at(last.prices, c) || p > low || p > asks || p > most || p <= 0 {
						t.Fatalf("seed %d: %s paid %s; asked %s, told %s (free %v, last %v), limit %s", seed, c, p, asks, low, wasFree, last, most)
					}
					spent += p
					said["run paid"]++
				}
				if b := h.balance(h.bob); start-b != spent {
					t.Fatalf("seed %d: balance %s, want %s less than %s", seed, b, spent, start)
				}
			}
		}
		h.creditsOK()
		var sum credits.Micro
		for _, k := range h.entriesOfRuns() {
			sum += k.Amount
		}
		if sum != 0 {
			t.Errorf("seed %d: spend, earn and fee add up to %s", seed, sum)
		}
	}
	t.Log(said)
	for _, k := range []string{"run paid", "run 409 job_key_unknown", "run 402 max_price_exceeded", "list prices", "list free", "list nothing", "list 402 max_price_exceeded"} {
		if said[k] < 5 {
			t.Errorf("%q happened %d times: the histories do not test it", k, said[k])
		}
	}
}

// entriesOfRuns are the spend, earn and fee entries of the hub.
func (h *priceHub) entriesOfRuns() (out []store.CreditEntry) {
	h.t.Helper()
	for after := int64(0); ; {
		es, err := h.srv.led().CreditEntriesAfter(after, 1000, store.AllOwners)
		if err != nil {
			h.t.Fatal(err)
		}
		for _, e := range es {
			if after = e.ID; strings.HasPrefix(e.Ref, "settle:") {
				out = append(out, e)
			}
		}
		if len(es) < 1000 {
			return out
		}
	}
}

// Without credits the market adds nothing to the answers of the key list, a sealed run and a route: they are these, byte
// for byte but for what is new each time, with the older mode on and off.
func TestAnswersWithoutCredits(t *testing.T) {
	vary := regexp.MustCompile(`"(fingerprint|kid|pub|sig|short|sealed)":"[^"]*"|"(iat|exp)":\d+|http://127\.0\.0\.1:\d+`)
	const key = `{"fingerprint":"","jobKey":{"v":1,"kid":"","pub":"","iat":0,"exp":0,"device":{"alg":"ed25519","pub":""},"sig":""},"node":"bob.mac","short":"","task":"image-embedding"}`
	const price = `"price":{"credits":0,"listing":null,"own":true}`
	for _, market := range []bool{false, true} {
		e := newEnv(t, func(c *config.Config) { c.Market.Enabled = market })
		bob := e.owner("bob")
		job, _ := e.sealedNode(bob, "bob.mac", fakenode.Options{})
		app := e.reachKey("bob-app", "client", bob, "")
		same := func(what string, r resp, want string) {
			t.Helper()
			got := vary.ReplaceAllStringFunc(string(r.body), func(s string) string {
				name, _, _ := strings.Cut(s, ":")
				switch name {
				case `"iat"`, `"exp"`:
					return name + ":0"
				case "http":
					return "http://hub"
				}
				return name + `:""`
			})
			if got = strings.TrimSpace(got); r.status != 200 || got != want {
				t.Errorf("market %v, %s: %d\n%s\nwant\n%s", market, what, r.status, got, want)
			}
		}
		for _, q := range []string{"", "&bytes=2000000"} {
			same("keys"+q, e.do("GET", "/v1/sealing/keys?model=stub-embed"+q, app, nil), `{"keys":[`+key+`],"model":"stub-embed"}`)
		}
		r, _ := e.sealedRunOnly(app, "stub-embed", "bob.mac", job, 100)
		same("run", r, `{"sealed":"","servedBy":"bob.mac","via":"test-hub","path":"hub-lan",`+price+`,"charged":0}`)
		same("route", e.do("POST", "/v1/route", app, []byte(`{"model":"stub-embed"}`)), `{"candidates":[{"path":"hub-lan",`+price+
			`,"type":"relay","url":"http://hub/v1/models/stub-embed/run"}],"directUnavailable":"no_node_near","model":{"id":"stub-embed","version":"1"}}`)
		if len(e.srv.mcache.shown) != 0 {
			t.Error("prices are remembered without credits")
		}
	}
}

// groupHub is a priceHub whose device also belongs to a trusted group with the buyer.
func newGroupHub(t *testing.T) (h *priceHub, shareModels func(string)) {
	t.Helper()
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Groups.Enabled = true
		c.Market.Enabled, c.Market.PriceTable = true, true
		c.Market.MinPrice, c.Market.MaxPrice = 1, 100
		c.Accounts.Defaults.RatePerMin, c.Accounts.Defaults.DailyQuota = 1_000_000, 0
		c.Sealing.RatePerSec, c.Sealing.NodeRatePerSec = 0, 0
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
	h.app = h.key("bob-app", true)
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
	other := h.key("bob-other", false)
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

// A list that said free is not an older price: once the share has ended, the key must fetch the list again before it pays.
func TestFreeListIsNotAnOlderPrice(t *testing.T) {
	h, share := newGroupHub(t)
	h.want("list", h.tell(h.app, ""), "10 40 100")
	h.later(24 * time.Hour)
	share("stub-embed,another")
	h.want("shared", h.tell(h.app, ""), "free")
	h.want("run", h.pay(h.app, "S"), "0")
	before := h.balance(h.bob)
	share("another")
	h.want("the share ended", h.pay(h.app, "S"), "409 job_key_unknown")
	h.later(16 * time.Minute)
	h.want("16 minutes later", h.pay(h.app, "S"), "409 job_key_unknown")
	if holds, _, _ := h.l.counts(); holds != 0 || h.balance(h.bob) != before {
		t.Errorf("%d holds, balance %s of %s", holds, h.balance(h.bob), before)
	}
	h.want("list", h.tell(h.app, ""), "10 40 100")
	h.want("run", h.pay(h.app, "S"), "10")
	h.creditsOK()
}

// Two lists of one key at once, one made before a share ended and one after it: the word free counts for 15 minutes,
// whichever list is noted last.
func TestFreeAndPricedAtOnce(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	const key, node = 1001, 1002
	free := offer{keyID: node, tier: tierShared}
	priced := offer{keyID: node, tier: tierPriced, prices: credits.Prices{credits.SizeS: 10 * credits.Unit}}
	now := time.Now()
	for _, order := range [][]offer{{free, priced}, {priced, free}, {free, priced, priced}} {
		h.forget()
		for _, o := range order {
			h.srv.noteShownPrice(key, "stub-embed", o, now)
		}
		if _, _, told := h.srv.agreedPrices(key, "stub-embed", priced, credits.SizeS, now.Add(shownFor-time.Second)); told {
			t.Error("a key that was just told free would pay")
		}
	}
	h.srv.noteShownPrice(key, "stub-embed", priced, now.Add(shownFor))
	if p, _, told := h.srv.agreedPrices(key, "stub-embed", priced, credits.SizeS, now.Add(shownFor)); !told || p[credits.SizeS] != 10*credits.Unit {
		t.Errorf("15 minutes later: %v %v", p, told)
	}
}

// Random histories of one device and two keys, with free spells: a sealed run costs the lowest of what the key was told in
// the last 15 minutes and what the device asks now, and it is refused only when the key was told too little.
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
				got, _, ok := s.agreedPrices(key, "m", o, c, now)
				free, last, want := false, told{}, o.prices[c]
				for _, x := range hist[key] {
					fresh := now.Sub(x.at) < shownFor
					last = x
					if x.prices == nil {
						free = free || fresh
						continue
					}
					if fresh {
						want = min(want, x.prices[c])
					}
				}
				if ok && got[c] != want {
					t.Fatalf("seed %d: pays %d, want %d", seed, got[c], want)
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

// The lists of somebody who uses only their own devices take no room in the memory of what keys were told.
func TestOwnDevicesAreNotNoted(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.want("bob's list", h.tell(h.app, ""), "10 40 100")
	carol, err := h.st.NodeOwner(h.node)
	if err != nil {
		t.Fatal(err)
	}
	own := h.ownerKey("carol-uses", "client", carol)
	h.want("carol's list", h.tell(own, ""), "free")
	if n := len(h.srv.mcache.shown); n != 1 {
		t.Errorf("%d entries, want bob's", n)
	}
	h.want("carol's run", h.pay(own, "S"), "0")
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
	for i := range 100 { // one key, and a new price every minute
		prices = credits.Prices{"S": credits.Micro(i), "M": 4, "L": 16}
		note(5, tierPriced, now.Add(time.Duration(i-99)*time.Minute))
	}
	if e := s.mcache.shown[shownKey{5, 7, "m"}]; len(e.told) != 15 {
		t.Errorf("%d prices are kept for 15 minutes", len(e.told))
	}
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
	if _, _, ok := s.agreedPrices(5, "m", offer{keyID: 7, prices: prices}, "S", now); ok {
		t.Error("a forgotten price is still good")
	}
}
