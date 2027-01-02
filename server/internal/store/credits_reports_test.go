// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

// use settles one use at f.now and returns the buyer's and the seller's entry.
func (f *creditFix) use(ref string) (spend, earn int64) {
	f.t.Helper()
	f.reserve(ref, c1)
	res, err := f.s.SettleHold(ref, f.settlement(c1), credits.EarnPolicy{}, f.now)
	if err != nil || !res.Settled {
		f.t.Fatalf("settle %s: %+v %v", ref, res, err)
	}
	for _, e := range res.Entries {
		switch e.Kind {
		case credits.KindSpend:
			spend = e.ID
		case credits.KindEarn:
			earn = e.ID
		}
	}
	return spend, earn
}

// Both people of a use report it, each with the entry of their own and once; nobody else can, and no other entry.
func TestReportUse(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	spend, earn := f.use("r:1:use-0001")
	for name, c := range map[string]struct{ owner, entry int64 }{
		"a stranger": {f.seller2, spend}, "the other person's entry": {f.buyer, earn}, "a grant": {f.buyer, 1}, "no entry": {f.buyer, 9999},
	} {
		if _, _, err := f.s.ReportUse(c.owner, c.entry, "wrong", f.now); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s: %v, want no rows", name, err)
		}
	}
	for side, c := range map[string]struct {
		owner, entry int64
		reason       string
	}{"buyer": {f.buyer, spend, "illegal"}, "seller": {f.seller, earn, "wrong"}} {
		if _, _, err := f.s.ReportUse(c.owner, c.entry, c.reason, f.now); !errors.Is(err, ErrCreditInput) {
			t.Errorf("the %s with a reason of the other side: %v", side, err)
		}
	}
	before := []CreditSummary{f.summary(f.buyer), f.summary(f.seller)}
	want := credits.ReportedData{Report: 1, Entry: spend, Side: "buyer", Reason: "wrong", Model: "stub-embed", SizeClass: "S", Amount: c1,
		Buyer: f.buyer, Seller: f.seller, Node: f.node, Earn: earn, At: f.now}
	if d, dup, err := f.s.ReportUse(f.buyer, spend, "wrong", f.now); err != nil || dup || d != want {
		t.Fatalf("buyer: %+v %v %v, want %+v", d, dup, err, want)
	}
	if d, dup, err := f.s.ReportUse(f.buyer, spend, "harmful", f.now.Add(time.Hour)); err != nil || !dup || d != want {
		t.Fatalf("again: %+v %v %v, want the first", d, dup, err)
	}
	want2 := want
	want2.Report, want2.Entry, want2.Side, want2.Reason, want2.Amount = 2, earn, "seller", "attack", 850_000
	if d, dup, err := f.s.ReportUse(f.seller, earn, "attack", f.now); err != nil || dup || d != want2 {
		t.Fatalf("seller: %+v %v %v, want %+v", d, dup, err, want2)
	}
	if after := []CreditSummary{f.summary(f.buyer), f.summary(f.seller)}; fmt.Sprint(before) != fmt.Sprint(after) {
		t.Errorf("a report changed a balance: %v, %v", before, after)
	}

	rs, err := f.s.CreditReports(0, 10)
	if err != nil || len(rs) != 2 || rs[0] != want || rs[1] != want2 {
		t.Fatalf("list %+v %v", rs, err)
	}
	if rs, _ := f.s.CreditReports(1, 10); len(rs) != 1 || rs[0] != want2 {
		t.Fatalf("after 1: %+v", rs)
	}
	if rs, _ := f.s.CreditReports(0, 1); len(rs) != 1 || rs[0] != want {
		t.Fatalf("limit 1: %+v", rs)
	}
	evs := f.events(credits.EventReported)
	if len(evs) != 2 || evs[0].Owner != f.buyer || evs[1].Owner != f.seller {
		t.Fatalf("events %+v, want one for each report", evs)
	}
	var d credits.ReportedData
	if b, _ := json.Marshal(evs[0].Data); json.Unmarshal(b, &d) != nil || d != want {
		t.Errorf("event data %+v, want the row of the list", d)
	}
	if m, err := f.s.ReportedBy(f.buyer, 0, 100); err != nil || len(m) != 1 || m[spend] != "wrong" {
		t.Errorf("the buyer's own reports: %v %v", m, err)
	}
}

// A report and the operator's list cost the same however long the ledger is: each finds its first row by a key.
func TestReportPlans(t *testing.T) {
	s := open(t)
	for q, want := range map[string]string{
		reportEntry:   "SEARCH e USING INTEGER PRIMARY KEY (rowid=?)",
		reportRequest: "SEARCH holds USING INDEX holds_base (base_ref=?)",
		reportList:    "SEARCH r USING INTEGER PRIMARY KEY (rowid>?)",
	} {
		p := plan(t, s, q)
		if !strings.Contains(p, want) || strings.Contains(p, "SCAN ") || strings.Contains(p, "TEMP B-TREE") || strings.Contains(p, "credit_entries_kind") {
			t.Errorf("%s\nwant %q in the plan, got:\n%s", q, want, p)
		}
	}
}

