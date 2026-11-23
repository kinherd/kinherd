// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
)

const exampleTable = `{"version":"2026-11-23.1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,` +
	`"models":{"stub-embed":1,"clip-l14-336":10}}`

// PUT and GET /v1/admin/credits/prices: bounds, idempotent pushes, version clashes, the current table and its
// credits.prices event. A table may be pushed while credits mode is off.
func TestCreditPricesAPI(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.Market.MinPrice, c.Market.MaxPrice = 1, 100
		c.OperatorKeys = []config.OperatorKey{{Name: "billing", Key: opKey, Scopes: []string{"credits:read", "credits:prices"}},
			{Name: "reader", Key: strings.Repeat("r", 40), Scopes: []string{"credits:read"}}}
	})
	if r := e.do("GET", "/v1/admin/credits/prices", adminKey, nil); r.status != 404 || errCode(t, r) != "not_found" {
		t.Fatalf("no table yet: %d %s", r.status, r.body)
	}
	// Market off: the push is still accepted (billing pushes first).
	r := e.do("PUT", "/v1/admin/credits/prices", opKey, []byte(exampleTable))
	var put struct {
		Version   string
		Duplicate bool
		Prices    map[string]map[string]float64
	}
	if r.status != 200 || json.Unmarshal(r.body, &put) != nil || put.Duplicate || put.Version != "2026-11-23.1" ||
		put.Prices["clip-l14-336"]["L"] != 100 || put.Prices["clip-l14-336"]["M"] != 40 || put.Prices["stub-embed"]["S"] != 1 {
		t.Fatalf("push: %d %s", r.status, r.body)
	}
	// The same table again (no effectiveAt: the stored one is kept) is a duplicate; other content is a conflict.
	if r := e.do("PUT", "/v1/admin/credits/prices", opKey, []byte(exampleTable)); r.status != 200 || !strings.Contains(string(r.body), `"duplicate":true`) {
		t.Fatalf("again: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/v1/admin/credits/prices", opKey, []byte(strings.Replace(exampleTable, `"stub-embed":1`, `"stub-embed":2`, 1))); r.status != 409 ||
		errCode(t, r) != "conflict" {
		t.Fatalf("clash: %d %s", r.status, r.body)
	}
	// Bounds and shape.
	for _, bad := range []string{
		strings.Replace(exampleTable, `"stub-embed":1`, `"stub-embed":0.5`, 1),           // below minPrice
		strings.Replace(exampleTable, `"maxPrice":100`, `"maxPrice":101`, 1),             // above maxPrice
		strings.Replace(exampleTable, `"S":1,"M":4`, `"S":4,"M":1`, 1),                   // S <= M <= L
		strings.Replace(exampleTable, `"welcomeGrant":20`, `"welcomeGrant":20,"x":1`, 1), // unknown field
		`{"version":"bad version","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":0,"models":{"a":1}}`,
	} {
		if r := e.do("PUT", "/v1/admin/credits/prices", adminKey, []byte(bad)); r.status != 400 {
			t.Errorf("%s: %d %s", bad, r.status, r.body)
		}
	}
	// A reader key may read but not push; the push scope is credits:prices.
	if r := e.do("PUT", "/v1/admin/credits/prices", strings.Repeat("r", 40), []byte(exampleTable)); r.status != 403 {
		t.Fatalf("reader pushed: %d", r.status)
	}
	// A table effective later is stored but not in force yet.
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	next := strings.Replace(strings.Replace(exampleTable, `"2026-11-23.1"`, `"2026-11-24.1","effectiveAt":"`+later+`"`, 1), `"stub-embed":1`, `"stub-embed":3`, 1)
	if r := e.do("PUT", "/v1/admin/credits/prices", adminKey, []byte(next)); r.status != 200 {
		t.Fatalf("later table: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/v1/admin/credits/prices", adminKey, []byte(next)); !strings.Contains(string(r.body), `"duplicate":true`) {
		t.Fatalf("later table again: %d %s", r.status, r.body)
	}
	r = e.do("GET", "/v1/admin/credits/prices", strings.Repeat("r", 40), nil)
	var cur struct {
		Version         string
		SizeMultipliers map[string]int
		MaxPrice        float64
		WelcomeGrant    float64
		Models          map[string]float64
		Prices          map[string]map[string]float64
		Tables          []struct{ Version string }
	}
	if r.status != 200 || json.Unmarshal(r.body, &cur) != nil || cur.Version != "2026-11-23.1" || cur.SizeMultipliers["L"] != 16 || cur.MaxPrice != 100 ||
		cur.WelcomeGrant != 20 || cur.Models["stub-embed"] != 1 || cur.Prices["stub-embed"]["M"] != 4 || len(cur.Tables) != 2 || cur.Tables[0].Version != "2026-11-24.1" {
		t.Fatalf("current: %d %s", r.status, r.body)
	}
	pt, ok := e.srv.priceTable(time.Now())
	if !ok || pt.Version != "2026-11-23.1" || pt.Welcome != 20*credits.Unit {
		t.Fatalf("priceTable %+v %v", pt, ok)
	}
	if pt, ok = e.srv.priceTable(time.Now().Add(2 * time.Hour)); !ok || pt.Version != "2026-11-24.1" {
		t.Fatalf("priceTable later %+v", pt)
	}
	// credits.prices once per version, owner 0.
	n := 0
	for _, ev := range outbox(t, e.st) {
		if ev.Type == credits.EventPrices {
			n++
			var env struct {
				Owner int64
				Data  credits.PricesData
			}
			if json.Unmarshal(ev.Body, &env) != nil || env.Owner != 0 || env.Data.Models != 2 || env.Data.Version == "" {
				t.Fatalf("event %s", ev.Body)
			}
		}
	}
	if n != 2 {
		t.Fatalf("%d credits.prices events", n)
	}
	// Outside credits mode every other credits route is market_disabled.
	if r := e.do("GET", "/v1/admin/credits", adminKey, nil); r.status != 403 || errCode(t, r) != "market_disabled" {
		t.Fatalf("status outside credits mode: %d %s", r.status, r.body)
	}
}
