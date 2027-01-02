// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// /admin/prices in credits mode: one price, and an empty field follows the suggestion.
func TestDashboardPricesWithCredits(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	owner := e.owner("carol")
	e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":10}}`)
	e.sealedNode(owner, "carol.tv", fakenode.Options{Models: []protocol.Model{{ID: "stub-embed", Version: "1", Task: "text-embedding", Backend: "stub-cpu", State: "loaded"},
		{ID: "unknown", Version: "1", Task: "text-embedding", Backend: "stub-cpu", State: "loaded"}}})
	path := "/admin/prices?owner=" + itoa64(owner)
	b := login(t, e)
	_, page, _ := b.get(path)
	lacks(t, "page", text(page), "Prices are credits for a small request; 0 or empty: the suggested price.", "The suggestion is the price in this hub's price table.",
		"suggested 10 private", "not in the price table", "15% of it is a fee that nobody gets")
	lacks(t, "page", page, `placeholder="10"`)
	for _, gone := range []string{"latency", "energy", "typical", "pricePerSecond", "six decimals"} {
		if strings.Contains(page, gone) {
			t.Errorf("the page says %q", gone)
		}
	}
	tok := csrfOf(t, page)
	save := func(price ...string) (int, string) {
		t.Helper()
		f := url.Values{"csrf": {tok}, "node": {"carol.tv"}, "model": {"stub-embed"}, "visibility": {"market"}, "enabled": {"on"}}
		if price != nil {
			f["price"] = price
		}
		code, body, _ := b.post(path, f)
		return code, body
	}
	stored := func() credits.Micro {
		ls, err := e.st.ListingsForOwner(owner)
		if err != nil || len(ls) != 1 {
			t.Fatalf("%v %v", ls, err)
		}
		return ls[0].Price
	}
	for _, c := range []struct {
		typed string
		want  credits.Micro
	}{{"12", 12_000_000}, {"", 0}, {"4,5", 4_500_000}, {"0", 0}, {"7", 7_000_000}} {
		if code, body := save(c.typed); code != http.StatusSeeOther || stored() != c.want {
			t.Errorf("%q: %d, stored %s: %s", c.typed, code, stored(), text(body))
		}
		_, page, _ := b.get(path)
		now := "suggested price · market"
		if c.want > 0 {
			now = c.want.String() + " · market"
		}
		lacks(t, c.typed, text(page), now)
	}
	if code, _ := save(); code != http.StatusSeeOther || stored() != 7_000_000 {
		t.Errorf("a form without the field: %d, stored %s", code, stored())
	}
	for typed, want := range map[string]string{"1,000.5": "Write the price as a number, such as 10 or 4.5.", "101": "price: 1 to 100 credits"} {
		if code, body := save(typed); code != http.StatusBadRequest || !strings.Contains(text(body), want) || stored() != 7_000_000 {
			t.Errorf("%q: %d, stored %s", typed, code, stored())
		}
	}
}

// A stored price outside the bounds: the page names the one that applies beside it.
func TestDashboardPriceOutsideTheBounds(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.limit("100")
	h.ask("60")
	owner, err := h.st.NodeOwner(h.node)
	if err != nil {
		t.Fatal(err)
	}
	b := login(t, h.env)
	for _, c := range []struct {
		min, max float64
		want     string
	}{{1, 100, "60 · market"}, {1, 60, "60 · market"}, {1, 50, "60, 50 applies · market"}, {70, 90, "60, 70 applies · market"}} {
		h.srv.cfg.Market.MinPrice, h.srv.cfg.Market.MaxPrice = c.min, c.max
		_, page, _ := b.get("/admin/prices?owner=" + itoa64(owner))
		lacks(t, fmt.Sprint(c.min, " to ", c.max), text(page), " "+c.want)
		h.forget()
		asks, _, _ := strings.Cut(h.tell(h.app, ""), " ")
		if _, applies, ok := strings.Cut(c.want, ", "); ok && applies != asks+" applies · market" || !ok && asks != "60" {
			t.Errorf("the hub asks %s, the page says %s", asks, c.want)
		}
	}
}

