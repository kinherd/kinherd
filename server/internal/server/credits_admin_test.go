// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

func TestCreditsAdminOutsideCreditsMode(t *testing.T) {
	for name, mut := range map[string]func(*config.Config){
		"market off":     nil,
		"no price table": func(c *config.Config) { c.Market.Enabled = true },
	} {
		e := newEnv(t, mut)
		for _, c := range [][2]string{{"GET", "/v1/admin/credits"}, {"GET", "/v1/admin/credits/entries"}, {"POST", "/v1/admin/credits/grants"},
			{"POST", "/v1/admin/credits/freezes/1/lift"}, {"GET", "/v1/admin/credits/nope"}} {
			st, m := e.creditsCall(c[0], c[1], adminKey, `{}`)
			if st != 403 || errOf(m) != "market_disabled" {
				t.Fatalf("%s: %s %s = %d %v", name, c[0], c[1], st, m)
			}
		}
	}
}

func TestCreditsAdminGrantsAdjustmentsReversals(t *testing.T) {
	e := creditsEnv(t, nil)
	buyer, seller := e.owner("buyer"), e.owner("seller")
	e.ownerKey("tv", store.KindNode, seller)
	tv, _, err := e.st.NodeKeyByName("tv")
	if err != nil {
		t.Fatal(err)
	}
	grant := fmt.Sprintf(`{"owner":%d,"credits":10,"ref":"console:op:1","memo":"test allowance","actor":"console:op"}`, buyer)
	st, m := e.creditsCall("POST", "/v1/admin/credits/grants", adminKey, grant)
	if st != 200 || m["duplicate"] != false {
		t.Fatalf("grant %d %v", st, m)
	}
	entry := m["entry"].(map[string]any)
	if entry["kind"] != "grant" || entry["tag"] != "operator" || entry["amount"] != 10.0 {
		t.Fatalf("%v", entry)
	}
	if st, m = e.creditsCall("POST", "/v1/admin/credits/grants", creditsWriteKey, grant); st != 200 || m["duplicate"] != true {
		t.Fatalf("second grant %d %v", st, m)
	}
	if st, m = e.creditsCall("POST", "/v1/admin/credits/grants", adminKey, `{"owner":999,"credits":1,"ref":"x","actor":"a"}`); st != 404 {
		t.Fatalf("unknown owner %d %v", st, m)
	}
	// Adjustments: signed, never below 0 available.
	if st, m = e.creditsCall("POST", "/v1/admin/credits/adjustments", adminKey,
		fmt.Sprintf(`{"owner":%d,"credits":-20,"reason":"correction","actor":"console:op","ref":"adj-1"}`, buyer)); st != 402 || errOf(m) != "insufficient_credits" {
		t.Fatalf("overdraw %d %v", st, m)
	}
	if st, m = e.creditsCall("POST", "/v1/admin/credits/adjustments", adminKey,
		fmt.Sprintf(`{"owner":%d,"credits":-0.5,"reason":"correction","actor":"console:op","ref":"adj-2"}`, buyer)); st != 200 || len(m["entries"].([]any)) != 1 {
		t.Fatalf("adjust %d %v", st, m)
	}
	// A pending earn, reversed.
	res := e.creditHold("r:1:x", buyer, seller, tv, 2*credits.Unit, credits.EarnPolicy{Pending: 72 * time.Hour})
	earn := res.Entries[1].ID
	rev := fmt.Sprintf(`{"entry":%d,"reason":"wrong answer","actor":"console:op","ref":"rev-1"}`, earn)
	if st, m = e.creditsCall("POST", "/v1/admin/credits/reversals", adminKey, rev); st != 200 || m["duplicate"] != false || len(m["entries"].([]any)) != 3 {
		t.Fatalf("reverse %d %v", st, m)
	}
	if st, m = e.creditsCall("POST", "/v1/admin/credits/reversals", adminKey, rev); st != 200 || m["duplicate"] != true {
		t.Fatalf("second reverse %d %v", st, m)
	}
	if st, m = e.creditsCall("POST", "/v1/admin/credits/reversals", adminKey,
		fmt.Sprintf(`{"entry":%d,"reason":"x","actor":"y","ref":"rev-2"}`, res.Entries[0].ID)); st != 409 || errOf(m) != "conflict" {
		t.Fatalf("not reversible %d %v", st, m)
	}
	if st, m = e.creditsCall("POST", "/v1/admin/credits/reversals", adminKey, `{"entry":9999,"reason":"x","actor":"y","ref":"rev-3"}`); st != 404 {
		t.Fatalf("unknown entry %d %v", st, m)
	}
	if st, m = e.creditsCall("POST", "/v1/admin/credits/adjustments", adminKey,
		fmt.Sprintf(`{"owner":%d,"credits":1,"reason":"x","actor":"y","ref":"rev-1"}`, buyer)); st != 409 {
		t.Fatalf("ref reused across kinds %d %v", st, m)
	}
	if b, _ := e.st.Balance(buyer); b != 9_500_000 {
		t.Fatalf("buyer %s", b)
	}
	// The feed: oldest first, with counterparties; next is the last id.
	st, m = e.creditsCall("GET", "/v1/admin/credits/entries?limit=2", creditsReadKey, "")
	es := m["entries"].([]any)
	if st != 200 || len(es) != 2 || es[0].(map[string]any)["kind"] != "grant" {
		t.Fatalf("entries %d %v", st, m)
	}
	next := int64(m["next"].(float64))
	st, m = e.creditsCall("GET", fmt.Sprintf("/v1/admin/credits/entries?after=%d", next), creditsReadKey, "")
	if st != 200 || len(m["entries"].([]any)) != 6 {
		t.Fatalf("rest %d %v", st, m)
	}
	spend := m["entries"].([]any)[0].(map[string]any)
	if spend["kind"] != "spend" || spend["counterparty"] != float64(seller) {
		t.Fatalf("%v", spend)
	}
	if st, m = e.creditsCall("GET", "/v1/admin/credits/entries?after=999", creditsReadKey, ""); st != 200 || m["next"] != nil {
		t.Fatalf("empty page %d %v", st, m)
	}
	st, m = e.creditsCall("GET", fmt.Sprintf("/v1/admin/credits/entries?owner=%d", seller), creditsReadKey, "")
	if st != 200 || len(m["entries"].([]any)) != 2 {
		t.Fatalf("seller feed %d %v", st, m)
	}
	for _, q := range []string{"?limit=0", "?limit=1001", "?after=x", "?owner=-3"} {
		if st, _ := e.creditsCall("GET", "/v1/admin/credits/entries"+q, adminKey, ""); st != 400 {
			t.Fatalf("%s: %d", q, st)
		}
	}
	// Balances: the platform first.
	st, m = e.creditsCall("GET", "/v1/admin/credits/balances", creditsReadKey, "")
	bs := m["balances"].([]any)
	if st != 200 || bs[0].(map[string]any)["owner"] != 0.0 {
		t.Fatalf("balances %d %v", st, m)
	}
	for _, b := range bs {
		b := b.(map[string]any)
		if b["entries"].(float64) != b["available"].(float64)+b["held"].(float64)+b["pending"].(float64)+b["frozen"].(float64) {
			t.Fatalf("%v", b)
		}
	}
	// Status.
	st, m = e.creditsCall("GET", "/v1/admin/credits", creditsReadKey, "")
	if st != 200 || m["ledger"] != "ok" || m["enabled"] != true || m["feePercent"] != 15.0 || m["issued"] != 9.5 || m["platform"] != 0.0 {
		t.Fatalf("status %d %v", st, m)
	}
	if _, ok := m["policy"].(map[string]any)["maxEarnPerDay"]; !ok {
		t.Fatalf("%v", m)
	}
	if n := len(e.creditEvents(credits.EventGranted)); n != 1 {
		t.Fatalf("%d granted events", n)
	}
}

