// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// Prices on the credits page: the price of a device's owner, the limit of a key, and what is on offer.

// pricePage is alice's credits page on a hub that suggests 10 for clip-l14-336, with her device alice.tv.
type pricePage struct {
	*env
	b     *acctBrowser
	tok   string
	owner int64
	block string // of clip-l14-336 on alice.tv
}

func newPricePage(t *testing.T, mut func(*config.Config)) *pricePage {
	t.Helper()
	e, _ := creditsUIEnv(t, func(c *config.Config) {
		c.Market.MinPrice, c.Market.MaxPrice, c.Market.FeePercent = 1, 100, 15
		if mut != nil {
			mut(c)
		}
	})
	e.srv.setLedger(e.st)
	e.srv.sameNetHook = func(string, string) bool { return false } // everybody here is on one computer
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"clip-l14-336":10,"stub-embed":4}}`)
	p := &pricePage{env: e}
	p.b, p.owner = creditsUser(e, "alice")
	p.device("alice.tv", p.owner, "clip-l14-336")
	p.tok = p.b.csrf("/account/credits")
	p.block = shareBlock(keyIDOf(t, e, "alice.tv"), "clip-l14-336")
	return p
}

// device connects a node of owner that serves model.
func (p *pricePage) device(name string, owner int64, model string) {
	p.t.Helper()
	p.sealedNode(owner, name, fakenode.Options{Protections: &protocol.Protections{Serving: true},
		Models: []protocol.Model{{ID: model, Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"}}})
}

var (
	srOnly  = regexp.MustCompile(`<span class="sr">[^<]*</span>`)
	tags    = regexp.MustCompile(`<[^>]*>`)
	valueRE = regexp.MustCompile(`name="(?:price|maxPrice)"[^>]* value="([^"]*)"`)
)

// text is what somebody reads in a piece of a page.
func text(body string) string {
	return strings.Join(strings.Fields(html.UnescapeString(tags.ReplaceAllString(srOnly.ReplaceAllString(body, ""), " "))), " ")
}

// blockOf is block id of a page: from its id to the next block.
func blockOf(t *testing.T, body, id string) string {
	t.Helper()
	_, rest, ok := strings.Cut(body, `<li id="`+id+`">`)
	if !ok {
		t.Fatalf("no block %s: %s", id, body)
	}
	rest, _, _ = strings.Cut(rest, "</ul>")
	rest, _, _ = strings.Cut(rest, `<li id="`)
	return rest
}

func (p *pricePage) show(id string) string {
	p.t.Helper()
	res, body := p.b.get("/account/credits")
	if res.StatusCode != 200 {
		p.t.Fatalf("page: %d %s", res.StatusCode, body)
	}
	return blockOf(p.t, body, id)
}

// save sends the price form of alice.tv and checks that it leads back to its block.
func (p *pricePage) save(price string) {
	p.t.Helper()
	res, body := p.b.form("/account/credits/share", p.tok, url.Values{"node": {"alice.tv"}, "model": {"clip-l14-336"}, "price": {price}})
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || loc != "/account/credits#"+p.block {
		p.t.Fatalf("price %q: %d %q %s", price, res.StatusCode, loc, text(body))
	}
}

func (p *pricePage) listing() store.Listing {
	p.t.Helper()
	ls, err := p.st.ListingsForOwner(p.owner)
	if err != nil || len(ls) > 1 {
		p.t.Fatalf("%v %v", ls, err)
	}
	return append(ls, store.Listing{})[0]
}

// events are the activity lines about credits since the account was made, oldest first.
func (p *pricePage) events() string {
	p.t.Helper()
	ev, err := p.st.AccountEvents(p.owner, 100)
	if err != nil {
		p.t.Fatal(err)
	}
	var out []string
	for i := len(ev) - 1; i >= 0; i-- {
		if e := ev[i].Event; strings.HasPrefix(e, "credits-") || strings.HasPrefix(e, "key-") {
			out = append(out, e)
		}
	}
	return strings.Join(out, " ")
}

func lacks(t *testing.T, what, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s lacks %q: %s", what, w, got)
		}
	}
}

