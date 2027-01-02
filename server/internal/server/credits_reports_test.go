// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// A program reports a request with the key that made it and the X-Request-ID of the answer. Everybody else gets the
// answer of a request that never was.
func TestCreditsReportAPI(t *testing.T) {
	e, _ := marketCreditsEnv(t, func(c *config.Config) {
		c.OperatorKeys = []config.OperatorKey{{Name: "read", Key: creditsReadKey, Scopes: []string{"credits:read"}},
			{Name: "write", Key: creditsWriteKey, Scopes: []string{"credits:write"}}}
	})
	bob, carol := e.owner("bob"), e.owner("carol")
	app := e.ownerKey("bob-app", "client", bob, "stub-embed") // a scope for one model and nothing else
	other, seller := e.ownerKey("bob-other", "client", bob), e.ownerKey("carol-app", "client", carol)
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{})
	e.share("carol.tv", "stub-embed")
	e.grant(bob, "30")
	const path = "/v1/credits/reports"
	run, a := e.sealedRunTo(app, "stub-embed", "carol.tv", job, 100)
	id := run.header.Get("X-Request-ID")
	if run.status != 200 || a["charged"] != 1.0 || id == "" {
		t.Fatalf("run: %d %s, id %q", run.status, run.body, id)
	}
	report := func(key, id, reason string) (int, map[string]any) {
		t.Helper()
		return e.creditsCall("POST", path, key, fmt.Sprintf(`{"request":%q,"reason":%q}`, id, reason))
	}
	_, never := report(app, "no-such-request", "wrong")
	if !strings.Contains(fmt.Sprint(never), "A request without an answer cost nothing") {
		t.Errorf("a request that never was: %v", never)
	}
	for name, key := range map[string]string{"another key of the account": other, "the owner of the device": seller} {
		if st, m := report(key, id, "wrong"); st != 404 || fmt.Sprint(m) != fmt.Sprint(never) {
			t.Errorf("%s: %d %v, want the answer %v", name, st, m, never)
		}
	}
	for name, key := range map[string]string{"a device": e.ownerKey("bob-node", store.KindNode, bob), "the admin": adminKey} {
		if st, m := report(key, id, "wrong"); st != 403 {
			t.Errorf("%s: %d %v", name, st, m)
		}
	}
	if st, m := report(app, id, "illegal"); st != 400 || !strings.Contains(fmt.Sprint(m), "one of unreadable, incomplete, wrong, harmful, misuse") {
		t.Errorf("a reason of the other side: %d %v", st, m)
	}
	if st, m := e.creditsCall("POST", path, app, `{"request":"`+id+`","reason":"wrong","text":"what it said"}`); st != 400 {
		t.Errorf("free text: %d %v", st, m)
	}
	st, first := report(app, id, "wrong")
	if st != 200 || first["report"] != 1.0 || first["reason"] != "wrong" || first["duplicate"] != false {
		t.Fatalf("report: %d %v", st, first)
	}
	if st, m := report(app, id, "misuse"); st != 200 || m["duplicate"] != true || m["reason"] != "wrong" {
		t.Errorf("a second time: %d %v", st, m)
	}
	// It changes nothing: the next request goes to the same device and is paid, and the other person sees no sign.
	if r, a := e.sealedRunTo(app, "stub-embed", "carol.tv", job, 100); r.status != 200 || a["charged"] != 1.0 {
		t.Errorf("the next run: %d %s", r.status, r.body)
	}
	if e.balance(bob) != 28*credits.Unit {
		t.Errorf("balance %s, want the two uses paid", e.balance(bob))
	}
	if r := e.do("GET", "/v1/credits/history", seller, nil); r.status != 200 || strings.Contains(string(r.body), "report") {
		t.Errorf("the other person's history: %d %s", r.status, r.body)
	}

	tv, _, err := e.st.NodeKeyByName("carol.tv")
	if err != nil {
		t.Fatal(err)
	}
	st, list := e.creditsCall("GET", "/v1/admin/credits/reports", creditsReadKey, "")
	rows, _ := list["reports"].([]any)
	if st != 200 || len(rows) != 1 || list["next"] != 1.0 {
		t.Fatalf("operator's list: %d %v", st, list)
	}
	row := rows[0].(map[string]any)
	if row["side"] != "buyer" || row["reason"] != "wrong" || row["entry"] != first["entry"] || row["model"] != "stub-embed" || row["amount"] != 1.0 ||
		row["buyer"] != float64(bob) || row["seller"] != float64(carol) || row["earn"] == nil || row["at"] == nil || row["node"] != float64(tv) {
		t.Errorf("row %v", row)
	}
	for _, name := range []string{"bob", "carol", id, "127.0.0.1"} {
		if strings.Contains(fmt.Sprint(list), name) {
			t.Errorf("the list names %q: %v", name, list)
		}
	}
	if st, m := e.creditsCall("GET", "/v1/admin/credits/reports?after=1", creditsReadKey, ""); st != 200 || len(m["reports"].([]any)) != 0 || m["next"] != nil {
		t.Errorf("after the last: %d %v", st, m)
	}
	for q, want := range map[string]int{"?after=x": 400, "?after=-1": 400, "?limit=0": 400, "?limit=1001": 400, "?limit=1000": 200} {
		if st, _ := e.creditsCall("GET", "/v1/admin/credits/reports"+q, creditsReadKey, ""); st != want {
			t.Errorf("%s: %d, want %d", q, st, want)
		}
	}
	for name, key := range map[string]string{"another scope": creditsWriteKey, "a client key": app} {
		if st, _ := e.creditsCall("GET", "/v1/admin/credits/reports", key, ""); st != 403 {
			t.Errorf("the list with %s: %d", name, st)
		}
	}
	if st, _ := e.creditsCall("POST", "/v1/admin/credits/reports", adminKey, `{}`); st != 405 {
		t.Errorf("POST to the list: %d", st)
	}

	prefix := fmt.Sprintf("r:%d:", keyIDOf(t, e, "bob-app"))
	for i := range credits.ReportsPerDay {
		id := fmt.Sprintf("many-%04d", i)
		e.creditHold(prefix+id, bob, carol, tv, credits.Unit, credits.EarnPolicy{})
		want := 200
		if i == credits.ReportsPerDay-1 {
			want = 429
		}
		r := e.do("POST", path, app, []byte(`{"request":"`+id+`","reason":"wrong"}`))
		if wait, _ := strconv.Atoi(r.header.Get("Retry-After")); r.status != want || (want == 429) != (wait > 0 && wait <= 86400) {
			t.Fatalf("report %d: %d %s, Retry-After %d", i+2, r.status, r.body, wait)
		}
	}
	e.creditsOK()
}

