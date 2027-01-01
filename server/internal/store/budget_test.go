// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
)

func ptr[T any](v T) *T { return &v }

func TestPeriodWindow(t *testing.T) {
	now := time.Date(2026, 11, 18, 15, 4, 5, 0, time.UTC) // a Wednesday
	for _, c := range []struct {
		period       string
		start, reset string
	}{
		{PeriodDaily, "2026-11-18T00:00:00Z", "2026-11-19T00:00:00Z"},
		{PeriodWeekly, "2026-11-16T00:00:00Z", "2026-11-23T00:00:00Z"},
		{PeriodMonthly, "2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z"},
	} {
		s, r := PeriodWindow(c.period, now)
		if s.Format(time.RFC3339) != c.start || r.Format(time.RFC3339) != c.reset {
			t.Errorf("%s: %s … %s", c.period, s.Format(time.RFC3339), r.Format(time.RFC3339))
		}
	}
	// A Sunday belongs to the week that started the Monday before; another time zone changes nothing.
	sun := time.Date(2026, 11, 22, 23, 30, 0, 0, time.FixedZone("x", -5*3600)) // Monday 04:30 UTC
	if s, _ := PeriodWindow(PeriodWeekly, sun); s.Format(time.RFC3339) != "2026-11-23T00:00:00Z" {
		t.Errorf("weekly across zones: %s", s)
	}
	if s, r := PeriodWindow(PeriodNone, now); s.Unix() != 0 || !r.IsZero() {
		t.Errorf("none: %s %s", s, r)
	}
}

// budgetKey makes an owner with credits and a client key with limits.
func budgetKey(t *testing.T, s *Store, owner, name string, lim KeyLimitsInput) (Owner, Key) {
	t.Helper()
	o, err := s.CreateOwner(owner)
	if err != nil {
		o2, err2 := s.Owners()
		if err2 != nil {
			t.Fatal(err)
		}
		for _, x := range o2 {
			if x.Name == owner {
				o = x
			}
		}
	} else if err := s.Grant(o.ID, 1000*credits.Unit, "g-"+owner, ""); err != nil {
		t.Fatal(err)
	}
	k, _, err := s.CreateKey("p", NewKey{Name: name, Owner: o.ID, Team: lim.Team, MaxBudget: lim.MaxBudget, BudgetPeriod: lim.BudgetPeriod,
		TPMLimit: lim.TPMLimit})
	if err != nil {
		t.Fatal(err)
	}
	return o, k
}

func keyHold(ref string, o Owner, k Key, amount credits.Micro) HoldRequest {
	return HoldRequest{Ref: ref, Buyer: o.ID, KeyID: k.ID, KeyName: k.Name, Model: "m", Source: HoldRelay, Amount: amount, FeeBps: 1500,
		ExpiresAt: time.Now().Add(time.Hour)}
}