const moreThanSuggested = "more than the suggested price"

func TestAccountPriceBlock(t *testing.T) {
	p := newPricePage(t, nil)
	_, page := p.b.get("/account/credits")
	lacks(t, "page", text(page),
		"You set the price, the hub suggests one. It is for one request, however long the answer is. After you raise it, people who just saw the lower price still pay that one for 15 minutes. An unusual price makes your device easier to recognise.",
		"The hub cannot read these requests; your device opens them to run the model, so they can be read there.",
		"The device that answers opens the request, so its owner could read it.")
	if shownFor.Minutes() != 15 || credits.SmallMax != 64<<10 || credits.MediumMax != 1<<20 {
		t.Error("the page names other limits")
	}

	b := p.show(p.block) // no price of its own
	lacks(t, "block", b, `inputmode="decimal"`, `placeholder="10" value=""`)
	lacks(t, "block", text(b), "Your price for a small request credits Save", "Suggested: 10. Leave it empty to follow the suggested price.",
		"Others pay 10 small (up to 64 KB), 40 medium (up to 1 MB), 100 large. You get 8.5, 34, 85.")
	if strings.Contains(b, moreThanSuggested) || strings.Contains(b, "This hub allows") {
		t.Errorf("the suggested price warns: %s", text(b))
	}

	for _, c := range []struct{ typed, stored, pays, dearer string }{
		{"12", "12", "12 small (up to 64 KB), 48 medium (up to 1 MB), 100 large. You get 10.2, 40.8, 85.", "small and medium"},
		{"50", "50", "50 small (up to 64 KB), 100 medium (up to 1 MB), 100 large. You get 42.5, 85, 85.", "small and medium"},
		{"4", "4", "4 small (up to 64 KB), 16 medium (up to 1 MB), 64 large. You get 3.4, 13.6, 54.4.", ""},
		{" 4,5 ", "4.5", "4.5 small (up to 64 KB), 18 medium (up to 1 MB), 72 large. You get 3.825, 15.3, 61.2.", ""},
		{"10", "10", "10 small (up to 64 KB), 40 medium (up to 1 MB), 100 large. You get 8.5, 34, 85.", ""},
		{"", "0", "10 small (up to 64 KB), 40 medium (up to 1 MB), 100 large. You get 8.5, 34, 85.", ""},
	} {
		p.save(c.typed)
		if got := p.listing().Price.String(); got != c.stored {
			t.Errorf("%q: stored %s, want %s", c.typed, got, c.stored)
		}
		b := p.show(p.block)
		lacks(t, c.typed, text(b), "Others pay "+c.pays)
		if v := valueRE.FindStringSubmatch(b); v[1] != strings.TrimPrefix(c.stored, "0") {
			t.Errorf("%q: the field shows %q", c.typed, v[1])
		}
		if c.dearer != "" {
			lacks(t, c.typed, text(b), "For "+c.dearer+" requests this is more than the suggested price: only people who allow more will use your device for them.")
		} else if strings.Contains(b, moreThanSuggested) {
			t.Errorf("%q warns: %s", c.typed, text(b))
		}
	}
	// at a suggestion of 1 no size meets the cap
	p.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"clip-l14-336":1}}`)
	p.save("2")
	lacks(t, "2 of 1", text(p.show(p.block)), "For small, medium and large requests this is more")
}

// The numbers of the page are what the market asks and the ledger pays.
func TestAccountPriceIsWhatTheMarketAsks(t *testing.T) {
	p := newPricePage(t, nil)
	p.list("alice.tv", "clip-l14-336", 0, store.VisibilityMarket)
	p.save("12")
	_, bob := creditsUser(p.env, "bob")
	p.grant(bob, "1000")
	key := p.ownerKey("bob.app", store.KindClient, bob)
	if r := p.do("GET", "/v1/sealing/keys?model=clip-l14-336", key, nil); r.status != http.StatusPaymentRequired {
		t.Errorf("above the suggestion for a key without a limit: %d %s", r.status, r.body)
	}
	for size, want := range map[int]string{1: "", credits.SmallMax + 1: "", credits.MediumMax + 1: `"S":12,"M":48,"L":100`} {
		r := p.do("GET", fmt.Sprintf("/v1/sealing/keys?model=clip-l14-336&bytes=%d", size), key, nil)
		if want == "" && r.status != http.StatusPaymentRequired || want != "" && r.status != 200 {
			t.Errorf("%d bytes: %d %s", size, r.status, r.body)
		}
		var out struct {
			Keys []struct {
				Price struct{ Credits credits.Prices }
			}
		}
		if want != "" && (json.Unmarshal(r.body, &out) != nil || len(out.Keys) != 1 || sizesOf(out.Keys[0].Price.Credits) != (creditSizes{"12", "48", "100"})) {
			t.Errorf("%d bytes: %s", size, r.body)
		}
	}
}

func TestAccountPriceRefusals(t *testing.T) {
	p := newPricePage(t, nil)
	p.save("7")
	before := p.events()
	const number, bounds = "Write the price as a number, such as 10 or 4.5.",
		"Price: 1 to 100 credits for a small request of clip-l14-336, with at most two digits that count, such as 12 or 4.5 (suggested: 10)."
	for typed, want := range map[string]string{"1,000.5": number, "1,2,3": number, "ten": number, "4.": number, ",": number, "1e1": number, `"><b>`: number,
		"0.5": bounds, "0,5": bounds, "101": bounds, "7.31": bounds, "-1": bounds} {
		res, body := p.b.form("/account/credits/share", p.tok, url.Values{"node": {"alice.tv"}, "model": {"clip-l14-336"}, "price": {typed}})
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("%q: %d", typed, res.StatusCode)
		}
		lacks(t, typed, text(body), want)
		b := blockOf(t, body, p.block)
		if v := valueRE.FindStringSubmatch(b); html.UnescapeString(v[1]) != typed || !strings.Contains(b, `aria-invalid="true"`) {
			t.Errorf("%q: the field shows %q", typed, v[1])
		}
		lacks(t, typed, text(b), "Others pay 7 small") // what still counts
	}
	if got := p.listing().Price; got != 7*credits.Unit || p.events() != before {
		t.Errorf("a refused price was stored (%s) or logged (%s)", got, p.events())
	}

	// another account's device, an unknown one, and a form without the token
	bob, bobOwner := creditsUser(p.env, "bob")
	p.device("bob.tv", bobOwner, "clip-l14-336")
	for _, node := range []string{"bob.tv", "nobody.tv"} {
		if res, _ := p.b.form("/account/credits/share", p.tok, url.Values{"node": {node}, "model": {"clip-l14-336"}, "price": {"5"}}); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", node, res.StatusCode)
		}
	}
	if res, _ := bob.form("/account/credits/share", "", url.Values{"node": {"bob.tv"}, "model": {"clip-l14-336"}, "price": {"5"}}); res.StatusCode != http.StatusForbidden {
		t.Errorf("without the token: %d", res.StatusCode)
	}
	if ls, _ := p.st.ListingsForOwner(bobOwner); len(ls) != 0 {
		t.Errorf("bob's device changed: %v", ls)
	}
}

