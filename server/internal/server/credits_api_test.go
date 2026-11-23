// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

func TestCreditsAPIOffOutsideCreditsMode(t *testing.T) {
	e := newMarketEnv(t, nil) // market on, no price table
	o := e.owner("bob")
	key := e.ownerKey("bobkey", store.KindClient, o)
	for _, p := range []string{"/v1/credits", "/v1/credits/history", "/v1/credits/daily"} {
		if r := e.do("GET", p, key, nil); r.status != 403 || !strings.Contains(string(r.body), "market_disabled") {
			t.Fatalf("%s: %d %s", p, r.status, r.body)
		}
	}
}

func TestCreditsAPIOwnerScopeAndShape(t *testing.T) {
	e, led := creditsUIEnv(t, nil)
	alice, bob := e.owner("alice"), e.owner("bob")
	ak := e.ownerKey("alice-key", store.KindClient, alice)
	nk := e.ownerKey("alice-node", store.KindNode, alice)
	next := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	led.sum[alice] = store.CreditSummary{Available: 12_500_000, Held: 1_000_000, Pending: 3_400_000, NextAvailableAt: &next,
		EarnedToday: 2_000_000, EarnCap: 1000_000_000}
	led.sum[bob] = store.CreditSummary{Available: 999_000_000}

	r := e.do("GET", "/v1/credits", ak, nil)
	if r.status != 200 {
		t.Fatalf("summary: %d %s", r.status, r.body)
	}
	var got map[string]any
	_ = json.Unmarshal([]byte(r.body), &got)
	if got["owner"].(float64) != float64(alice) || got["available"].(float64) != 12.5 || got["held"].(float64) != 1 ||
		got["pending"].(float64) != 3.4 || got["earnedToday"].(float64) != 2 || got["earnCap"].(float64) != 1000 ||
		got["nextAvailableAt"] != "2026-12-01T08:00:00Z" {
		t.Fatalf("summary %v", got)
	}
	for _, k := range []string{"frozen", "feePercent", "priceVersion", "prices"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("summary lacks %s: %s", k, r.body)
		}
	}
	if strings.Contains(string(r.body), "999") {
		t.Fatal("another owner's balance in the answer")
	}
	// a client key never reads another owner; the admin key may, with ?owner=
	if r := e.do("GET", "/v1/credits?owner="+itoa64(bob), ak, nil); !strings.Contains(string(r.body), `"owner":`+itoa64(alice)) {
		t.Fatalf("client key read another owner: %s", r.body)
	}
	if r := e.do("GET", "/v1/credits?owner="+itoa64(bob), adminKey, nil); !strings.Contains(string(r.body), `"available":999`) {
		t.Fatalf("admin ?owner=: %s", r.body)
	}
	// node keys are refused
	if r := e.do("GET", "/v1/credits", nk, nil); r.status != 403 {
		t.Fatalf("node key: %d", r.status)
	}
	if r := e.do("POST", "/v1/credits", ak, []byte("{}")); r.status != 405 {
		t.Fatalf("POST: %d", r.status)
	}
}

func TestCreditsAPIHistoryStripsAndPages(t *testing.T) {
	e, led := creditsUIEnv(t, nil)
	alice := e.owner("alice")
	ak := e.ownerKey("alice-key", store.KindClient, alice)
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	avail := at.Add(72 * time.Hour)
	for id := int64(60); id >= 1; id-- { // newest first
		e := store.CreditEntry{ID: id, Ref: "settle:r" + itoa64(id) + ":spend", Kind: credits.KindSpend, Owner: alice, Amount: -1_000_000,
			Counterparty: 77, Model: "clip-vit-b16", SizeClass: credits.SizeS, Memo: "secret memo", Actor: "policy", CreatedAt: at}
		if id == 60 {
			e.Kind, e.Amount, e.Node, e.NodeKey, e.LotState, e.AvailableAt = credits.KindEarn, 850_000, "alice.tv", 5, credits.LotPending, &avail
		}
		led.entries[alice] = append(led.entries[alice], e)
	}
	r := e.do("GET", "/v1/credits/history", ak, nil)
	if r.status != 200 {
		t.Fatalf("history: %d %s", r.status, r.body)
	}
	for _, bad := range []string{"counterparty", "ref", "actor", "memo", "secret", "settle:", `"owner"`} {
		if strings.Contains(string(r.body), bad) {
			t.Fatalf("history leaks %q: %s", bad, r.body)
		}
	}
	var h struct {
		Entries []map[string]any `json:"entries"`
		Next    *int64           `json:"next"`
	}
	_ = json.Unmarshal([]byte(r.body), &h)
	if len(h.Entries) != 50 || h.Next == nil || *h.Next != 11 {
		t.Fatalf("page: %d entries, next %v", len(h.Entries), h.Next)
	}
	first := h.Entries[0]
	if first["kind"] != "earn" || first["node"] != "alice.tv" || first["state"] != "pending" || first["amount"].(float64) != 0.85 ||
		first["availableAt"] != "2026-11-23T10:00:00Z" {
		t.Fatalf("earn entry %v", first)
	}
	if _, ok := h.Entries[1]["node"]; ok {
		t.Fatalf("a spend entry shows a node: %v", h.Entries[1])
	}
	r = e.do("GET", "/v1/credits/history?before=11&limit=200", ak, nil)
	_ = json.Unmarshal([]byte(r.body), &h)
	if len(h.Entries) != 10 || h.Next != nil {
		t.Fatalf("last page: %d, next %v", len(h.Entries), h.Next)
	}
	r = e.do("GET", "/v1/credits/history?limit=5", ak, nil)
	_ = json.Unmarshal([]byte(r.body), &h)
	if len(h.Entries) != 5 || *h.Next != 56 {
		t.Fatalf("limit 5: %d, next %v", len(h.Entries), h.Next)
	}
}

func TestCreditsAPIDailyAndLedgerDown(t *testing.T) {
	e, led := creditsUIEnv(t, nil)
	alice := e.owner("alice")
	ak := e.ownerKey("alice-key", store.KindClient, alice)
	r := e.do("GET", "/v1/credits/daily", ak, nil)
	if r.status != 200 || !strings.Contains(string(r.body), `"days":30`) || !strings.Contains(string(r.body), `"spend":[]`) || !strings.Contains(string(r.body), `"earn":[]`) {
		t.Fatalf("empty daily: %d %s", r.status, r.body)
	}
	led.daily = store.CreditDaily{
		Spend: []store.CreditSpendDay{{Day: "2026-11-22", Model: "m", Requests: 3, Spent: 4_000_000}},
		Earn:  []store.CreditEarnDay{{Day: "2026-11-22", Node: "alice.tv", Model: "m", Requests: 2, Earned: 1_700_000, Fee: 300_000}},
	}
	r = e.do("GET", "/v1/credits/daily?days=7", ak, nil)
	if !strings.Contains(string(r.body), `"days":7`) || !strings.Contains(string(r.body), `"spent":4`) || !strings.Contains(string(r.body), `"earned":1.7`) {
		t.Fatalf("daily: %s", r.body)
	}
	led.err = store.ErrNotBuilt
	for _, p := range []string{"/v1/credits", "/v1/credits/history", "/v1/credits/daily"} {
		if r := e.do("GET", p, ak, nil); r.status != 503 {
			t.Fatalf("%s with the ledger down: %d %s", p, r.status, r.body)
		}
	}
}