func TestKeyBudgetCap(t *testing.T) {
	s := open(t)
	o, k := budgetKey(t, s, "bob", "app", KeyLimitsInput{MaxBudget: ptr(credits.Unit)}) // 1 credit
	if k.Limits == nil || k.Limits.MaxBudget == nil || *k.Limits.MaxBudget != credits.Unit || k.Limits.BudgetPeriod != PeriodNone {
		t.Fatalf("limits not stored: %+v", k.Limits)
	}
	if _, err := s.Reserve(keyHold("a", o, k, 600_000)); err != nil {
		t.Fatal(err)
	}
	_, err := s.Reserve(keyHold("b", o, k, 600_000)) // 1.2 > 1: refused, nothing reserved
	var be *BudgetError
	if !errors.As(err, &be) || !errors.Is(err, ErrBudgetExceeded) || be.Scope != "key" || be.Spent != 600_000 || be.Limit != credits.Unit {
		t.Fatalf("over budget: %v", err)
	}
	if _, err := s.HoldByRef("b"); err == nil {
		t.Fatal("refused hold was stored")
	}
	// Spend is what was charged plus what is still reserved: capturing 0.3 of 0.6 frees 0.3.
	if _, err := s.Capture("a", Settlement{Seller: HomeOwner, Amount: 300_000}); err != nil {
		t.Fatal(err)
	}
	if sp, _ := s.KeySpend(k.ID, time.Unix(0, 0)); sp != 300_000 {
		t.Fatalf("spend after capture %s", sp)
	}
	if _, err := s.Reserve(keyHold("c", o, k, 700_000)); err != nil { // exactly 1.0
		t.Fatal(err)
	}
	if _, err := s.Reserve(keyHold("d", o, k, 1)); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("1 micro over: %v", err)
	}
	// A refund frees the reservation again.
	if _, err := s.Refund("c", ""); err != nil {
		t.Fatal(err)
	}
	// A multi-use ticket reserves price × uses at once: 6 × 0.2 = 1.2 does not fit the 0.7 left.
	h := keyHold("t", o, k, 1_200_000)
	h.Source, h.Uses, h.Unit = HoldDirect, 6, 200_000
	if _, err := s.Reserve(h); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("multi-use over budget: %v", err)
	}
	h.Amount, h.Uses = 600_000, 3
	if _, err := s.Reserve(h); err != nil {
		t.Fatal(err)
	}
	checkLedger(t, s)
}

// Concurrent reservations never take a key over its cap: 50 × 0.1 against 1.0 → exactly 10.
func TestKeyBudgetConcurrent(t *testing.T) {
	s := open(t)
	o, k := budgetKey(t, s, "bob", "app", KeyLimitsInput{MaxBudget: ptr(credits.Unit)})
	var ok, over atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.Reserve(keyHold(fmt.Sprintf("c%d", i), o, k, 100_000))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrBudgetExceeded):
				over.Add(1)
			default:
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 10 || over.Load() != 40 {
		t.Fatalf("ok %d over %d", ok.Load(), over.Load())
	}
	if sp, _ := s.KeySpend(k.ID, time.Unix(0, 0)); sp != credits.Unit {
		t.Fatalf("spend %s", sp)
	}
	checkLedger(t, s)
}

// Periodic budgets count only holds created in the current UTC window, so they reset without a job.
func TestBudgetPeriods(t *testing.T) {
	s := open(t)
	o, k := budgetKey(t, s, "bob", "app", KeyLimitsInput{MaxBudget: ptr(credits.Unit), BudgetPeriod: ptr(PeriodDaily)})
	if _, err := s.Reserve(keyHold("y", o, k, credits.Unit)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(keyHold("t1", o, k, 1)); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("same day: %v", err)
	} else if be := new(BudgetError); errors.As(err, &be) && be.ResetAt.IsZero() {
		t.Fatal("periodic refusal without reset time")
	}
	start, _ := PeriodWindow(PeriodDaily, time.Now())
	if _, err := s.DB().Exec(`UPDATE holds SET created_at=? WHERE ref='y'`, start.Add(-time.Minute).UnixMilli()); err != nil { // yesterday
		t.Fatal(err)
	}
	if _, err := s.Reserve(keyHold("t2", o, k, credits.Unit)); err != nil {
		t.Fatalf("new day: %v", err)
	}
	// Monthly: yesterday counts unless it was last month.
	pm := PeriodMonthly
	if _, err := s.SetKeyLimits(k.ID, KeyLimitsInput{BudgetPeriod: &pm, MaxBudget: ptr(3 * credits.Unit)}); err != nil {
		t.Fatal(err)
	}
	ms, _ := PeriodWindow(PeriodMonthly, time.Now())
	want := 2 * credits.Unit
	if start.Equal(ms) {
		want = credits.Unit // today is the 1st: yesterday was last month
	}
	ks, _, err := s.KeyBudget(k.ID, k.Name, time.Now())
	if err != nil || ks.Spent != want || ks.Period != PeriodMonthly || ks.ResetAt == nil || *ks.Remaining != 3*credits.Unit-want {
		t.Fatalf("monthly state %+v %v", ks, err)
	}
}