// One call ends the offers of every device of the account. A request that runs then is answered and paid; the owner's
// own requests go on.
func TestCreditsStopAPI(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	bob, carol, dan := e.owner("bob"), e.owner("carol"), e.owner("dan")
	bobKey := e.ownerKey("bob-app", "client", bob)
	running, finish := make(chan struct{}, 1), make(chan struct{})
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{Seen: func(r protocol.Run) {
		running <- struct{}{}
		<-finish
	}})
	own, _ := e.sealedNode(carol, "carol.pi", fakenode.Options{})
	e.sealedNode(dan, "dan.pi", fakenode.Options{})
	for _, n := range []string{"carol.tv", "carol.pi", "dan.pi"} {
		e.share(n, "stub-embed")
	}
	e.grant(bob, "5")
	offered := func() string {
		_, ks, _ := e.sealingKeys(bobKey, "stub-embed")
		return strings.Join(nodesOf(ks), ",")
	}
	if got := offered(); !strings.Contains(got, "carol.tv") || !strings.Contains(got, "carol.pi") {
		t.Fatalf("offered %s", got)
	}
	type answer struct {
		status  int
		charged any
	}
	done := make(chan answer, 1)
	go func() {
		r, a := e.sealedRunOnly(bobKey, "stub-embed", "carol.tv", job, 100)
		done <- answer{r.status, a["charged"]}
	}()
	<-running

	for name, key := range map[string]string{"no scope": e.ownerKey("carol-run", "client", carol, "stub-embed"), "a device": e.ownerKey("carol-node", store.KindNode, carol)} {
		if st, m := e.creditsCall("POST", "/v1/credits/stop", key, ""); st != 403 {
			t.Errorf("%s: %d %v", name, st, m)
		}
	}
	key := e.ownerKey("carol-list", "client", carol, ScopeListingsWrite)
	st, m := e.creditsCall("POST", "/v1/credits/stop", key, "")
	ls, _ := m["stopped"].([]any)
	if st != 200 || m["owner"] != float64(carol) || len(ls) != 2 || ls[0].(map[string]any)["node"] != "carol.pi" || ls[0].(map[string]any)["visibility"] != "private" {
		t.Fatalf("stop: %d %v", st, m)
	}
	if got := offered(); got != "dan.pi" {
		t.Errorf("offered afterwards: %s, want only the other account's device", got)
	}
	close(finish)
	if a := <-done; a.status != 200 || a.charged != 1.0 {
		t.Errorf("the request that was running: %+v, want it answered and paid", a)
	}
	if es, err := e.st.CreditEntries(carol, 0, 10); err != nil || len(es) != 1 || es[0].Kind != credits.KindEarn {
		t.Errorf("the seller's entries %+v %v, want the earning", es, err)
	}
	if r, a := e.sealedRunTo(bobKey, "stub-embed", "carol.pi", own, 100); r.status == 200 {
		t.Errorf("a new request of a stranger: %d %v", r.status, a)
	}
	if r, a := e.sealedRunTo(e.ownerKey("carol-app", "client", carol), "stub-embed", "carol.pi", own, 100); r.status != 200 || a["charged"] != nil && a["charged"] != 0.0 {
		t.Errorf("the owner's own request: %d %s", r.status, r.body)
	}
	if st, m := e.creditsCall("POST", "/v1/credits/stop?owner="+itoa64(dan), adminKey, ""); st != 200 || len(m["stopped"].([]any)) != 1 {
		t.Errorf("the admin for one account: %d %v", st, m)
	}
	e.creditsOK()
}