// The price and the switch are two forms: neither changes the other, and each writes its own activity line.
func TestAccountPriceAndSwitchAreApart(t *testing.T) {
	p := newPricePage(t, nil)
	flip := func(on ...string) {
		t.Helper()
		res, body := p.b.form("/account/credits/share", p.tok, url.Values{"node": {"alice.tv"}, "model": {"clip-l14-336"}, "on": on})
		if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || loc != "/account/credits#"+p.block {
			t.Fatalf("switch: %d %q %s", res.StatusCode, loc, text(body))
		}
	}
	want := func(price credits.Micro, vis, events string) {
		t.Helper()
		if l := p.listing(); l.Price != price*credits.Unit || l.Visibility != vis || !l.Enabled || p.events() != events {
			t.Errorf("%s %s %v %q, want %d %s %q", l.Price, l.Visibility, l.Enabled, p.events(), price, vis, events)
		}
	}
	p.save("12") // before it is shared
	want(12, store.VisibilityPrivate, "credits-price")
	flip("0", "1")
	want(12, store.VisibilityMarket, "credits-price credits-shared")
	p.save("8")
	want(8, store.VisibilityMarket, "credits-price credits-shared credits-price")
	flip("0")
	want(8, store.VisibilityPrivate, "credits-price credits-shared credits-price credits-unshared")
	p.save("")
	want(0, store.VisibilityPrivate, "credits-price credits-shared credits-price credits-unshared credits-price")
	if _, body := p.b.get("/account/security"); !strings.Contains(body, "Changed the price of alice.tv clip-l14-336") {
		t.Error("the activity list does not say it")
	}
	// a model the table does not know: no price form, and its switch says why
	p.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"other":10}}`)
	lacks(t, "unknown model", text(p.show(p.block)), "No suggested price here yet, so it stays private.")
	if strings.Contains(p.show(p.block), `name="price"`) {
		t.Error("a price for a model without a suggestion")
	}
	res, body := p.b.form("/account/credits/share", p.tok, url.Values{"node": {"alice.tv"}, "model": {"clip-l14-336"}, "on": {"0", "1"}})
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(text(body), "clip-l14-336 has no price in this hub's price table") {
		t.Errorf("shared without a price: %d %s", res.StatusCode, text(body))
	}
}

func TestAccountPriceOutsideTheBounds(t *testing.T) {
	p := newPricePage(t, nil)
	p.list("alice.tv", "clip-l14-336", 0, store.VisibilityMarket)
	p.save("60")
	p.srv.cfg.Market.MaxPrice = 50
	b := p.show(p.block)
	lacks(t, "above", text(b), "Your price is 60. This hub allows at most 50, so 50 applies.", "Others pay 50 small")
	lacks(t, "above", b, `value="60"`)
	p.save("60") // as it is: nothing to refuse
	p.srv.cfg.Market.ModelLimits = map[string]config.PriceLimit{"clip-l14-336": {Min: 70, Max: 90}}
	lacks(t, "below", text(p.show(p.block)), "Your price is 60. This hub allows at least 70, so 70 applies.", "Others pay 70 small")
	p.srv.cfg.Market.ModelLimits = map[string]config.PriceLimit{"clip-l14-336": {Min: 10, Max: 10}}
	b = p.show(p.block)
	lacks(t, "fixed", text(b), "The price is fixed on this hub.", "Others pay 10 small")
	if strings.Contains(b, `name="price"`) || strings.Contains(b, "Leave it empty") || strings.Contains(b, "This hub allows") {
		t.Errorf("a fixed price can be typed: %s", text(b))
	}
	// from a page that was open before
	res, body := p.b.form("/account/credits/share", p.tok, url.Values{"node": {"alice.tv"}, "model": {"clip-l14-336"}, "price": {"12"}})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("12 for a fixed price: %d", res.StatusCode)
	}
	lacks(t, "12 for a fixed price", text(body), "Price: this hub fixes a small request of clip-l14-336 at 10 credits (suggested: 10).")
}

// A number that the hub stored before it had credits is not the owner's price: the page does not show it, and the switch
// shares the device at the suggested one.
func TestAccountPriceFromBeforeCredits(t *testing.T) {
	p := newPricePage(t, nil)
	p.list("alice.tv", "clip-l14-336", 7514, store.VisibilityPrivate)
	for _, state := range []string{"Private", "Shared now"} {
		b := p.show(p.block)
		lacks(t, state, text(b), state, "Others pay 10 small (up to 64 KB), 40 medium")
		if v := valueRE.FindStringSubmatch(b); v[1] != "" || strings.Contains(b, "This hub allows") {
			t.Errorf("%s: the field shows %q: %s", state, v[1], text(b))
		}
		if res, body := p.b.form("/account/credits/share", p.tok, url.Values{"node": {"alice.tv"}, "model": {"clip-l14-336"}, "on": {"0", "1"}}); res.StatusCode != http.StatusSeeOther {
			t.Fatalf("switch: %d %s", res.StatusCode, text(body))
		}
	}
	if l := p.listing(); l.Price != 0 || l.Visibility != store.VisibilityMarket {
		t.Errorf("stored: %+v", l)
	}
}

// A price saved while the device was there stays on the page when it is away.
func TestAccountPriceOfAnAbsentDevice(t *testing.T) {
	p := newPricePage(t, nil)
	if _, _, err := p.st.CreateKey(p.cfg.KeyPepper, store.NewKey{Name: "alice.old", Kind: store.KindNode, Owner: p.owner}); err != nil {
		t.Fatal(err)
	}
	p.list("alice.old", "clip-l14-336", 12*credits.Unit, store.VisibilityPrivate)
	lacks(t, "absent device", text(p.show(shareBlock(keyIDOf(t, p.env, "alice.old"), "clip-l14-336"))), "Private", "Others pay 12 small")
}

func TestAccountPairCapText(t *testing.T) {
	for share, want := range map[int]string{25: "out of at most 1000 a day. At most 250 of them can come from one account. The hub keeps", 0: "a day. The hub keeps"} {
		p := newPricePage(t, func(c *config.Config) { c.Market.MaxEarnPerDay, c.Market.PairSharePercent = 1000, share })
		_, page := p.b.get("/account/credits")
		lacks(t, fmt.Sprint(share, " %"), text(page), want)
	}
}

// keyForm sends the form of one key.
func (p *pricePage) keyForm(id int64, v url.Values) (*http.Response, string) {
	p.t.Helper()
	return p.b.form(fmt.Sprintf("/account/credits/keys/%d/reach", id), p.tok, v)
}

func TestAccountKeyLimit(t *testing.T) {
	p := newPricePage(t, nil)
	_, page := p.b.form("/account/keys", p.tok, url.Values{"name": {"app"}, "credits": {"1"}})
	secret := secretRE.FindString(page)
	p.b.form("/account/keys", p.tok, url.Values{"name": {"own"}})
	id, own := keyIDOf(t, p.env, "alice.app"), keyIDOf(t, p.env, "alice.own")
	lacks(t, "overview", page, "It costs at most the suggested price, unless you or the program allow more.")

	b := p.show(keyBlock(id))
	lacks(t, "key", text(b), "Most credits for one request credits Empty: the suggested price of each model, unless the program itself allows more. With a number here, no program can go above it. 0: only devices that cost nothing. The number counts for every model and every size. At the suggested prices clip-l14-336 costs 10 small, 40 medium and 100 large.",
		"Cheapest device first Off: fast devices count too. A program stays with a device it already trusts. Save")
	if b := p.show(keyBlock(own)); strings.Contains(b, "maxPrice") || strings.Contains(b, "cheapest") {
		t.Errorf("a limit for a key that spends nothing: %s", text(b))
	}

	save := func(limit string, box ...string) {
		t.Helper()
		res, body := p.keyForm(id, url.Values{"maxPrice": {limit}, "cheapest": append([]string{"0"}, box...)})
		if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || loc != "/account/credits#"+keyBlock(id) {
			t.Fatalf("limit %q: %d %q %s", limit, res.StatusCode, loc, text(body))
		}
	}
	want := func(limit, routing string) {
		t.Helper()
		k, err := p.st.KeyByID(id)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if k.MaxPrice != nil {
			got = k.MaxPrice.String()
		}
		b := p.show(keyBlock(id))
		if v := valueRE.FindStringSubmatch(b); got != limit || k.Routing != routing || k.Reach != store.ReachMarket || v[1] != limit {
			t.Errorf("limit %q, shown %q, %s, %s; want %q, %s", got, v[1], k.Routing, k.Reach, limit, routing)
		}
		if on := strings.Contains(b, `value="1" checked`); on != (routing == store.RoutingCheapest) {
			t.Errorf("the box is %v at %s", on, routing)
		}
	}
	want("", store.RoutingBalanced)
	for _, limit := range []string{"0", "30", "2.5"} {
		save(limit)
		want(limit, store.RoutingBalanced)
	}
	save("2,5", "1")
	want("2.5", store.RoutingCheapest)
	save("")
	want("", store.RoutingBalanced)
	if got := p.events(); got != strings.TrimSpace("key-created key-created "+strings.Repeat("key-limit ", 5)) {
		t.Errorf("activity: %s", got)
	}
	if _, body := p.b.get("/account/security"); !strings.Contains(body, "Changed what a key may spend") {
		t.Error("the activity list does not say it")
	}

	// an operator's "fastest" stays while the box is off; a caller that does not send the box changes no order
	fastest := store.RoutingFastest
	if _, err := p.st.UpdateKeyMarket(id, store.KeyMarket{Routing: &fastest}); err != nil {
		t.Fatal(err)
	}
	save("30")
	want("30", store.RoutingFastest)
	save("30", "1")
	want("30", store.RoutingCheapest)
	if res, _ := p.keyForm(id, url.Values{"maxPrice": {"20"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("without the box: %d", res.StatusCode)
	}
	want("20", store.RoutingCheapest)

	// the buttons change only the reach
	for _, reach := range []string{store.ReachOwn, store.ReachMarket} {
		res, _ := p.keyForm(id, url.Values{"reach": {reach}})
		if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || loc != "/account/credits#"+keyBlock(id) {
			t.Fatalf("reach %s: %d %q", reach, res.StatusCode, loc)
		}
	}
	want("20", store.RoutingCheapest)

	// refused: nothing changes, and the form keeps what was typed and ticked
	for _, typed := range []string{"1,000.5", "-1", "much"} {
		res, body := p.keyForm(id, url.Values{"maxPrice": {typed}, "cheapest": {"0"}})
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("%q: %d", typed, res.StatusCode)
		}
		lacks(t, typed, text(body), "Write the limit as a number, such as 10 or 4.5.")
		b := blockOf(t, body, keyBlock(id))
		if v := valueRE.FindStringSubmatch(b); v[1] != typed || strings.Contains(b, "checked") || !strings.Contains(b, `aria-invalid="true"`) {
			t.Errorf("%q: the form shows %q: %s", typed, v[1], b)
		}
	}
	if res, body := p.keyForm(id, url.Values{"maxPrice": {"5"}, "reach": {"everyone"}}); res.StatusCode != http.StatusBadRequest {
		t.Errorf("reach everyone: %d %s", res.StatusCode, text(body))
	}
	want("20", store.RoutingCheapest)

	// another account's key, a device's key, and no token
	bob, _ := creditsUser(p.env, "bob")
	path := fmt.Sprintf("/account/credits/keys/%d/reach", id)
	if res, _ := bob.form(path, bob.csrf("/account"), url.Values{"maxPrice": {"90"}}); res.StatusCode != http.StatusNotFound {
		t.Errorf("bob's form on alice's key: %d", res.StatusCode)
	}
	if res, _ := p.keyForm(keyIDOf(t, p.env, "alice.tv"), url.Values{"maxPrice": {"90"}}); res.StatusCode != http.StatusNotFound {
		t.Errorf("a device's key: %d", res.StatusCode)
	}
	if res, _ := p.b.form(path, "", url.Values{"maxPrice": {"90"}}); res.StatusCode != http.StatusForbidden {
		t.Errorf("without the token: %d", res.StatusCode)
	}
	want("20", store.RoutingCheapest)

	// the limit counts at once, above every program's own
	_, carol := creditsUser(p.env, "carol")
	p.grant(p.owner, "1000")
	p.device("carol.tv", carol, "stub-embed")
	p.list("carol.tv", "stub-embed", 12*credits.Unit, store.VisibilityMarket)
	for _, c := range []struct {
		limit, header string
		status        int
	}{{"", "", 402}, {"", "12", 200}, {"12", "", 200}, {"11", "12", 402}, {"11", "", 402}, {"30", "11", 402}, {"0", "", 402}} {
		save(c.limit)
		var hdr []string
		if c.header != "" {
			hdr = []string{"X-Max-Price", c.header}
		}
		if r := p.do("GET", "/v1/sealing/keys?model=stub-embed", secret, nil, hdr...); r.status != c.status {
			t.Errorf("limit %q, header %q: %d %s", c.limit, c.header, r.status, r.body)
		}
	}
}

// "On offer now" and the public market leave out a device that no buyer can get: one that asks more than its owner
// may earn, a frozen one, one without a sealing key, and a chat model that is not a package of this hub.
func TestAccountOnOfferIsForSale(t *testing.T) {
	priv, trust := publisher(t)
	p := newPricePage(t, func(c *config.Config) {
		c.Market.MaxEarnPerDay, c.Market.PairSharePercent = 30, 50
		trust(c)
	})
	p.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"clip-l14-336":10,"chatty":10}}`)
	_, bob := creditsUser(p.env, "bob")
	p.device("bob.tv", bob, "clip-l14-336")
	p.grant(p.owner, "1000")
	key := p.ownerKey("alice.app", store.KindClient, p.owner)
	check := func(what, model, want string, listed int) {
		t.Helper()
		_, page := p.b.get("/account/credits")
		_, row, _ := strings.Cut(page, "<td>"+model+"</td>")
		row, _, _ = strings.Cut(row, "</tr>")
		if got := text(row); got != "10 40 100 "+want {
			t.Errorf("%s: the page says %q, want %q", what, got, want)
		}
		var mkt struct{ Models []marketRow }
		if r := p.do("GET", "/public/v1/market", "", nil); json.Unmarshal(r.body, &mkt) != nil || len(mkt.Models) != listed {
			t.Errorf("%s: the market says %s", what, r.body)
		}
		if r := p.do("GET", "/v1/sealing/keys?model="+model, key, nil, "X-Max-Price", "100"); strings.Contains(string(r.body), `"jobKey"`) != (listed > 0) {
			t.Errorf("%s: the key list says %d %s", what, r.status, r.body)
		}
	}
	p.list("alice.tv", "clip-l14-336", 0, store.VisibilityPrivate)
	if _, err := p.st.DB().Exec(`UPDATE listings SET enabled=0 WHERE node='alice.tv'`); err != nil { // her own device would serve her
		t.Fatal(err)
	}
	p.list("bob.tv", "clip-l14-336", 0, store.VisibilityMarket)
	check("shared", "clip-l14-336", "1 device, from 10", 1)
	p.list("bob.tv", "clip-l14-336", 20*credits.Unit, store.VisibilityMarket)
	check("dearer than one buyer may pay its owner in a day", "clip-l14-336", "none", 0)
	p.list("bob.tv", "clip-l14-336", 0, store.VisibilityMarket)
	r := p.do("POST", "/v1/admin/credits/freezes", adminKey, []byte(fmt.Sprintf(`{"owner":%d,"node":"bob.tv","reason":"test","ref":"f1","actor":"test"}`, bob)))
	if r.status != 200 {
		t.Fatalf("freeze: %d %s", r.status, r.body)
	}
	check("frozen", "clip-l14-336", "none", 0)
	_, carol := creditsUser(p.env, "carol")
	p.directNode("carol.old", p.ownerKey("carol.old", store.KindNode, carol), fakenode.Options{Name: "carol.old", Protections: &protocol.Protections{Serving: true},
		Models: []protocol.Model{{ID: "clip-l14-336", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"}}})
	p.list("carol.old", "clip-l14-336", 0, store.VisibilityMarket)
	check("without a sealing key", "clip-l14-336", "none", 0)
	chat := chatPkgFiles(t, priv, "chatty", "1")
	p.sealedNode(carol, "carol.pc", fakenode.Options{Protections: &protocol.Protections{Serving: true},
		Models: []protocol.Model{{ID: "chatty", Version: "1", Task: protocol.TaskChat, State: "loaded", ManifestSHA256: manifestSum(chat)}}})
	p.list("carol.pc", "chatty", 0, store.VisibilityMarket)
	check("a chat model without a package", "chatty", "none", 0)
	if r := p.do("POST", "/v1/admin/packages", adminKey, tarBytes(chat), "Content-Type", "application/x-tar"); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	check("a chat model with its package", "chatty", "1 device, from 10", 1)
	p.list("carol.pc", "chatty", 0, store.VisibilityPrivate)
	p.sealedNode(carol, "carol.linux", fakenode.Options{Device: protocol.Device{Manufacturer: "Example", Model: "PC", OS: "Linux 6"}, Protections: &protocol.Protections{Serving: true},
		Models: []protocol.Model{{ID: "chatty", Version: "1", Task: protocol.TaskChat, State: "loaded", ManifestSHA256: manifestSum(chat)}}})
	p.list("carol.linux", "chatty", 0, store.VisibilityMarket)
	check("a chat model on a node that refuses sealed chats", "chatty", "none", 0)
}

// The public market counts the devices another account is offered, also where the hub asks more of a device than its
// owner does: what an older device lacks leaves it out of both.
func TestMarketCountsWhatIsOffered(t *testing.T) {
	priv, trust := publisher(t)
	for _, c := range []struct {
		name     string
		mut      func(*config.Config)
		old, new []string // what the two devices announce
	}{
		{"requireSealAlias", func(c *config.Config) { c.Market.RequireSealAlias = true }, nil, []string{protocol.FeatureSealAlias}},
		{"requirePerBuyerKeys", func(c *config.Config) { c.Market.PerBuyerKeys, c.Market.RequirePerBuyerKeys = true, true },
			[]string{protocol.FeatureSealAlias}, pbFeatures},
		{"revocations", trust, nil, []string{protocol.FeatureRevocations}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _ := marketCreditsEnv(t, c.mut)
			carol, dan := e.owner("carol"), e.owner("dan")
			e.sealedNode(carol, "carol.old", fakenode.Options{Features: c.old})
			e.sealedNode(carol, "carol.new", fakenode.Options{Features: c.new, PerBuyer: c.name == "requirePerBuyerKeys"})
			e.share("carol.old", "stub-embed")
			e.share("carol.new", "stub-embed")
			if c.name == "revocations" {
				now := time.Now().UTC().Truncate(time.Second)
				if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1, now, now.Add(24*time.Hour), nil, nil)); r.status != 201 {
					t.Fatalf("publish: %d %s", r.status, r.body)
				}
			}
			e.grant(dan, "30")
			if r := e.do("GET", "/v1/sealing/keys?model=stub-embed", e.ownerKey("dan-app", "client", dan), nil); strings.Count(string(r.body), `"jobKey"`) != 1 {
				t.Errorf("the key list says %d %s", r.status, r.body)
			}
			if rows := e.srv.marketRows(); len(rows) != 1 || rows[0].Listings != 1 {
				t.Errorf("the market says %+v", rows)
			}
		})
	}
}