// A number that the hub stored before it had credits is not the owner's price: the form does not send it back, so a device
// that is shared here follows the suggested price.
func TestDashboardPriceFromBeforeCredits(t *testing.T) {
	h := newPriceHub(t, "10", nil)
	h.limit("100")
	owner, err := h.st.NodeOwner(h.node)
	if err != nil {
		t.Fatal(err)
	}
	path := "/admin/prices?owner=" + itoa64(owner)
	b := login(t, h.env)
	value := regexp.MustCompile(`name="price" [^>]*value="([^"]*)"`)
	for _, c := range []struct {
		stored             credits.Micro
		visibility         string
		shown, field, list string
	}{
		{7_514, store.VisibilityPrivate, "suggested price · private", "", "10 40 100"},
		{7_514_000, store.VisibilityPrivate, "suggested price · private", "", "10 40 100"},
		{4_500_000, store.VisibilityPrivate, "4.5 · private", "4.5", "4.5 18 72"},
		{7_514, store.VisibilityMarket, "0.007514, 1 applies · market", "0.007514", "1 4 16"},
	} {
		what := c.stored.String() + " " + c.visibility
		h.list(h.node, "stub-embed", c.stored, c.visibility)
		_, page, _ := b.get(path)
		lacks(t, what, text(page), " "+c.shown)
		m := value.FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("%s: no field", what)
		}
		h.want(what+": the field", m[1], c.field)
		code, body, _ := b.post(path, url.Values{"csrf": {csrfOf(t, page)}, "node": {h.node}, "model": {"stub-embed"}, "price": {m[1]}, "visibility": {"market"}, "enabled": {"on"}})
		if code != http.StatusSeeOther {
			t.Errorf("%s: %d %s", what, code, text(body))
		}
		h.forget()
		h.want(what, h.tell(h.app, ""), c.list)
	}
}

// Without credits the page is the older market's: two prices, and an empty field changes nothing.
func TestDashboardPricesWithoutCredits(t *testing.T) {
	e := newMarketEnv(t, nil)
	owner := e.owner("carol")
	e.directNode("carol.tv", e.ownerKey("carol.tv", store.KindNode, owner), fakenode.Options{Name: "carol.tv"})
	e.list("carol.tv", "stub-embed", 300, store.VisibilityPrivate)
	path := "/admin/prices?owner=" + itoa64(owner)
	b := login(t, e)
	_, page, _ := b.get(path)
	lacks(t, "page", text(page), "Prices are credits per request (six decimals).", "the measured latency, the device class, the energy used and other market listings of the same model.")
	if !regexp.MustCompile(`suggested [\d.]+ , typical [\d.]+–[\d.]+ `).MatchString(text(page)) || !strings.Contains(page, `name="price" size="9" value="0.0003" aria-label="price per request"`) ||
		!strings.Contains(page, `name="pricePerSecond"`) {
		t.Errorf("page: %s", text(page))
	}
	for typed, want := range map[string]int{"": 303, "4,5": 400} {
		code, body, _ := b.post(path, url.Values{"csrf": {csrfOf(t, page)}, "node": {"carol.tv"}, "model": {"stub-embed"}, "price": {typed}, "visibility": {"private"}, "enabled": {"on"}})
		ls, _ := e.st.ListingsForOwner(owner)
		if code != want || len(ls) != 1 || ls[0].Price != 300 {
			t.Errorf("%q: %d %v %s", typed, code, ls, text(body))
		}
	}
}

// While the market is off the form offers the suggestion and does not store it: who saves it to pause a model sets no price.
func TestDashboardPricesWithoutAMarket(t *testing.T) {
	e := newEnv(t, nil)
	owner := e.owner("carol")
	e.directNode("carol.tv", e.ownerKey("carol.tv", store.KindNode, owner), fakenode.Options{Name: "carol.tv"})
	path := "/admin/prices?owner=" + itoa64(owner)
	b := login(t, e)
	_, page, _ := b.get(path)
	field := regexp.MustCompile(`name="price" size="9" value="([^"]*)" placeholder="([\d.]+)"`)
	for _, typed := range []struct {
		price string
		want  credits.Micro
	}{{"", 0}, {"0.0003", 300}} {
		m := field.FindStringSubmatch(page)
		if m == nil || m[1] != "" || m[2] == "0" {
			t.Fatalf("the field: %q", m)
		}
		code, body, _ := b.post(path, url.Values{"csrf": {csrfOf(t, page)}, "node": {"carol.tv"}, "model": {"stub-embed"}, "price": {m[1] + typed.price}, "pricePerSecond": {"0"}, "visibility": {"private"}})
		ls, err := e.st.ListingsForOwner(owner)
		if code != http.StatusSeeOther || err != nil || len(ls) != 1 || ls[0].Enabled || ls[0].Price != typed.want {
			t.Errorf("%q: %d %v %v %s", typed.price, code, ls, err, text(body))
		}
	}
}
