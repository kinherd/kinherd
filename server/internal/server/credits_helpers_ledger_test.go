// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/store"
)

// Operator keys of the credits tests, one per scope.
var (
	creditsReadKey   = strings.Repeat("r", 40)
	creditsWriteKey  = strings.Repeat("w", 40)
	creditsCanaryKey = strings.Repeat("c", 40)
)

// creditsEnv is a hub in credits mode (market.enabled and market.priceTable, 15% fee) with operator keys for the
// credits scopes. Every test that uses it ends with CreditCheck.
func creditsEnv(t *testing.T, mut func(*config.Config)) *env {
	t.Helper()
	e := newEnv(t, func(c *config.Config) {
		c.Market.Enabled, c.Market.PriceTable, c.Market.FeePercent = true, true, 15
		c.OperatorKeys = []config.OperatorKey{
			{Name: "billing-read", Key: creditsReadKey, Scopes: []string{"credits:read"}},
			{Name: "billing-write", Key: creditsWriteKey, Scopes: []string{"credits:write"}},
			{Name: "canary", Key: creditsCanaryKey, Scopes: []string{"credits:canary"}},
		}
		if mut != nil {
			mut(c)
		}
	})
	t.Cleanup(func() {
		if err := e.st.CreditCheck(); err != nil {
			t.Errorf("CreditCheck: %v", err)
		}
	})
	return e
}

// creditHold reserves and settles one credit hold of price from buyer on seller's node nodeKey.
func (e *env) creditHold(ref string, buyer, seller, nodeKey int64, price credits.Micro, pol credits.EarnPolicy) store.SettleResult {
	e.t.Helper()
	if _, err := e.st.Reserve(store.HoldRequest{Ref: ref, Buyer: buyer, KeyName: "app", Model: "stub-embed", Source: store.HoldRelay, Amount: price,
		FeeBps: 1500, ExpiresAt: time.Now().Add(time.Hour), Seller: seller, NodeKey: nodeKey, SizeClass: credits.SizeS, PriceVersion: "t1"}); err != nil {
		e.t.Fatal(err)
	}
	res, err := e.st.SettleHold(ref, store.CreditSettlement{Seller: seller, NodeKey: nodeKey, Price: price, SellerSince: time.Now().AddDate(-1, 0, 0)}, pol, time.Now())
	if err != nil || !res.Settled {
		e.t.Fatalf("settle %s: %+v %v", ref, res, err)
	}
	return res
}

// creditsCall sends a JSON request and decodes the answer.
func (e *env) creditsCall(method, path, key, body string) (int, map[string]any) {
	e.t.Helper()
	var b []byte
	if body != "" {
		b = []byte(body)
	}
	r := e.do(method, path, key, b, "Content-Type", "application/json")
	var m map[string]any
	if len(r.body) > 0 {
		if err := json.Unmarshal(r.body, &m); err != nil {
			e.t.Fatalf("%s %s: not JSON (%d): %s", method, path, r.status, r.body)
		}
	}
	return r.status, m
}

func errOf(m map[string]any) string {
	if e, ok := m["error"].(map[string]any); ok {
		c, _ := e["code"].(string)
		return c
	}
	return ""
}

// creditEvents are the outbox events of one type.
func (e *env) creditEvents(typ string) []store.Event {
	e.t.Helper()
	rows, err := e.st.EventsAfter(0, 10000, store.AllOwners)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []store.Event
	for _, r := range rows {
		if r.Type == typ {
			var ev store.Event
			if err := json.Unmarshal(r.Body, &ev); err != nil {
				e.t.Fatal(err)
			}
			out = append(out, ev)
		}
	}
	return out
}

// notBuiltLedger answers ErrNotBuilt for the reads, as the stubs did.
type notBuiltLedger struct{ creditLedger }

func (notBuiltLedger) CreditEntriesAfter(int64, int, int64) ([]store.CreditEntry, error) {
	return nil, store.ErrNotBuilt
}
func (notBuiltLedger) GrantCredits(store.CreditGrant, time.Time) (store.CreditEntry, bool, error) {
	return store.CreditEntry{}, false, store.ErrNotBuilt
}
