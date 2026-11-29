// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type provisionFixture struct {
	s                     *Store
	owner, member, out    User
	group                 int64
	ownerNode, memberNode int64
	outNode               int64
	now                   time.Time
}

func provisionSetup(t *testing.T) *provisionFixture {
	t.Helper()
	s := open(t)
	f := &provisionFixture{s: s, now: time.Now()}
	f.owner, _ = newAccount(t, s, "powner", "")
	f.member, _ = newAccount(t, s, "pmember", "")
	f.out, _ = newAccount(t, s, "poutsider", "")
	g, err := s.CreateGroup(f.owner.Owner, "family")
	if err != nil {
		t.Fatal(err)
	}
	f.group = g.ID
	if err := s.InviteToGroup(f.owner.Owner, g.ID, "pmember"); err != nil {
		t.Fatal(err)
	}
	if err := s.AnswerGroupInvite(f.member.Owner, g.ID, true); err != nil {
		t.Fatal(err)
	}
	node := func(name string, owner int64) int64 {
		k, _, err := s.CreateKey("pepper", NewKey{Name: name, Kind: KindNode, Owner: owner})
		if err != nil {
			t.Fatal(err)
		}
		return k.ID
	}
	f.ownerNode, f.memberNode, f.outNode = node("powner.mac", f.owner.Owner), node("pmember.phone", f.member.Owner), node("poutsider.pi", f.out.Owner)
	return f
}

func (f *provisionFixture) req(recipe string) NewProvisionRequest {
	return NewProvisionRequest{Group: f.group, Requester: f.owner.Owner, RecipeID: recipe, RecipeVersion: 3,
		RecipeSHA256: strings.Repeat("a", 64), Models: []string{"m@1"}, CapacityNodes: 2, PrivacyClass: PrivacyPublicContent,
		ValidUntil: f.now.Add(7 * 24 * time.Hour), Note: "card texts"}
}

