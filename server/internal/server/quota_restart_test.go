// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// A hosted hub refuses plaintext before its limits count it; a restarted one counts it as little.
func TestHostedRefusalIsNotInTheDay(t *testing.T) {
	e := hostedEnv(t)
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","dailyQuota":3}`)
	for range 5 {
		for _, path := range []string{"/openai/v1/chat/completions", "/anthropic/v1/messages"} {
			if r := e.do("POST", path, key, []byte(`{}`)); r.status != 412 {
				t.Fatalf("%s: %d %s", path, r.status, r.body)
			}
		}
	}
	e.st.Flush()
	if n, err := e.st.RequestsOnDay("app", store.Day(time.Now())); err != nil || n != 0 {
		t.Errorf("%d requests today, %v", n, err)
	}
	if r := e.do("GET", "/v1/models", key, nil); r.status != 200 {
		t.Errorf("%d %s", r.status, r.body)
	}
}

// Requests refused at the daily quota are in the usage people see and not in the number a restarted hub starts from.
func TestDailyQuotaAfterRestart(t *testing.T) {
	e := newEnv(t, nil)
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","dailyQuota":3}`)
	for i := range 10 {
		if r := e.do("GET", "/v1/models", key, nil); (r.status == 200) != (i < 3) {
			t.Fatalf("request %d: %d %s", i, r.status, r.body)
		}
	}
	e.st.Flush()
	today := store.Day(time.Now())
	if u, err := e.st.UsageOf(today, store.HomeOwner); err != nil || len(u) == 0 || u[0].Key != "app" || u[0].Requests != 10 || u[0].Errors != 7 {
		t.Errorf("usage %+v %v", u, err)
	}
	restarted := auth.New(e.st, e.cfg.KeyPepper, adminKey, 60)
	p := *restarted.Authenticate(key)
	p.DailyQuota = 5
	for i := range 3 {
		if d := restarted.Admit(&p); (d == nil) != (i < 2) {
			t.Errorf("request %d after the restart, with a quota of 5 and 3 used: %+v", i, d)
		}
	}
}

// A device's report is the first a hub that was just started hears of a key: each use is in the day once, also when the
// store writes it at once.
func TestReportedUsesAreInTheDayOnce(t *testing.T) {
	for name, clock := range map[string]func(*store.Store) time.Time{
		"still queued":    func(*store.Store) time.Time { return time.Now() },
		"written at once": func(st *store.Store) time.Time { st.Flush(); return time.Now() },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			id, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","dailyQuota":10}`)
			e.srv.Auth().SetClock(func() time.Time { return clock(e.st) })
			jti := fmt.Sprintf("%032x", 1)
			now := time.Now()
			if err := e.st.RecordTickets([]store.IssuedTicket{{Jti: jti, KeyID: id, KeyName: "app", Node: "phone", Model: "m", IssuedAt: now,
				ExpiresAt: now.Add(time.Minute), Uses: 5}}); err != nil {
				t.Fatal(err)
			}
			var items []protocol.DirectUsageItem
			for seq := range 5 {
				items = append(items, protocol.DirectUsageItem{Jti: jti, Seq: seq + 1, Model: "m", Status: 200})
			}
			e.srv.ingestDirectUsage(&nodes.Node{Name: "phone"}, protocol.DirectUsage{Items: items})
			in := 0
			for range 10 {
				if r := e.do("GET", "/v1/models", key, nil); r.status == 200 {
					in++
				}
			}
			if in != 5 {
				t.Errorf("%d requests let in after 5 uses, with a quota of 10", in)
			}
		})
	}
}
