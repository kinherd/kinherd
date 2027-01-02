// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

func TestTeamScopesAndRateLimit(t *testing.T) {
	st, a := setup(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	a.SetClock(func() time.Time { return now })
	name, rpm := "ml", 3
	team, err := st.CreateTeam(store.HomeOwner, store.TeamInput{Name: &name, RatePerMin: &rpm, Models: &[]string{"clip-*", "yolo"}})
	if err != nil {
		t.Fatal(err)
	}
	_, s1, _ := st.CreateKey("pepper", store.NewKey{Name: "a", Scopes: []string{"clip-*", "mobilenet"}, Team: &team.ID})
	_, s2, _ := st.CreateKey("pepper", store.NewKey{Name: "b", Team: &team.ID})
	p1, p2 := a.Authenticate(s1), a.Authenticate(s2)
	if p1 == nil || p1.Team == nil || p1.Team.ID != team.ID {
		t.Fatalf("principal: %+v", p1)
	}
	// Effective access is key ∩ team.
	for id, want := range map[string]bool{"clip-l14": true, "mobilenet": false, "yolo": false} {
		if p1.Allows(id) != want {
			t.Errorf("a.Allows(%s) != %v", id, want)
		}
	}
	if !p2.Allows("yolo") || p2.Allows("mobilenet") {
		t.Error("b: team allow-list not applied")
	}
	// The team's 3/min is shared by both keys (each key alone has the default 60).
	for i, p := range []*Principal{p1, p2, p1} {
		if d := a.Admit(p); d != nil {
			t.Fatalf("request %d refused: %+v", i, d)
		}
	}
	d := a.Admit(p2)
	if d == nil || d.Code.Name != "rate_limited" || d.RetryAfter != 60 {
		t.Fatalf("team limit: %+v", d)
	}
	// Reserved ticket uses count against the team too.
	now = now.Add(time.Minute)
	if n := a.ReserveUses(p1, 10, []string{"j1"}, now.Add(time.Minute)); n != 1 { // at most half the team's headroom of 3
		t.Fatalf("reserved %d uses", n)
	}
	if a.Headroom(p2, 10) != 2 {
		t.Fatalf("team headroom ignores p1's reserved use: %d", a.Headroom(p2, 10))
	}
	a.SetUses(p1, "j1", 0)
	if a.Headroom(p2, 10) != 3 {
		t.Fatalf("headroom after release %d", a.Headroom(p2, 10))
	}
	if n := a.ReserveUses(p1, 10, []string{"j2"}, now.Add(time.Minute)); n != 1 {
		t.Fatalf("reserved %d uses", n)
	}
	a.UseReported(p1, "j2", now) // the reserved use becomes a request: 1 of 3 used, nothing reserved
	if a.Headroom(p2, 10) != 2 {
		t.Fatalf("headroom after report %d", a.Headroom(p2, 10))
	}
}

func TestTokenLimits(t *testing.T) {
	st, a := setup(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	a.SetClock(func() time.Time { return now })
	name, tpm := "ml", 1500
	team, _ := st.CreateTeam(store.HomeOwner, store.TeamInput{Name: &name, TPMLimit: &tpm})
	ktpm := 1000
	_, s1, _ := st.CreateKey("pepper", store.NewKey{Name: "a", TPMLimit: &ktpm, Team: &team.ID})
	_, s2, _ := st.CreateKey("pepper", store.NewKey{Name: "b", Team: &team.ID})
	p1, p2 := a.Authenticate(s1), a.Authenticate(s2)
	if p1.TPMLimit != 1000 {
		t.Fatalf("tpm %d", p1.TPMLimit)
	}
	if a.Admit(p1) != nil {
		t.Fatal("first request refused")
	}
	a.RecordTokens(p1, 700)
	now = now.Add(20 * time.Second)
	if a.Admit(p1) != nil { // 700 < 1000: the window is not full yet, so this one may overshoot
		t.Fatal("refused below the limit")
	}
	a.RecordTokens(p1, 600)
	d := a.Admit(p1)
	if d == nil || d.Code.Name != "token_rate_limited" || d.RetryAfter != 40 { // 700 leaves at +60 s → 600 < 1000
		t.Fatalf("key tpm: %+v", d)
	}
	// The team has 1300 of 1500: b may still go; 300 more fills it for both.
	if a.Admit(p2) != nil {
		t.Fatal("b refused below the team limit")
	}
	a.RecordTokens(p2, 300)
	if d := a.Admit(p2); d == nil || d.Code.Name != "token_rate_limited" {
		t.Fatalf("team tpm: %+v", d)
	}
	now = now.Add(41 * time.Second)
	if d := a.Admit(p1); d != nil {
		t.Fatalf("after the window moved: %+v", d)
	}
	if a.TokensLastMinute("a") != 600 {
		t.Fatalf("tokens %d", a.TokensLastMinute("a"))
	}
	// Keys without limits record nothing; the admin is never limited.
	a.RecordTokens(&Principal{Name: "x"}, 5)
	if a.TokensLastMinute("x") != 0 {
		t.Fatal("unlimited key recorded tokens")
	}
}