func TestProvisionRequestRules(t *testing.T) {
	f := provisionSetup(t)
	s := f.s
	bad := []func(*NewProvisionRequest){
		func(n *NewProvisionRequest) { n.Requester = f.member.Owner }, // phase 1: the group's owner only
		func(n *NewProvisionRequest) { n.PrivacyClass = PrivacyPersonal },
		func(n *NewProvisionRequest) { n.PrivacyClass = "" },
		func(n *NewProvisionRequest) { n.CreditsOffered = 5 },
		func(n *NewProvisionRequest) { n.ValidUntil = f.now.Add(31 * 24 * time.Hour) },
		func(n *NewProvisionRequest) { n.ValidUntil = f.now.Add(-time.Minute) },
		func(n *NewProvisionRequest) { n.CapacityNodes = 0 },
		func(n *NewProvisionRequest) { n.CapacityMinTPS = -1 },
		func(n *NewProvisionRequest) { n.Note = "<script>" },
		func(n *NewProvisionRequest) { n.RecipeSHA256 = "short" },
	}
	for i, mut := range bad {
		n := f.req("r")
		mut(&n)
		if _, err := s.CreateProvisionRequest(n, f.now); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
	p, err := s.CreateProvisionRequest(f.req("r1"), f.now)
	if err != nil || p.Status != ProvisionOpen || p.RequesterName != "powner" || len(p.Models) != 1 || p.CreditsOffered != 0 {
		t.Fatalf("create: %+v %v", p, err)
	}
	if _, err := s.CreateProvisionRequest(f.req("r1"), f.now); !errors.Is(err, ErrProvisionLimit) {
		t.Fatalf("second open request for the same recipe: %v", err)
	}
	for _, id := range []string{"r2", "r3"} {
		if _, err := s.CreateProvisionRequest(f.req(id), f.now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateProvisionRequest(f.req("r4"), f.now); !errors.Is(err, ErrProvisionLimit) {
		t.Fatalf("fourth open request: %v", err)
	}
	// visibility: owner and members, not outsiders
	if l, err := s.OpenProvisionRequests(f.member.Owner, f.group, f.now); err != nil || len(l) != 3 {
		t.Fatalf("member list: %d %v", len(l), err)
	}
	if _, err := s.OpenProvisionRequests(f.out.Owner, f.group, f.now); !errors.Is(err, ErrNoGroup) {
		t.Fatalf("outsider list: %v", err)
	}
	if _, err := s.ProvisionRequestFor(f.out.Owner, p.ID, f.now); !errors.Is(err, ErrNoProvisionRequest) {
		t.Fatalf("outsider details: %v", err)
	}
	// close: a member cannot, the requester can; a closed request frees a slot
	if _, err := s.CloseProvisionRequest(f.member.Owner, p.ID, f.now); err == nil {
		t.Fatal("a member closed the request")
	}
	if c, err := s.CloseProvisionRequest(f.owner.Owner, p.ID, f.now); err != nil || c.Status != ProvisionClosed || c.ClosedAt == nil {
		t.Fatalf("close: %+v %v", c, err)
	}
	if _, err := s.CloseProvisionRequest(f.owner.Owner, p.ID, f.now); !errors.Is(err, ErrProvisionNotOpen) {
		t.Fatalf("close twice: %v", err)
	}
	if _, err := s.CreateProvisionRequest(f.req("r1"), f.now); err != nil {
		t.Fatalf("after close: %v", err)
	}
}

func TestProvisionExpiry(t *testing.T) {
	f := provisionSetup(t)
	s := f.s
	n := f.req("r1")
	n.ValidUntil = f.now.Add(time.Hour)
	p, err := s.CreateProvisionRequest(n, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OptIn(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatal(err)
	}
	later := f.now.Add(2 * time.Hour)
	// computed before it is written
	if got, _ := s.ProvisionRequestFor(f.member.Owner, p.ID, later); got.Status != ProvisionExpired {
		t.Fatalf("computed status %q", got.Status)
	}
	if l, _ := s.OpenProvisionRequests(f.owner.Owner, f.group, later); len(l) != 0 {
		t.Fatalf("expired request listed as open: %+v", l)
	}
	if _, err := s.OptIn(f.owner.Owner, p.ID, f.ownerNode, ProvisionLimits{}, later); !errors.Is(err, ErrProvisionNotOpen) {
		t.Fatalf("opt-in to an expired request: %v", err)
	}
	if _, err := s.CloseProvisionRequest(f.owner.Owner, p.ID, later); !errors.Is(err, ErrProvisionNotOpen) {
		t.Fatalf("close an expired request: %v", err)
	}
	exp, err := s.ExpireProvisionRequests(later)
	if err != nil || len(exp) != 1 || exp[0].ID != p.ID {
		t.Fatalf("expire: %+v %v", exp, err)
	}
	if again, _ := s.ExpireProvisionRequests(later); len(again) != 0 {
		t.Fatalf("expired twice: %+v", again)
	}
	list, _ := s.ProvisionOptins(p.ID)
	if len(list) != 1 || list[0].Status != OptinWithdrawn || list[0].WithdrawnAt == nil {
		t.Fatalf("opt-ins after expiry: %+v", list)
	}
	// an expired request no longer counts toward the limits
	if _, err := s.CreateProvisionRequest(f.req("r1"), later); err != nil {
		t.Fatalf("new request after expiry: %v", err)
	}
}

func TestProvisionOptins(t *testing.T) {
	f := provisionSetup(t)
	s := f.s
	p, err := s.CreateProvisionRequest(f.req("r1"), f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OptIn(f.out.Owner, p.ID, f.outNode, ProvisionLimits{}, f.now); !errors.Is(err, ErrNoProvisionRequest) {
		t.Fatalf("outsider opt-in: %v", err)
	}
	if _, err := s.OptIn(f.member.Owner, p.ID, f.ownerNode, ProvisionLimits{}, f.now); err == nil {
		t.Fatal("a member opted in another owner's device")
	}
	if _, err := s.OptIn(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{MaxPerHour: 601}, f.now); err == nil {
		t.Fatal("maxPerHour 601 accepted")
	}
	x, err := s.OptIn(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{WifiOnly: true}, f.now)
	if err != nil || x.Status != OptinOffered || x.Limits.MaxPerHour != DefaultOptinMaxPerHour || !x.Limits.WifiOnly || x.Node != "pmember.phone" {
		t.Fatalf("opt-in: %+v %v", x, err)
	}
	if _, err := s.OptIn(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{}, f.now); !errors.Is(err, ErrOptinExists) {
		t.Fatalf("opt-in twice: %v", err)
	}
	// the group's owner may opt in their own devices too
	if _, err := s.OptIn(f.owner.Owner, p.ID, f.ownerNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatalf("owner opt-in: %v", err)
	}
	// limits: only the device's owner changes them
	if _, err := s.UpdateOptinLimits(f.owner.Owner, p.ID, f.memberNode, ProvisionLimits{MaxPerHour: 5}, f.now); !errors.Is(err, ErrNoOptin) {
		t.Fatalf("someone else's limits: %v", err)
	}
	u, err := s.UpdateOptinLimits(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{MaxPerHour: 5, Hours: &ProvisionHours{From: "22:00", To: "07:00"}}, f.now)
	if err != nil || u.Limits.MaxPerHour != 5 || u.Limits.Hours == nil || u.Limits.WifiOnly {
		t.Fatalf("update: %+v %v", u, err)
	}
	if c := OptinCounts(mustOptins(t, s, p.ID)); c[OptinOffered] != 2 || c[OptinWithdrawn] != 0 || len(c) != len(OptinStates) {
		t.Fatalf("counts %v", c)
	}
	// withdraw, then opt in again
	if _, err := s.WithdrawOptin(f.owner.Owner, p.ID, f.memberNode, f.now); !errors.Is(err, ErrNoOptin) {
		t.Fatalf("withdrew someone else's device: %v", err)
	}
	w, err := s.WithdrawOptin(f.member.Owner, p.ID, f.memberNode, f.now)
	if err != nil || w.Status != OptinWithdrawn || w.WithdrawnAt == nil {
		t.Fatalf("withdraw: %+v %v", w, err)
	}
	if _, err := s.WithdrawOptin(f.member.Owner, p.ID, f.memberNode, f.now); !errors.Is(err, ErrNoOptin) {
		t.Fatalf("withdraw twice: %v", err)
	}
	if _, err := s.UpdateOptinLimits(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{}, f.now); !errors.Is(err, ErrNoOptin) {
		t.Fatalf("limits of a withdrawn opt-in: %v", err)
	}
	if x, err := s.OptIn(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{}, f.now); err != nil || x.Status != OptinOffered || x.WithdrawnAt != nil {
		t.Fatalf("opt in again: %+v %v", x, err)
	}
	// leaving the group withdraws the member's opt-ins
	if err := s.AnswerGroupInvite(f.member.Owner, f.group, false); err != nil {
		t.Fatal(err)
	}
	for _, x := range mustOptins(t, s, p.ID) {
		if want := map[bool]string{true: OptinWithdrawn, false: OptinOffered}[x.Owner == f.member.Owner]; x.Status != want {
			t.Fatalf("after leaving: %+v", x)
		}
	}
	// closing withdraws the rest
	if _, err := s.CloseProvisionRequest(f.owner.Owner, p.ID, f.now); err != nil {
		t.Fatal(err)
	}
	if c := OptinCounts(mustOptins(t, s, p.ID)); c[OptinWithdrawn] != 2 {
		t.Fatalf("after close: %v", c)
	}
}

func mustOptins(t *testing.T, s *Store, id int64) []ProvisionOptin {
	t.Helper()
	l, err := s.ProvisionOptins(id)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestParseProvisionLimits(t *testing.T) {
	good := map[string]int{``: 60, `{}`: 60, `null`: 60, `{"maxPerHour":1}`: 1, `{"maxPerHour":600,"wifiOnly":true,"chargingOnly":true}`: 600,
		`{"hours":{"from":"08:00","to":"23:59"}}`: 60}
	for in, want := range good {
		l, err := ParseProvisionLimits([]byte(in))
		if err != nil || l.MaxPerHour != want {
			t.Errorf("%s: %+v %v", in, l, err)
		}
	}
	for _, in := range []string{`{"maxPerHour":601}`, `{"maxPerHour":-1}`, `{"wifiOnly":"yes"}`, `{"other":1}`, `[]`,
		`{"hours":{"from":"8:00","to":"09:00"}}`, `{"hours":{"from":"24:00","to":"09:00"}}`, `{"hours":{"from":"09:00","to":"09:00"}}`,
		`{"hours":{"from":"09:00"}}`, `{} {}`} {
		if _, err := ParseProvisionLimits([]byte(in)); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
}

func TestProvisionDeletedWithAccount(t *testing.T) {
	f := provisionSetup(t)
	s := f.s
	p, err := s.CreateProvisionRequest(f.req("r1"), f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OptIn(f.member.Owner, p.ID, f.memberNode, ProvisionLimits{}, f.now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DeleteAccount(f.member.ID, f.member.Handle, "admin", ""); err != nil {
		t.Fatal(err)
	}
	if l := mustOptins(t, s, p.ID); len(l) != 0 {
		t.Fatalf("a deleted account's opt-ins remain: %+v", l)
	}
	if _, _, err := s.DeleteAccount(f.owner.ID, f.owner.Handle, "admin", ""); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM provision_requests`).Scan(&n)
	if n != 0 {
		t.Fatalf("a deleted requester's requests remain: %d", n)
	}
}