// "On offer now" has the numbers of the public market.
func TestAccountSuggestedPrices(t *testing.T) {
	p := newPricePage(t, nil)
	row := func(model string) string {
		t.Helper()
		_, page := p.b.get("/account/credits")
		lacks(t, "prices", text(page), "Suggested prices Credits per request", "The owner of a device may ask more or less. A key pays at most these prices, unless you set a limit for it or its program allows more.",
			"Large On offer now", "This counts your own shared devices too. A device can still be busy, or have reached its limit for today.")
		_, rest, _ := strings.Cut(page, "<td>"+model+"</td>")
		rest, _, _ = strings.Cut(rest, "</tr>")
		return text(rest)
	}
	check := func(model, want string) {
		t.Helper()
		if got := row(model); got != want {
			t.Errorf("%s: %q, want %q", model, got, want)
		}
	}
	check("clip-l14-336", "10 40 100 none")
	check("stub-embed", "4 16 64 none")
	p.list("alice.tv", "clip-l14-336", 0, store.VisibilityMarket)
	p.save("12")
	check("clip-l14-336", "10 40 100 1 device, from 12")
	_, bob := creditsUser(p.env, "bob")
	p.device("bob.tv", bob, "clip-l14-336")
	p.list("bob.tv", "clip-l14-336", 4*credits.Unit, store.VisibilityMarket)
	check("clip-l14-336", "10 40 100 2 devices, from 4")
	var mkt struct{ Models []marketRow }
	if r := p.do("GET", "/public/v1/market", "", nil); json.Unmarshal(r.body, &mkt) != nil || len(mkt.Models) != 1 ||
		fmt.Sprintf("%d %s", mkt.Models[0].Listings, mkt.Models[0].MinPrice) != "2 4" {
		t.Errorf("market: %s", r.body)
	}
}