func TestCreditsAdminFreezesAndCanary(t *testing.T) {
	e := creditsEnv(t, nil)
	buyer, seller, other := e.owner("buyer"), e.owner("seller"), e.owner("other")
	e.ownerKey("tv", store.KindNode, seller)
	tv, _, _ := e.st.NodeKeyByName("tv")
	if err := e.st.Grant(buyer, 10*credits.Unit, "g", ""); err != nil {
		t.Fatal(err)
	}
	e.creditHold("r:f", buyer, seller, tv, credits.Unit, credits.EarnPolicy{Pending: time.Hour})
	if st, m := e.creditsCall("POST", "/v1/admin/credits/freezes", adminKey,
		fmt.Sprintf(`{"owner":%d,"node":"tv","reason":"r","actor":"a","ref":"f-x"}`, other)); st != 404 {
		t.Fatalf("someone else's node %d %v", st, m)
	}
	st, m := e.creditsCall("POST", "/v1/admin/credits/freezes", creditsWriteKey,
		fmt.Sprintf(`{"owner":%d,"node":"tv","reason":"review","actor":"console:op","ref":"f-1"}`, seller))
	if st != 200 || m["duplicate"] != false {
		t.Fatalf("freeze %d %v", st, m)
	}
	fz := m["freeze"].(map[string]any)
	if fz["node"] != "tv" || fz["owner"] != float64(seller) {
		t.Fatalf("%v", fz)
	}
	if fr, _ := e.st.Frozen(seller, tv); !fr {
		t.Fatal("not frozen")
	}
	st, m = e.creditsCall("GET", "/v1/admin/credits/freezes?active=1", creditsReadKey, "")
	if st != 200 || len(m["freezes"].([]any)) != 1 {
		t.Fatalf("%d %v", st, m)
	}
	id := int64(fz["id"].(float64))
	if st, m = e.creditsCall("POST", fmt.Sprintf("/v1/admin/credits/freezes/%d/lift", id), creditsWriteKey, `{"actor":"console:op"}`); st != 200 ||
		m["freeze"].(map[string]any)["liftedBy"] != "console:op" {
		t.Fatalf("lift %d %v", st, m)
	}
	if st, _ = e.creditsCall("POST", "/v1/admin/credits/freezes/999/lift", adminKey, `{"actor":"a"}`); st != 404 {
		t.Fatalf("unknown freeze %d", st)
	}
	if st, _ = e.creditsCall("POST", "/v1/admin/credits/freezes/x/lift", adminKey, `{"actor":"a"}`); st != 404 {
		t.Fatalf("bad id %d", st)
	}
	// Canary: a pass records, a failure freezes the node.
	if st, m = e.creditsCall("POST", "/v1/admin/credits/canary", creditsCanaryKey,
		`{"node":"tv","model":"stub-embed","ok":true,"latencyMs":3.2,"ref":"p-1"}`); st != 200 || m["freeze"] != nil {
		t.Fatalf("pass %d %v", st, m)
	}
	probe := `{"node":"tv","model":"stub-embed","ok":false,"latencyMs":0.1,"reason":"wrong answer","ref":"p-2"}`
	st, m = e.creditsCall("POST", "/v1/admin/credits/canary", creditsCanaryKey, probe)
	if st != 200 || m["freeze"] == nil || m["duplicate"] != false {
		t.Fatalf("fail %d %v", st, m)
	}
	if st, m = e.creditsCall("POST", "/v1/admin/credits/canary", creditsCanaryKey, probe); st != 200 || m["duplicate"] != true {
		t.Fatalf("again %d %v", st, m)
	}
	if fr, _ := e.st.Frozen(seller, tv); !fr {
		t.Fatal("canary did not freeze")
	}
	if st, _ = e.creditsCall("POST", "/v1/admin/credits/canary", creditsCanaryKey, `{"node":"nope","model":"m","ok":true,"ref":"p-3"}`); st != 404 {
		t.Fatalf("unknown node %d", st)
	}
	if st, _ = e.creditsCall("POST", "/v1/admin/credits/canary", creditsCanaryKey, `{"node":"tv","model":"m","ref":"p-4"}`); st != 400 {
		t.Fatalf("no ok %d", st)
	}
	st, m = e.creditsCall("GET", "/v1/admin/credits/canary?limit=5", creditsReadKey, "")
	if st != 200 || len(m["results"].([]any)) != 2 {
		t.Fatalf("%d %v", st, m)
	}
	if n := len(e.creditEvents(credits.EventCanary)); n != 2 {
		t.Fatalf("%d canary events", n)
	}
}

