// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// capsAccount is an account with a node serving own-model and a client key.
func capsAccount(t *testing.T, latency time.Duration) (*env, store.User, string) {
	e := newEnv(t, nil)
	u := e.mkAccount("alice")
	_, tok, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.tv", Kind: store.KindNode, Owner: u.Owner})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_ = fakenode.Run(ctx, fakenode.Options{HubURL: e.ts.URL, Token: tok, Name: "alice.tv", Latency: latency,
			Models: []protocol.Model{{ID: "own-model", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"}}})
	}()
	for i := 0; !e.srv.Nodes().Has("own-model"); i++ {
		if i > 300 {
			t.Fatal("node never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, key, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.laptop", Kind: store.KindClient, Owner: u.Owner})
	if err != nil {
		t.Fatal(err)
	}
	return e, u, key
}

func quotaEvents(t *testing.T, e *env, capName string) []map[string]any {
	t.Helper()
	evs, err := e.st.EventsAfter(0, 1000, store.AllOwners)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		var m map[string]any
		_ = json.Unmarshal(ev.Body, &m)
		d, _ := m["data"].(map[string]any)
		if m["type"] == EventQuotaReached && d["cap"] == capName {
			out = append(out, d)
		}
	}
	return out
}

func TestMonthlyBytesCap(t *testing.T) {
	e, u, key := capsAccount(t, 0)
	if r := e.do("PUT", ownerPath(u, "/limits"), adminKey, []byte(`{"maxKeys":5,"maxNodes":5,"ratePerMin":0,"dailyQuota":0,"monthlyBytes":3000}`)); r.status != 200 {
		t.Fatalf("limits: %d %s", r.status, r.body)
	}
	img := jpegBytes(t)
	refused := -1
	for i := 0; i < 20; i++ {
		r := e.do("POST", "/v1/models/own-model/run", key, img)
		if r.status == http.StatusTooManyRequests {
			if errCode(t, r) != "quota_exceeded" || !strings.Contains(string(r.body), "monthly") || r.header.Get("Retry-After") == "" {
				t.Fatalf("refusal: %s", r.body)
			}
			refused = i
			break
		}
		if r.status != 200 {
			t.Fatalf("run %d: %d %s", i, r.status, r.body)
		}
	}
	if refused < 1 {
		t.Fatalf("the bytes cap never tripped (or tripped at once): %d", refused)
	}
	if n := e.srv.auth.MonthlyBytes(u.Owner); n < 3000 {
		t.Fatalf("counted %d bytes", n)
	}
	// the count survives a restart: it is re-read from the daily usage
	e.st.Flush()
	if n, _ := e.st.OwnerClientBytesSince(u.Owner, time.Now().UTC().Format("2006-01")+"-01"); n < 3000 {
		t.Fatalf("stored %d bytes", n)
	}
	evs := quotaEvents(t, e, "monthlyBytes")
	if len(evs) != 1 || evs[0]["scope"] != "account" || evs[0]["limit"].(float64) != 3000 || evs[0]["resetsAt"] == nil {
		t.Fatalf("quota.reached %v", evs)
	}
	e.do("POST", "/v1/models/own-model/run", key, img) // refused again: still one event per month
	if evs := quotaEvents(t, e, "monthlyBytes"); len(evs) != 1 {
		t.Fatalf("events %d", len(evs))
	}
	// raising the cap applies at once (the key cache is dropped)
	e.do("PUT", ownerPath(u, "/limits"), adminKey, []byte(`{"maxKeys":5,"maxNodes":5,"ratePerMin":0,"dailyQuota":0,"monthlyBytes":0}`))
	if r := e.do("POST", "/v1/models/own-model/run", key, img); r.status != 200 {
		t.Fatalf("after lifting the cap: %d", r.status)
	}
}

func TestInFlightCap(t *testing.T) {
	e, u, key := capsAccount(t, 600*time.Millisecond)
	if r := e.do("PUT", ownerPath(u, "/limits"), adminKey, []byte(`{"maxKeys":5,"maxNodes":5,"ratePerMin":0,"dailyQuota":0,"maxInFlight":1}`)); r.status != 200 {
		t.Fatalf("limits: %d %s", r.status, r.body)
	}
	// limits without the new fields keep them
	if r := e.do("PUT", ownerPath(u, "/limits"), adminKey, []byte(`{"maxKeys":5,"maxNodes":5,"ratePerMin":0,"dailyQuota":0}`)); r.status != 200 {
		t.Fatalf("limits: %d", r.status)
	}
	if l, _ := e.st.AccountLimits(u.Owner); l.MaxInFlight != 1 {
		t.Fatalf("maxInFlight dropped: %+v", l)
	}
	img := jpegBytes(t)
	var wg sync.WaitGroup
	wg.Add(1)
	var first resp
	go func() { defer wg.Done(); first = e.do("POST", "/v1/models/own-model/run", key, img) }()
	for i := 0; e.srv.auth.InFlight(u.Owner) == 0; i++ {
		if i > 300 {
			t.Fatal("the first request never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	r := e.do("GET", "/v1/models", key, nil)
	if r.status != http.StatusTooManyRequests || errCode(t, r) != "busy" || !strings.Contains(string(r.body), "in flight") {
		t.Fatalf("second request: %d %s", r.status, r.body)
	}
	wg.Wait()
	if first.status != 200 {
		t.Fatalf("first request: %d %s", first.status, first.body)
	}
	if n := e.srv.auth.InFlight(u.Owner); n != 0 {
		t.Fatalf("in flight after the end: %d", n)
	}
	if r := e.do("GET", "/v1/models", key, nil); r.status != 200 {
		t.Fatalf("after the first ended: %d", r.status)
	}
	if evs := quotaEvents(t, e, "maxInFlight"); len(evs) != 1 || evs[0]["limit"].(float64) != 1 {
		t.Fatalf("quota.reached %v", evs)
	}
	// other accounts and the admin key are not capped by alice's in-flight count
	if bad := e.do("PUT", ownerPath(u, "/limits"), adminKey, []byte(`{"maxKeys":5,"maxNodes":5,"ratePerMin":0,"dailyQuota":0,"maxInFlight":-1}`)); bad.status != 400 {
		t.Fatalf("negative cap: %d", bad.status)
	}
}

// One live WebSocket per node key: a second connection with the same key replaces the first, which is closed with
// 4409 (replaced).
func TestSecondWebSocketPerNodeKey(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {})
	tok := e.key("tv", store.KindNode, nil, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstDone := make(chan error, 1)
	go func() { firstDone <- fakenode.Run(ctx, fakenode.Options{HubURL: e.ts.URL, Token: tok, Name: "tv"}) }()
	waitNode := func() {
		for i := 0; !e.srv.Nodes().Has("stub-embed"); i++ {
			if i > 300 {
				t.Fatal("node never connected")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitNode()
	go func() { _ = fakenode.Run(ctx, fakenode.Options{HubURL: e.ts.URL, Token: tok, Name: "tv"}) }()
	select {
	case err := <-firstDone:
		var ce websocket.CloseError
		if !errors.As(err, &ce) || int(ce.Code) != protocol.CloseReplaced {
			if !strings.Contains(err.Error(), "4409") {
				t.Fatalf("first connection ended with %v, want close %d", err, protocol.CloseReplaced)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first connection was not replaced")
	}
	waitNode()
	n := 0
	for _, x := range e.srv.Nodes().Snapshot() {
		if x.Name == "tv" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d live connections for one key", n)
	}
}

// A key without limits of its own is refused by its account's: the answer and the event name the account.
func TestAccountLimitIsReportedForTheAccount(t *testing.T) {
	e, u, key := capsAccount(t, 0)
	limits := func(rate, day int) {
		t.Helper()
		body := fmt.Sprintf(`{"maxKeys":5,"maxNodes":5,"ratePerMin":%d,"dailyQuota":%d}`, rate, day)
		if r := e.do("PUT", ownerPath(u, "/limits"), adminKey, []byte(body)); r.status != 200 {
			t.Fatalf("limits: %d %s", r.status, r.body)
		}
	}
	img := jpegBytes(t)
	three := func() {
		t.Helper()
		for i := range 3 {
			if r := e.do("POST", "/v1/models/own-model/run", key, img); r.status != 200 {
				t.Fatalf("run %d: %d %s", i, r.status, r.body)
			}
		}
	}
	limits(0, 3)
	three()
	r := e.do("POST", "/v1/models/own-model/run", key, img)
	if r.status != http.StatusTooManyRequests || errCode(t, r) != "quota_exceeded" || !strings.Contains(string(r.body), "the account's daily quota of 3") {
		t.Errorf("over the day's quota: %d %s", r.status, r.body)
	}
	if evs := quotaEvents(t, e, "dailyQuota"); len(evs) != 1 || evs[0]["scope"] != "account" || evs[0]["id"] != float64(u.Owner) || evs[0]["limit"] != float64(3) {
		t.Errorf("quota.reached %v, want one for account %d", evs, u.Owner)
	}
	limits(3, 0)
	three()
	r = e.do("POST", "/v1/models/own-model/run", key, img)
	if r.status != http.StatusTooManyRequests || errCode(t, r) != "rate_limited" || !strings.Contains(string(r.body), "the account's rate limit of 3") {
		t.Errorf("over the rate limit: %d %s", r.status, r.body)
	}
}
