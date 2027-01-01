// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"testing"
	"time"
)

func TestCallCountsLeavesOutPageViews(t *testing.T) {
	s := open(t)
	now := time.Now().UTC()
	for _, p := range []string{"/admin", "/admin/keys", "/account", "/account/devices", "/v1/admin/usage", "registry hide result 1"} {
		s.Record(Entry{Time: now, Key: "admin", Method: "GET", Endpoint: p, Status: 200})
	}
	for _, p := range []string{"/v1/models/m/run", "/administration", "/accounts", "/v1/models"} {
		s.Record(Entry{Time: now, Key: "app", Method: "POST", Endpoint: p, Status: 503})
	}
	s.Flush()
	if n, errs, err := s.CallCounts(now.Add(-time.Minute)); n != 4 || errs != 4 || err != nil {
		t.Errorf("counted %d (%d failed), %v", n, errs, err)
	}
	if rows, err := s.RecentCalls(3); err != nil || len(rows) != 3 || rows[0].Endpoint != "/v1/models" || rows[2].Endpoint != "/administration" {
		t.Errorf("recent: %+v %v", rows, err)
	}
}

func TestModelAnswered(t *testing.T) {
	s := open(t)
	for _, c := range []struct {
		e    Entry
		want bool
	}{
		{Entry{Endpoint: "/v1/models", Status: 200}, false},
		{Entry{Endpoint: "/v1/models/m/run", Model: "m", Status: 503}, false},
		{Entry{Endpoint: "/v1/route", Model: "r", Status: 200, Source: SourceTicket, Tickets: 1}, false},
		{Entry{Endpoint: "/v1/models/d/run", Model: "d", Status: 500, Source: SourceDirect}, false},
		{Entry{Endpoint: "/v1/models/m/run", Model: "m", Status: 200}, true},
	} {
		c.e.Time, c.e.Key = time.Now(), "app"
		s.Record(c.e)
		s.Flush()
		if got, err := s.ModelAnswered(); got != c.want || err != nil {
			t.Errorf("after %+v: %v %v", c.e, got, err)
		}
	}
}

// The totals and the pages hold every row, however many there are.
func TestUsageTotalsAndPages(t *testing.T) {
	s := open(t)
	today := Day(time.Now())
	tx, _ := s.DB().Begin()
	for i := range 5100 {
		if _, err := tx.Exec(`INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total) VALUES(?,?,?,10,1,0,0)`, today, "busy", fmt.Sprintf("m%05d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 450 {
		if _, err := tx.Exec(`INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total) VALUES(?,?,?,1,0,0,0)`, today, "quiet", fmt.Sprintf("m%05d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tot, err := s.UsageTotals(today)
	if err != nil || len(tot) != 2 || tot[0].Key != "busy" || tot[0].Relay != 51000 || tot[0].Errors != 5100 || tot[1].Relay != 450 {
		t.Errorf("totals %+v %v", tot, err)
	}
	seen := map[string]bool{}
	for off := 0; off < 5600; off += 100 {
		rows, n, err := s.UsagePage(today, 100, off)
		if err != nil || n != 5550 {
			t.Fatal(n, err)
		}
		for _, u := range rows {
			seen[u.Key+" "+u.Model] = true
		}
	}
	if len(seen) != 5550 {
		t.Errorf("the pages show %d of 5550 rows", len(seen))
	}
}

func TestUsagePageJoinsOwners(t *testing.T) {
	s := open(t)
	for _, owner := range []int64{0, 1} { // the dashboard and the admin API
		s.Record(Entry{Time: time.Now(), Key: "admin", Endpoint: "/v1/models", Status: 200, MS: 10 + 10*owner, Owner: owner})
	}
	s.Flush()
	rows, n, err := s.UsagePage(Day(time.Now()), 10, 0)
	if err != nil || n != 1 || len(rows) != 1 || rows[0].Requests != 2 || rows[0].AvgMS != 15 {
		t.Errorf("%d rows %+v %v", n, rows, err)
	}
}