// A program names the request by its X-Request-ID, and only the key that made it can.
func TestReportRequest(t *testing.T) {
	f := newCreditFix(t)
	f.grant(f.buyer, 10*c1)
	f.reserve("r:7:use-0001", c1)
	if _, err := f.s.ReleaseHold("r:7:use-0001", credits.ReleaseNotServed, f.now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.ReportRequest(f.buyer, 7, "use-0001", "wrong", f.now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a request that was not paid: %v", err)
	}
	r := f.req("r:7:use-0001#2", c1)
	r.BaseRef = "r:7:use-0001"
	if _, err := f.s.Reserve(r); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SettleHold(r.Ref, f.settlement(c1), credits.EarnPolicy{}, f.now); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		owner, key int64
		id         string
	}{"another key": {f.buyer, 8, "use-0001"}, "another account": {f.seller, 7, "use-0001"}, "another request": {f.buyer, 7, "use-0002"}, "no id": {f.buyer, 7, ""}} {
		if _, _, err := f.s.ReportRequest(c.owner, c.key, c.id, "wrong", f.now); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if d, dup, err := f.s.ReportRequest(f.buyer, 7, "use-0001", "wrong", f.now); err != nil || dup || d.Side != "buyer" || d.Seller != f.seller {
		t.Fatalf("the key's own request: %+v %v %v", d, dup, err)
	}
}

// An account can report so many uses per UTC day. A report goes when the ledger forgets the other account, and with
// the account that made it; its id is not used again.
func TestReportsAreBounded(t *testing.T) {
	f := newCreditFix(t)
	u, _ := newAccount(t, f.s, "dora", "")
	f.buyer = u.Owner
	f.grant(f.buyer, 100*c1)
	count := func() (n int) {
		if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM credit_reports`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var spends []int64
	var earn int64
	for i := range credits.ReportsPerDay + 2 {
		var s int64
		s, earn = f.use(fmt.Sprintf("r:1:use-%04d", i))
		spends = append(spends, s)
	}
	for _, s := range spends[:credits.ReportsPerDay] {
		if _, _, err := f.s.ReportUse(f.buyer, s, "wrong", f.now); err != nil {
			t.Fatal(err)
		}
	}
	over := spends[credits.ReportsPerDay]
	if _, _, err := f.s.ReportUse(f.buyer, over, "wrong", f.now); !errors.Is(err, ErrReportLimit) {
		t.Fatalf("one report too many: %v", err)
	}
	if _, dup, err := f.s.ReportUse(f.buyer, spends[0], "wrong", f.now); err != nil || !dup {
		t.Fatalf("one that was reported already is no new one: %v %v", dup, err)
	}
	if _, _, err := f.s.ReportUse(f.seller, earn, "attack", f.now); err != nil {
		t.Fatalf("the limit of one account stops another: %v", err)
	}
	if _, _, err := f.s.ReportUse(f.buyer, over, "wrong", f.now.Add(12*time.Hour)); err != nil { // midnight
		t.Fatalf("on the next day: %v", err)
	}

	if _, _, err := f.s.PruneCreditDetail(90, f.now.AddDate(0, 0, 90)); err != nil || count() != credits.ReportsPerDay+2 || len(f.events(credits.EventReported)) != count() {
		t.Fatalf("%d reports after 90 days: %v", count(), err)
	}
	if _, _, err := f.s.PruneCreditDetail(90, f.now.AddDate(0, 0, 92)); err != nil || count() != 0 {
		t.Fatalf("%d reports after the other account was forgotten: %v", count(), err)
	}
	if evs := f.events(credits.EventReported); len(evs) != 0 {
		t.Fatalf("%d events still have a report after the other account was forgotten", len(evs))
	}
	if evs := f.events(credits.EventSettled); len(evs) != credits.ReportsPerDay+2 {
		t.Fatalf("%d events of the uses, want all", len(evs))
	}
	if _, _, err := f.s.ReportUse(f.buyer, spends[credits.ReportsPerDay+1], "wrong", f.now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a use whose other account is forgotten: %v", err)
	}

	s, e := f.use("r:1:use-last")
	d, _, err := f.s.ReportUse(f.buyer, s, "wrong", f.now)
	if err != nil || d.Report != credits.ReportsPerDay+3 {
		t.Fatalf("report %d: %v, want the next id", d.Report, err)
	}
	if _, _, err := f.s.ReportUse(f.seller, e, "attack", f.now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.DeleteAccount(u.ID, "dora", "admin", ""); err != nil {
		t.Fatal(err)
	}
	if rs, err := f.s.CreditReports(0, 10); err != nil || len(rs) != 1 || rs[0].Side != "seller" {
		t.Fatalf("after the reporter's account was deleted: %+v %v", rs, err)
	}
	if evs := f.events(credits.EventReported); len(evs) != 1 || evs[0].Owner != f.seller {
		t.Fatalf("events after the reporter's account was deleted: %+v, want the one of the other person", evs)
	}
}
