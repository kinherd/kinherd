// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"testing"
	"time"
)

func fp(v float64) *float64 { return &v }

func autoRes(node string, owner int64, backend string, p50 float64) Result {
	return Result{Model: "clip", Version: "1", Device: Device{Manufacturer: "Google", Model: "Pixel 8", OS: "Android 14"}, Backend: backend,
		Status: "works", P50MS: fp(p50), Source: "auto", SubmittedBy: node, Owner: owner, Via: ViaFrame}
}

func TestRegistryDedupePerNode(t *testing.T) {
	s := open(t)
	mustAdd := func(r Result) int64 {
		t.Helper()
		id, err := s.AddResult(r)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	mustAdd(autoRes("tv", 2, "nnapi", 10))
	mustAdd(autoRes("tv", 2, "nnapi", 11)) // replaces
	r := autoRes("tv", 2, "nnapi", 12)
	r.Device.OS = "Android 15" // a node's OS update still replaces its result
	mustAdd(r)
	mustAdd(autoRes("tv", 2, "cpu", 30))   // another backend
	mustAdd(autoRes("tv", 3, "nnapi", 13)) // same node name, another owner
	mustAdd(autoRes("phone", 2, "nnapi", 14))
	m := autoRes("admin", HomeOwner, "nnapi", 15)
	m.Source = "manual"
	mustAdd(m)
	mustAdd(m) // manual results are always added
	all, err := s.Results(Filter{Model: "clip", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 6 {
		t.Fatalf("want 6 rows, got %d: %+v", len(all), all)
	}
	per, _ := s.Results(Filter{Model: "clip", Latest: true, PerNode: true})
	if len(per) != 5 { // the two identical manual results collapse
		t.Fatalf("per node latest: %d", len(per))
	}
	for _, x := range all {
		if x.SubmittedBy == "tv" && x.Owner == 2 && x.Backend == "nnapi" && *x.P50MS != 12 {
			t.Fatalf("tv not replaced: %+v", x)
		}
		if x.Via == "" || x.Owner == 0 {
			t.Fatalf("source tag or owner missing: %+v", x)
		}
	}
	// Owner filter.
	o3, _ := s.Results(Filter{Model: "clip", Owners: []int64{3}})
	if len(o3) != 1 || o3[0].Owner != 3 {
		t.Fatalf("owner filter %+v", o3)
	}
}

func TestRegistryModeration(t *testing.T) {
	s := open(t)
	id, _ := s.AddResult(autoRes("tv", 2, "nnapi", 10))
	_, _ = s.AddResult(autoRes("phone", 3, "nnapi", 10))
	count := func(f Filter) int {
		f.Model = "clip"
		rs, err := s.Results(f)
		if err != nil {
			t.Fatal(err)
		}
		return len(rs)
	}
	a, err := s.SetResultHidden(id, true, "admin", "bogus latency")
	if err != nil || a.Action != ModHide || a.Node != "tv" || a.Owner != 2 || a.ResultID != id {
		t.Fatalf("hide %+v %v", a, err)
	}
	if count(Filter{}) != 1 || count(Filter{Moderation: true}) != 2 {
		t.Fatal("hidden result still visible")
	}
	// A resubmission of the same node and combination stays hidden.
	id2, _ := s.AddResult(autoRes("tv", 2, "nnapi", 9))
	if count(Filter{}) != 1 {
		t.Fatal("resubmission unhid the result")
	}
	if _, err := s.SetResultHidden(id2, false, "admin", ""); err != nil || count(Filter{}) != 2 {
		t.Fatalf("unhide: %v", err)
	}
	if _, err := s.SetResultHidden(99999, true, "admin", ""); err != ErrNoResult {
		t.Fatalf("unknown id: %v", err)
	}
	// Excluding a node hides all its submissions, past and future.
	if _, err := s.SetNodeExcluded("phone", 3, true, "admin", "spam"); err != nil {
		t.Fatal(err)
	}
	_, _ = s.AddResult(func() Result { r := autoRes("phone", 3, "cpu", 50); return r }())
	if count(Filter{}) != 1 {
		t.Fatalf("excluded node visible: %d", count(Filter{}))
	}
	rs, _ := s.Results(Filter{Model: "clip", Moderation: true})
	ex := 0
	for _, r := range rs {
		if r.NodeExcluded {
			ex++
		}
	}
	if ex != 2 {
		t.Fatalf("NodeExcluded flags %d", ex)
	}
	// Same node name of another owner is not excluded.
	_, _ = s.AddResult(autoRes("phone", 4, "nnapi", 10))
	if count(Filter{}) != 2 {
		t.Fatal("exclusion leaked to another owner's node")
	}
	if xs, _ := s.ExcludedNodes(); len(xs) != 1 || xs[0].Reason != "spam" {
		t.Fatalf("excluded %+v", xs)
	}
	if _, err := s.SetNodeExcluded("phone", 3, false, "admin", ""); err != nil || count(Filter{}) != 4 {
		t.Fatalf("include: %v %d", err, count(Filter{}))
	}
	if _, err := s.SetNodeExcluded("", 3, true, "admin", ""); err == nil {
		t.Fatal("empty node accepted")
	}
	log, _ := s.ModerationLog(10)
	if len(log) != 4 || log[0].Action != ModInclude || log[len(log)-1].Action != ModHide || log[len(log)-1].Reason != "bogus latency" {
		t.Fatalf("log %+v", log)
	}
}

func TestRegistryOwnerBackfill(t *testing.T) {
	s := open(t)
	day := int64(24 * 3600 * 1000)
	// "pi" was paired by owner 7 (days 0-10, revoked), then the name was reused by owner 8 (day 20 on).
	for _, q := range []string{
		`INSERT INTO keys(name,kind,prefix,hash,scopes,created_at,revoked_at,owner_id) VALUES('pi','node','x','h1','[]',0,` + fmt.Sprint(10*day) + `,7)`,
		`INSERT INTO keys(name,kind,prefix,hash,scopes,created_at,owner_id) VALUES('pi','node','x','h2','[]',` + fmt.Sprint(20*day) + `,8)`,
	} {
		if _, err := s.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// Results as filed before owners were recorded (owner defaulted to the operator, no key id).
	for i, at := range []int64{5, 15, 25} {
		r := autoRes("pi", HomeOwner, fmt.Sprint("b", i), 10)
		r.Date = time.UnixMilli(at * day)
		if _, err := s.AddResult(r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB().Exec(`UPDATE results SET key_id=0, owner_id=1; DELETE FROM meta WHERE k='registry_backfill_v2'`); err != nil {
		t.Fatal(err)
	}
	if err := migrateRegistry(s.DB()); err != nil {
		t.Fatal(err)
	}
	rs, _ := s.Results(Filter{Model: "clip"})
	got := map[string]int64{}
	for _, r := range rs {
		got[r.Backend] = r.Owner
		if r.Trusted {
			t.Fatalf("backfilled result trusted: %+v", r)
		}
	}
	// Day 5 → owner 7, day 15 → no live key: unattributed (never the operator), day 25 → owner 8.
	if got["b0"] != 7 || got["b1"] != 0 || got["b2"] != 8 {
		t.Fatalf("backfill %v", got)
	}
	if pub, _ := s.Results(Filter{Model: "clip", Owners: []int64{HomeOwner}}); len(pub) != 0 {
		t.Fatal("unattributed result counted as the operator's")
	}
}

func TestRegistryTrust(t *testing.T) {
	s := open(t)
	day := 24 * time.Hour
	mk := func(owner string, ownerAge, keyAge time.Duration, revokedAfter time.Duration, flagged bool) (int64, int64) {
		t.Helper()
		o, err := s.CreateOwner(owner)
		if err != nil {
			t.Fatal(err)
		}
		k, _, err := s.CreateKey("pepper", NewKey{Name: owner + "-node", Kind: KindNode, Owner: o.ID})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		_, _ = s.DB().Exec(`UPDATE owners SET created_at=? WHERE id=?`, now.Add(-ownerAge).UnixMilli(), o.ID)
		if flagged {
			if _, err := s.SetRegistryTrusted(o.ID, true, "admin", "known person"); err != nil {
				t.Fatal(err)
			}
		}
		_, _ = s.DB().Exec(`UPDATE keys SET created_at=? WHERE id=?`, now.Add(-keyAge).UnixMilli(), k.ID)
		if revokedAfter > 0 {
			_, _ = s.DB().Exec(`UPDATE keys SET revoked_at=? WHERE id=?`, now.Add(-keyAge+revokedAfter).UnixMilli(), k.ID)
		}
		return o.ID, k.ID
	}
	cases := []struct {
		name             string
		ownerAge, keyAge time.Duration
		revokedAfter     time.Duration
		flagged, trusted bool
	}{
		{"old", 30 * day, 10 * day, 0, true, true},
		{"unflagged", 30 * day, 10 * day, 0, false, false}, // ages alone are not enough
		{"freshacct", 13 * day, 10 * day, 0, true, false},
		{"freshkey", 30 * day, 6 * day, 0, true, false},
		{"revokedearly", 30 * day, 20 * day, 3 * day, true, false},
		{"revokedlate", 30 * day, 20 * day, 8 * day, true, true},
		{"disabled", 30 * day, 10 * day, 0, true, false},
	}
	want := map[string]bool{}
	for _, c := range cases {
		o, k := mk(c.name, c.ownerAge, c.keyAge, c.revokedAfter, c.flagged)
		if c.name == "disabled" { // a self-service account the operator disabled
			if _, err := s.DB().Exec(`INSERT INTO users(owner_id,handle,webauthn_id,status,created_at) VALUES(?,?,?,?,0)`, o, "dis", []byte("w1"), "disabled"); err != nil {
				t.Fatal(err)
			}
		}
		r := autoRes(c.name+"-node", o, "cpu", 10)
		r.KeyID = k
		if _, err := s.AddResult(r); err != nil {
			t.Fatal(err)
		}
		want[c.name+"-node"] = c.trusted
	}
	op := autoRes("admin", HomeOwner, "cpu", 10)
	op.Source = "manual"
	_, _ = s.AddResult(op)
	want["admin"] = true
	noKey := autoRes("nokey", 2, "cpu", 10) // an owner's result without a node key
	_, _ = s.AddResult(noKey)
	want["nokey"] = false
	rs, _ := s.Results(Filter{Model: "clip"})
	if len(rs) != len(want) {
		t.Fatalf("%d results", len(rs))
	}
	// Unflagging takes effect at once; the log has every change; the operator cannot be (un)flagged.
	var oldID int64
	for _, r := range rs {
		if r.SubmittedBy == "old-node" {
			oldID = r.Owner
		}
	}
	if a, err := s.SetRegistryTrusted(oldID, false, "admin", ""); err != nil || a.Action != ModUntrust {
		t.Fatal(err)
	}
	want["old-node"] = false
	if _, err := s.SetRegistryTrusted(HomeOwner, false, "admin", ""); err != ErrNoOwner {
		t.Fatalf("operator: %v", err)
	}
	if _, err := s.SetRegistryTrusted(99999, true, "admin", ""); err != ErrNoOwner {
		t.Fatalf("unknown: %v", err)
	}
	ros, _ := s.RegistryOwners()
	if len(ros) != len(cases) {
		t.Fatalf("registry owners %+v", ros)
	}
	rs, _ = s.Results(Filter{Model: "clip"})
	if len(rs) != len(want) {
		t.Fatalf("%d results", len(rs))
	}
	for _, r := range rs {
		if r.Trusted != want[r.SubmittedBy] {
			t.Errorf("%s: trusted %v", r.SubmittedBy, r.Trusted)
		}
	}
}

func TestDeviceProvenance(t *testing.T) {
	s := open(t)
	op := autoRes("admin", HomeOwner, "cpu", 10)
	op.Source, op.Device.Name, op.Device.Notes = "manual", "Pixel 8 (curated)", "operator notes"
	if _, err := s.AddResult(op); err != nil {
		t.Fatal(err)
	}
	evil := autoRes("bob-node", 5, "cpu", 10)
	evil.KeyID, evil.Device.Name, evil.Device.Notes = 9, "Bob's phone", "bob lives at 10.0.0.42"
	_, _ = s.AddResult(evil)
	nodeOnly := autoRes("bob-node", 5, "cpu", 10)
	nodeOnly.KeyID, nodeOnly.Device = 9, Device{Manufacturer: "Zeta", Model: "Phone Z", Name: "Bob's other phone"}
	_, _ = s.AddResult(nodeOnly)
	ds, _ := s.Devices()
	prov := map[string]Device{}
	for _, d := range ds {
		prov[d.Manufacturer] = d
	}
	if g := prov["Google"]; g.Name != "Pixel 8 (curated)" || g.Notes != "operator notes" || g.Provenance != ProvOperator {
		t.Fatalf("operator device overwritten: %+v", g)
	}
	if z := prov["Zeta"]; z.Name != "Zeta Phone Z" || z.Notes != "" || z.Provenance != ProvNode {
		t.Fatalf("node device: %+v", z)
	}
	// An operator submission upgrades a node-filed row; a node never downgrades it.
	up := autoRes("admin", HomeOwner, "cpu", 10)
	up.Source, up.Device = "manual", Device{Manufacturer: "Zeta", Model: "Phone Z", Name: "Zeta Z"}
	_, _ = s.AddResult(up)
	_, _ = s.AddResult(nodeOnly)
	ds, _ = s.Devices()
	for _, d := range ds {
		if d.Manufacturer == "Zeta" && (d.Provenance != ProvOperator || d.Name != "Zeta Z") {
			t.Fatalf("upgrade: %+v", d)
		}
	}
}