func TestCreditsAdminValidationAndScopes(t *testing.T) {
	e := creditsEnv(t, nil)
	owner := e.owner("alice")
	for _, c := range []struct {
		method, path, key, body string
		want                    int
	}{
		{"POST", "/v1/admin/credits/grants", adminKey, fmt.Sprintf(`{"owner":%d,"credits":1,"ref":"a","actor":"x","extra":1}`, owner), 400},
		{"POST", "/v1/admin/credits/grants", adminKey, fmt.Sprintf(`{"owner":%d,"credits":1,"actor":"x"}`, owner), 400},
		{"POST", "/v1/admin/credits/grants", adminKey, fmt.Sprintf(`{"owner":%d,"credits":1,"ref":"a"}`, owner), 400},
		{"POST", "/v1/admin/credits/grants", adminKey, fmt.Sprintf(`{"owner":%d,"credits":0,"ref":"a","actor":"x"}`, owner), 400},
		{"POST", "/v1/admin/credits/grants", adminKey, fmt.Sprintf(`{"owner":%d,"credits":1.0000001,"ref":"a","actor":"x"}`, owner), 400},
		{"POST", "/v1/admin/credits/adjustments", adminKey, fmt.Sprintf(`{"owner":%d,"credits":1,"actor":"x","ref":"b"}`, owner), 400},
		{"POST", "/v1/admin/credits/freezes", adminKey, fmt.Sprintf(`{"owner":%d,"reason":"r","ref":"c"}`, owner), 400},
		{"GET", "/v1/admin/credits/grants", adminKey, "", 405},
		{"POST", "/v1/admin/credits", adminKey, "", 405},
		{"GET", "/v1/admin/credits/nope", adminKey, "", 404},
		// Operator scopes: each key reaches only its own routes.
		{"GET", "/v1/admin/credits/entries", creditsReadKey, "", 200},
		{"POST", "/v1/admin/credits/grants", creditsReadKey, fmt.Sprintf(`{"owner":%d,"credits":1,"ref":"d","actor":"x"}`, owner), 403},
		{"GET", "/v1/admin/credits/entries", creditsWriteKey, "", 403},
		{"POST", "/v1/admin/credits/grants", creditsWriteKey, fmt.Sprintf(`{"owner":%d,"credits":1,"ref":"d","actor":"x"}`, owner), 200},
		{"GET", "/v1/admin/credits/canary", creditsCanaryKey, "", 403},
		{"POST", "/v1/admin/credits/adjustments", creditsCanaryKey, fmt.Sprintf(`{"owner":%d,"credits":1,"reason":"r","actor":"x","ref":"e"}`, owner), 403},
		{"GET", "/v1/admin/keys", creditsReadKey, "", 403},
	} {
		if st, m := e.creditsCall(c.method, c.path, c.key, c.body); st != c.want {
			t.Fatalf("%s %s (%.4s): %d %v, want %d", c.method, c.path, c.key, st, m, c.want)
		}
	}
	// A ledger that is not built yet answers 503.
	e.srv.setLedger(notBuiltLedger{e.st})
	if st, m := e.creditsCall("GET", "/v1/admin/credits/entries", adminKey, ""); st != 503 || errOf(m) != "unavailable" {
		t.Fatalf("not built %d %v", st, m)
	}
}
