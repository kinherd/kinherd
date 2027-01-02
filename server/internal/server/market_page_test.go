// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/revocation"
	"kinherd.dev/hub/server/internal/store"
)

func modelNode(id, task string) fakenode.Options {
	return fakenode.Options{Features: []string{protocol.FeatureRevocations},
		Models: []protocol.Model{{ID: id, Version: "1", Task: task, Backend: "stub-cpu", State: "loaded"}}}
}

// offersOn are the offers on the market page, one line each as somebody reads them.
func offersOn(t *testing.T, e *env) []string {
	t.Helper()
	r := e.do("GET", "/public/market", "", nil)
	if r.status != 200 {
		t.Fatalf("page: %d %s", r.status, r.body)
	}
	var out []string
	for _, a := range strings.Split(string(r.body), `<article class="offer">`)[1:] {
		a, _, _ = strings.Cut(a, "</article>")
		out = append(out, text(a))
	}
	return out
}

// The market page has the models, devices and lowest prices of GET /public/v1/market at the same moment, each price
// with its medium and large size and the suggested ones, and nobody's name.
func TestMarketPageShowsWhatIsOnOffer(t *testing.T) {
	priv, trust := publisher(t)
	e, _ := marketCreditsEnv(t, trust)
	e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"clip":10,"names":2,"texts":3,"gone":5,"stub-embed":1}}`)
	carol, dan := e.owner("carol"), e.owner("dan")
	e.sealedNode(carol, "carol.tv", modelNode("clip", "image-embedding"))
	e.sealedNode(dan, "dan.pc", modelNode("clip", "image-embedding"))
	e.sealedNode(dan, "dan.names", modelNode("names", "image-classification"))
	e.sealedNode(dan, "dan.texts", modelNode("texts", "text-embedding"))
	_, gone := e.sealedNode(carol, "carol.gone", modelNode("gone", "image-embedding"))
	e.sealedNode(carol, "carol.test", modelNode(testModel, "image-embedding"))
	e.list("carol.tv", "clip", 12*credits.Unit, store.VisibilityMarket)
	e.list("dan.pc", "clip", 4_500_000, store.VisibilityMarket)
	e.list("dan.names", "names", 20*credits.Unit, store.VisibilityMarket)
	e.list("dan.texts", "texts", 0, store.VisibilityMarket)
	e.share("carol.gone", "gone")
	e.share("carol.test", testModel)

	does := map[string]string{"image-embedding": "A picture becomes numbers that compare: similar pictures get similar numbers.",
		"image-classification": "A picture gets names: the model says what is in it.", "text-embedding": "A text becomes numbers that compare: similar texts get similar numbers."}
	sizes := map[string][2]string{ // lowest and suggested price: medium and large cost 4 and 16 times a small one, at most 100
		"clip": {"Small 4.5 10 Medium 18 40", "Large 72 100"}, "names": {"Small 20 2 Medium 80 8", "Large 100 32"},
		"texts": {"Small 3 3 Medium 12 12", "Large 48 48"}, "gone": {"Small 5 5 Medium 20 20", "Large 80 80"}}
	check := func(when string, models ...string) {
		t.Helper()
		var mkt struct{ Models []marketRow }
		if r := e.do("GET", "/public/v1/market", "", nil); json.Unmarshal(r.body, &mkt) != nil {
			t.Fatalf("%s: %d %s", when, r.status, r.body)
		}
		var want, listed []string
		for _, m := range mkt.Models {
			if m.Model == testModel {
				continue
			}
			devices := "1 device offers it now."
			if m.Listings > 1 {
				devices = fmt.Sprint(m.Listings, " devices offer it now.")
			}
			s := sizes[m.Model]
			if !strings.HasPrefix(s[0], "Small "+m.MinPrice.String()+" ") {
				t.Errorf("%s: %s from %s, the test has %s", when, m.Model, m.MinPrice, s[0])
			}
			listed = append(listed, m.Model)
			want = append(want, strings.Join([]string{m.Model, does[m.Task], devices, "Request From Suggested", s[0], s[1]}, " "))
		}
		if fmt.Sprint(listed) != fmt.Sprint(models) {
			t.Errorf("%s: the market has %v, want %v", when, listed, models)
		}
		if got := offersOn(t, e); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s: the page has\n%s\nwant\n%s", when, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	check("shared", "clip", "gone", "names", "texts")

	page := string(e.do("GET", "/public/market", "", nil).body)
	for _, s := range []string{"carol", "dan", testModel, "<script"} {
		if strings.Contains(page, s) {
			t.Errorf("the page has %q:\n%s", s, page)
		}
	}

	if r := e.do("DELETE", fmt.Sprintf("/v1/admin/keys/%d", gone), adminKey, nil); r.status/100 != 2 { // its device is not reachable any more
		t.Fatalf("revoke the key: %d %s", r.status, r.body)
	}
	check("one device gone", "clip", "names", "texts")
	now := time.Now().UTC().Truncate(time.Second)
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1, now, now.Add(24*time.Hour),
		[]revocation.Package{{ID: "names", Version: "1"}}, nil)); r.status != 201 {
		t.Fatalf("publish: %d %s", r.status, r.body)
	}
	check("one model revoked", "clip", "texts")
}

// An empty market says so and how to be the first; the test model alone is an empty market.
func TestMarketPageEmpty(t *testing.T) {
	const first = "Nobody offers a model right now. You can be the first: offer your device ."
	e, _ := creditsUIEnv(t, func(c *config.Config) { c.Market.MinPrice, c.Market.MaxPrice = 1, 100 })
	e.srv.setLedger(e.st)
	page := func(what string, want ...string) string {
		t.Helper()
		body := string(e.do("GET", "/public/market", "", nil).body)
		lacks(t, what, text(body), want...)
		if strings.Contains(body, "<article") {
			t.Errorf("%s: an offer: %s", what, body)
		}
		return body
	}
	page("no price list", "Nobody can offer a model yet: this hub has no suggested prices so far")
	e.pushTable(`{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"stub-embed":1}}`)
	body := page("empty", first, "It is never money", "The owner of a device sets its price.", "Your own devices cost nothing.",
		"A new account starts with a balance of 20.", "You can create an account there.", "turn on Share for a model")
	if !strings.Contains(body, `href="`+testOrigin+`/account"`) || !strings.Contains(body, `href="#offer"`) || !strings.Contains(body, `id="offer"`) {
		t.Errorf("no way to begin: %s", body)
	}
	e.sealedNode(e.owner("carol"), "carol.test", fakenode.Options{})
	e.srv.sameNetHook = func(string, string) bool { return false }
	e.share("carol.test", testModel)
	if rows := e.srv.marketRows(); len(rows) != 1 {
		t.Fatalf("the test model is not on the market: %+v", rows)
	}
	page("only the test model", first)
	for policy, want := range map[string]string{store.RegistrationInvite: "A new account needs an invite.", store.RegistrationClosed: "This hub takes no new accounts right now."} {
		if err := e.st.SetRegistrationPolicy(policy); err != nil {
			t.Fatal(err)
		}
		page(policy, want)
	}
	e, _ = marketCreditsEnv(t, func(c *config.Config) { c.Accounts.Enabled = false })
	page("without accounts", first, "This hub has no account pages.")
}

// Without credits there is no market page and no link to it; a site-only host has no link to a page it does not show.
func TestMarketPageOnlyWithCredits(t *testing.T) {
	const link = `href="/public/market"`
	for _, c := range []struct {
		name           string
		market, prices bool
		status         int
	}{{"off", false, false, 404}, {"no price table", true, false, 404}, {"credits", true, true, 200}} {
		e := newEnv(t, func(cfg *config.Config) {
			cfg.Market.Enabled, cfg.Market.PriceTable = c.market, c.prices
			cfg.Web.SiteOnlyHosts = []string{"project.example.org"}
		})
		for _, p := range []string{"/public/market", "/public/market/"} {
			if r := e.do("GET", p, "", nil); r.status != c.status {
				t.Errorf("%s: %s %d %s", c.name, p, r.status, r.body)
			}
		}
		if r := e.do("GET", "/public/registry", "", nil); r.status != 200 || strings.Contains(string(r.body), link) != (c.status == 200) {
			t.Errorf("%s: registry %d %s", c.name, r.status, r.body)
		}
		there := e.do("GET", "/public/market", "", nil, "Host", "project.example.org").status == 200
		if r := e.do("GET", "/public/registry", "", nil, "Host", "project.example.org"); r.status != 200 || strings.Contains(string(r.body), link) != there {
			t.Errorf("%s: registry on a site-only host %d, page there: %v", c.name, r.status, there)
		}
	}
}

// The market page has the headers, the cache and the rate limit of the registry, and shares its limit.
func TestMarketPageServedAsRegistry(t *testing.T) {
	e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Public.RegistryPerMinute = 6 })
	reg, r := e.do("GET", "/public/registry", "", nil), e.do("GET", "/public/market", "", nil)
	for _, h := range []string{"Content-Security-Policy", "Cache-Control", "Content-Type", "X-Content-Type-Options", "Referrer-Policy"} {
		if v := r.header.Get(h); v == "" || v != reg.header.Get(h) {
			t.Errorf("%s: %q, the registry has %q", h, v, reg.header.Get(h))
		}
	}
	if nm := e.do("GET", "/public/market", "", nil, "If-None-Match", r.header.Get("ETag")); nm.status != 304 || len(nm.body) != 0 {
		t.Errorf("If-None-Match: %d %s", nm.status, nm.body)
	}
	if h := e.do("HEAD", "/public/market", "", nil); h.status != 200 || h.header.Get("ETag") != r.header.Get("ETag") {
		t.Errorf("HEAD: %d %v", h.status, h.header)
	}
	if p := e.do("POST", "/public/market", "", []byte("x")); p.status != 405 {
		t.Errorf("POST: %d", p.status)
	}
	e.do("GET", "/public/v1/market", "", nil)
	for _, p := range []string{"/public/market", "/public/registry"} {
		if r := e.do("GET", p, "", nil); p == "/public/registry" && (r.status != 429 || r.header.Get("Retry-After") == "") || p == "/public/market" && r.status != 200 {
			t.Errorf("%s after five requests of six: %d %v", p, r.status, r.header)
		}
	}
	if r := e.do("GET", "/public/market", "", nil); r.status != 429 {
		t.Errorf("page over the limit: %d", r.status)
	}
}

// What a device says about a model is text on the page. The hub takes no such id today, so the page gets it directly.
func TestMarketPageEscapesModels(t *testing.T) {
	const id = `<img src=x onerror=alert(1)>`
	table := credits.PriceTable{Multipliers: map[credits.SizeClass]int64{"S": 1, "M": 1, "L": 1}, Models: map[string]credits.Micro{id: credits.Unit}}
	offers := publicOffers([]marketRow{{Model: id, Task: "<b>x</b>", Listings: 1, MinPrice: credits.Unit}}, table)
	w := httptest.NewRecorder()
	renderPublic(w, httptest.NewRequest("GET", "/public/market", nil), "market", map[string]any{"Title": "t", "Offers": offers})
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "<img") || strings.Contains(body, "<b>x") || !strings.Contains(body, "<h3>&lt;img src=x onerror=alert(1)&gt;</h3>") ||
		!strings.Contains(body, "There is no description of this model here.") {
		t.Errorf("%d %s", w.Code, body)
	}
}