func TestTeamsAndCaps(t *testing.T) {
	s := open(t)
	bob, _ := s.CreateOwner("bob")
	eve, _ := s.CreateOwner("eve")
	_ = s.Grant(bob.ID, 100*credits.Unit, "g1", "")
	team, err := s.CreateTeam(bob.ID, TeamInput{Name: ptr("ml"), MaxBudget: ptr(credits.Unit), BudgetPeriod: ptr(PeriodWeekly), RatePerMin: ptr(10),
		Models: &[]string{"clip-*"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTeam(bob.ID, TeamInput{Name: ptr("ml")}); !errors.Is(err, ErrTeamExists) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := s.CreateTeam(eve.ID, TeamInput{Name: ptr("ml")}); err != nil { // names are per owner
		t.Fatal(err)
	}
	if !team.AllowsModel("clip-l14") || team.AllowsModel("yolo") {
		t.Fatal("team allow-list")
	}
	// Other owners' teams are invisible: read, change, delete and assignment all fail as if absent.
	if _, err := s.Team(eve.ID, team.ID); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("cross-owner read: %v", err)
	}
	if _, err := s.UpdateTeam(eve.ID, team.ID, TeamInput{MaxBudget: ptr(credits.Max)}); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("cross-owner update: %v", err)
	}
	if err := s.DeleteTeam(eve.ID, team.ID); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("cross-owner delete: %v", err)
	}
	if ts, _ := s.Teams(eve.ID); len(ts) != 1 || ts[0].ID == team.ID {
		t.Fatalf("eve's teams: %+v", ts)
	}
	ek, _, _ := s.CreateKey("p", NewKey{Name: "eve-app", Owner: eve.ID})
	if _, err := s.SetKeyLimits(ek.ID, KeyLimitsInput{Team: &team.ID}); err == nil {
		t.Fatal("eve's key joined bob's team")
	}
	if _, _, err := s.CreateKey("p", NewKey{Name: "eve-app2", Owner: eve.ID, Team: &team.ID}); err == nil {
		t.Fatal("eve's new key joined bob's team")
	}
	if ks, _ := s.ListKeys(false); len(ks) != 1 {
		t.Fatalf("a refused key was created: %d keys", len(ks))
	}

	// Two keys share the team's cap; each also has its own.
	a, _, _ := s.CreateKey("p", NewKey{Name: "a", Owner: bob.ID, Team: &team.ID})
	b, _, _ := s.CreateKey("p", NewKey{Name: "b", Owner: bob.ID, Team: &team.ID, MaxBudget: ptr(credits.Unit / 2)})
	if _, err := s.Reserve(keyHold("a1", bob, a, 700_000)); err != nil {
		t.Fatal(err)
	}
	var be *BudgetError
	if _, err := s.Reserve(keyHold("b1", bob, b, 400_000)); !errors.As(err, &be) || be.Scope != "team" || be.Name != "ml" {
		t.Fatalf("team cap: %v", err)
	}
	if _, err := s.Reserve(keyHold("b2", bob, b, 300_000)); err != nil {
		t.Fatal(err)
	}
	if h, _ := s.HoldByRef("b2"); h.ID == 0 {
		t.Fatal("no hold")
	}
	var tid int64
	_ = s.DB().QueryRow(`SELECT team_id FROM holds WHERE ref='b2'`).Scan(&tid)
	if tid != team.ID {
		t.Fatalf("hold attributed to team %d", tid)
	}
	keys, teams, err := s.BudgetReport(bob.ID, "", time.Now())
	if err != nil || len(keys) != 2 || len(teams) != 1 || teams[0].Spent != credits.Unit || *teams[0].Percent != 100 {
		t.Fatalf("report: %+v %+v %v", keys, teams, err)
	}
	// Leaving the team lifts its cap (the key's own still applies); deleting the team unassigns its keys.
	zero := int64(0)
	if _, err := s.SetKeyLimits(a.ID, KeyLimitsInput{Team: &zero}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(keyHold("a2", bob, a, 500_000)); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTeam(bob.ID, team.ID); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.KeyLimitsOf(b.ID); l.Team != 0 || l.MaxBudget == nil {
		t.Fatalf("after delete: %+v", l)
	}
	// A key that moves to another owner leaves its team behind.
	t2, _ := s.CreateTeam(bob.ID, TeamInput{Name: ptr("ops")})
	if _, err := s.SetKeyLimits(b.ID, KeyLimitsInput{Team: &t2.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateKeyMarket(b.ID, KeyMarket{Owner: &eve.ID}); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.KeyLimitsOf(b.ID); l.Team != 0 {
		t.Fatalf("moved key still in bob's team: %+v", l)
	}
	checkLedger(t, s)
}

func TestValidation(t *testing.T) {
	s := open(t)
	bob, _ := s.CreateOwner("bob")
	for _, in := range []TeamInput{{Name: ptr("bad name")}, {Name: ptr("x"), BudgetPeriod: ptr("yearly")}, {Name: ptr("x"), TPMLimit: ptr(-1)},
		{Name: ptr("x"), MaxBudget: ptr(credits.Micro(-1))}, {Name: ptr("x"), Models: &[]string{"a b"}}, {Name: ptr("x"), RatePerMin: ptr(1 << 30)}} {
		if _, err := s.CreateTeam(bob.ID, in); err == nil {
			t.Errorf("accepted %+v", in)
		}
	}
	if _, _, err := s.CreateKey("p", NewKey{Name: "k", Owner: bob.ID, BudgetPeriod: ptr("hourly")}); err == nil {
		t.Error("bad period accepted")
	}
}

func TestAlertConfigAndClaims(t *testing.T) {
	s := open(t)
	bob, _ := s.CreateOwner("bob")
	c, err := s.AlertConfigOf(bob.ID)
	if err != nil || len(c.Thresholds) != 3 || c.Thresholds[1] != 80 || !c.Enabled || c.WebhookURL != "" {
		t.Fatalf("defaults %+v %v", c, err)
	}
	c.Thresholds, c.WebhookURL, c.Format = []int{90}, "https://hooks.example.com/x", AlertSlack
	if c, err = s.SetAlertConfig(c); err != nil || c.Thresholds[0] != 90 || c.Format != AlertSlack {
		t.Fatalf("set %+v %v", c, err)
	}
	c.Format = "xml"
	if _, err := s.SetAlertConfig(c); err == nil {
		t.Fatal("bad format accepted")
	}
	w := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i, want := range []bool{true, false} {
		if ok, err := s.ClaimAlert("key", 3, w, 80, 1, 1); err != nil || ok != want {
			t.Fatalf("claim %d: %v %v", i, ok, err)
		}
	}
	if ok, _ := s.ClaimAlert("key", 3, w.AddDate(0, 1, 0), 80, 1, 1); !ok {
		t.Fatal("new window did not fire")
	}
	if ok, _ := s.ClaimAlert("team", 3, w, 80, 1, 1); !ok {
		t.Fatal("team scope shares key claims")
	}
}

// A late use of a ticket whose hold was already released is charged afresh only within the budget.
func TestLateUseWithinBudget(t *testing.T) {
	s := open(t)
	o, k := budgetKey(t, s, "bob", "app", KeyLimitsInput{MaxBudget: ptr(credits.Unit)})
	h := keyHold("t:x", o, k, 600_000)
	h.Source, h.Uses, h.Unit, h.Seller = HoldDirect, 3, 200_000, HomeOwner
	if _, err := s.Reserve(h); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Refund("t:x", "expired"); err != nil { // released at expiry + grace, no use reported
		t.Fatal(err)
	}
	if _, err := s.Reserve(keyHold("r", o, k, 900_000)); err != nil { // the freed budget is used elsewhere
		t.Fatal(err)
	}
	if c, err := s.CaptureLateUse("t:x", 1, 200_000, true); !errors.Is(err, ErrBudgetExceeded) || c != 0 {
		t.Fatalf("late use over budget: %s %v", c, err)
	}
	if hh, _ := s.HoldByRef("t:x"); hh.Consumed != 1 || hh.Captured != 0 {
		t.Fatalf("late use not recorded uncharged: %+v", hh)
	}
	if c, err := s.CaptureLateUse("t:x", 2, 100_000, true); err != nil || c != 100_000 { // exactly fits
		t.Fatalf("late use within budget: %s %v", c, err)
	}
	checkLedger(t, s)
}

// KeyCaps gives what KeyBudget gives for caps that exist, nothing for the others, and does not sum the holds of a
// key and team without a cap.
func TestKeyCaps(t *testing.T) {
	s := open(t)
	now := time.Now()
	o, free := budgetKey(t, s, "alice", "alice.free", KeyLimitsInput{})
	capped, err := s.CreateTeam(o.ID, TeamInput{Name: ptr("capped"), MaxBudget: ptr(100 * credits.Unit)})
	if err != nil {
		t.Fatal(err)
	}
	uncapped, err := s.CreateTeam(o.ID, TeamInput{Name: ptr("uncapped")})
	if err != nil {
		t.Fatal(err)
	}
	limit := ptr(50 * credits.Unit)
	_, own := budgetKey(t, s, "alice", "alice.own", KeyLimitsInput{MaxBudget: limit})
	_, viaTeam := budgetKey(t, s, "alice", "alice.team", KeyLimitsInput{Team: &capped.ID})
	_, both := budgetKey(t, s, "alice", "alice.both", KeyLimitsInput{Team: &capped.ID, MaxBudget: limit, BudgetPeriod: ptr(PeriodDaily)})
	_, openTeam := budgetKey(t, s, "alice", "alice.open", KeyLimitsInput{Team: &uncapped.ID})
	for i, k := range []Key{free, own, viaTeam, both, openTeam} {
		if _, err := s.Reserve(keyHold(fmt.Sprintf("h%d", i), o, k, 3*credits.Unit)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		key           Key
		hasKey, hasTm bool
	}{{free, false, false}, {own, true, false}, {viaTeam, false, true}, {both, true, true}, {openTeam, false, false}} {
		wantKey, wantTeam, err := s.KeyBudget(c.key.ID, c.key.Name, now)
		if err != nil {
			t.Fatal(err)
		}
		ks, ts, err := s.KeyCaps(c.key.ID, c.key.Name, now)
		if err != nil || (ks != nil) != c.hasKey || (ts != nil) != c.hasTm {
			t.Fatalf("%s: key %+v team %+v %v", c.key.Name, ks, ts, err)
		}
		if ks != nil && !reflect.DeepEqual(*ks, wantKey) {
			t.Errorf("%s: key cap %+v, KeyBudget %+v", c.key.Name, *ks, wantKey)
		}
		if ts != nil && (!reflect.DeepEqual(ts, wantTeam) || ts.Spent != 6*credits.Unit) { // both team keys
			t.Errorf("%s: team cap %+v, KeyBudget %+v", c.key.Name, ts, wantTeam)
		}
	}
	if _, err := s.DB().Exec(`ALTER TABLE holds RENAME TO holds_gone`); err != nil {
		t.Fatal(err)
	}
	for _, k := range []Key{free, openTeam} {
		if ks, ts, err := s.KeyCaps(k.ID, k.Name, now); ks != nil || ts != nil || err != nil {
			t.Errorf("%s: reads the holds without a cap: %v", k.Name, err)
		}
	}
	if _, _, err := s.KeyCaps(viaTeam.ID, viaTeam.Name, now); err == nil {
		t.Error("the team's spend was not read")
	}
}
