// SPDX-License-Identifier: Apache-2.0

package benchreg

import (
	"fmt"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

func f(v float64) *float64 { return &v }

var pixel = store.Device{Manufacturer: "Google", Model: "Pixel 8", SoC: "Tensor G3", OS: "Android 14"}

// res is a trusted automatic result of node "n<owner>" of owner.
func res(id, owner int64, status string, p50 float64, at time.Time) store.Result {
	r := store.Result{ID: id, Model: "clip", Version: "1", Device: pixel, Backend: "NNAPI", Status: status, Source: "auto",
		SubmittedBy: fmt.Sprintf("n%d", owner), Owner: owner, Date: at, Trusted: true}
	if p50 > 0 {
		r.P50MS, r.P95MS = f(p50), f(p50*2)
	}
	return r
}

// owners returns one result per owner 2..n+1 (newest first), p50 = base + owner.
func owners(n int, base float64, at time.Time) []store.Result {
	var out []store.Result
	for i := 0; i < n; i++ {
		out = append(out, res(int64(100+i), int64(2+i), "works", base+float64(i), at))
	}
	return out
}

func TestKAnonymityThreshold(t *testing.T) {
	at := time.Date(2026, 11, 19, 15, 4, 5, 0, time.UTC) // a Thursday
	two := []store.Result{res(1, store.HomeOwner, "works", 10, at), res(2, 5, "works", 12, at)}
	reg := Build(two, 3)
	if len(reg.Cells) != 0 || reg.Withheld != 1 || len(reg.Classes) != 0 {
		t.Fatalf("2 owners published: %+v", reg)
	}
	// The operator's results count as one owner, however many (manual, seed, own nodes).
	op := append(two[:0:0], two...)
	m := res(3, store.HomeOwner, "works", 9, at)
	m.Source, m.SubmittedBy = "manual", "admin"
	op = append(op, m, res(4, store.HomeOwner, "works", 9, at))
	if reg := Build(op, 3); len(reg.Cells) != 0 {
		t.Fatalf("operator counted twice: %+v", reg.Cells)
	}
	three := append(two, res(6, 9, "tweaks", 14, at.AddDate(0, 0, -20)))
	reg = Build(three, 3)
	if len(reg.Cells) != 1 || reg.Withheld != 0 {
		t.Fatalf("3 owners withheld: %+v", reg)
	}
	c := reg.Cells[0]
	if c.OwnerCount != 3 || c.Owners != "3-9" || c.Verdict != "works" || c.Backend != "nnapi" || c.Week != "" || c.Month != "2026-11" {
		t.Fatalf("cell %+v", c)
	}
	if c.ClassKey != "google-pixel-8-tensor-g3" || c.Class.Name != "Google Pixel 8" {
		t.Fatalf("class %+v", c.Class)
	}
	if d := Build(three, 1).Cells[0]; d.Week != "2026-11-16" || d.Month != "" { // detailed: the week
		t.Fatalf("detailed date %+v", d)
	}
	if reg := Build(three, 4); len(reg.Cells) != 0 {
		t.Fatal("k=4 published 3 owners")
	}
}

func TestUntrustedDoNotCount(t *testing.T) {
	at := time.Now()
	rs := owners(5, 10, at)
	rs[0].Trusted = false // a fresh account
	if reg := Build(rs, 5); len(reg.Cells) != 0 {
		t.Fatal("untrusted owner counted toward k")
	}
	rs[0].Trusted, rs[1].Owner = true, 0 // unattributed (backfill found no key)
	if reg := Build(rs, 5); len(reg.Cells) != 0 {
		t.Fatal("unattributed result counted")
	}
	// Untrusted results do not move the figures of a public cell either.
	rs = owners(10, 10, at)
	evil := res(1, 99, "works", 5000, at)
	evil.Trusted = false
	reg := Build(append(rs, evil, evil, evil), 5)
	if len(reg.Cells) != 1 || *reg.Cells[0].P50MS != 14.5 {
		t.Fatalf("untrusted moved the median: %+v", reg.Cells)
	}
}

func TestBucketsBelowTwoK(t *testing.T) {
	at := time.Now()
	reg := Build(owners(9, 40, at), 5) // 5 ≤ 9 < 10: coarse
	c := reg.Cells[0]
	if c.Detailed || c.P50MS != nil || c.P95MS != nil || c.Works != nil || c.Versions != nil || c.P50Range != "30-100 ms" ||
		c.P95Range != "30-100 ms" || c.Owners != "5-9" {
		t.Fatalf("coarse cell %+v", c)
	}
	reg = Build(owners(10, 40, at), 5)
	c = reg.Cells[0]
	if !c.Detailed || c.P50MS == nil || *c.P50MS != 44.5 || *c.P95MS != 89 || *c.Works != 10 || len(c.Versions) != 1 || c.P50Range != "" ||
		c.Owners != "10-49" {
		t.Fatalf("detailed cell %+v", c)
	}
	for n, want := range map[int]string{5: "5-9", 9: "5-9", 10: "10-49", 49: "10-49", 50: "50+", 1000: "50+"} {
		if got := OwnerBucket(n, 5); got != want {
			t.Errorf("OwnerBucket(%d) = %s", n, got)
		}
	}
	if OwnerBucket(12, 12) != "12-49" || OwnerBucket(60, 60) != "60+" {
		t.Error("buckets below k")
	}
	for ms, want := range map[float64]string{3: "<10 ms", 10: "10-30 ms", 99.9: "30-100 ms", 250: "100-300 ms", 999: "300 ms-1 s", 4000: ">1 s"} {
		if got := LatencyRange(ms); got != want {
			t.Errorf("LatencyRange(%v) = %s", ms, got)
		}
	}
}

func TestOneResultPerNodePerOwnerMedian(t *testing.T) {
	at := time.Now()
	rs := owners(3, 10, at) // owners 2,3,4 at 10, 11, 12
	// Owner 2's node re-reports older versions (newest first already): only its newest counts.
	for v := 2; v <= 6; v++ {
		old := res(int64(200+v), 2, "fails", 900, at.Add(-time.Hour))
		old.Version = fmt.Sprint(v)
		rs = append(rs, old)
	}
	// Owner 3 runs 20 more nodes at 1000 ms: its owner median moves, its weight stays one owner.
	for i := 0; i < 20; i++ {
		x := res(int64(300+i), 3, "works", 1000, at)
		x.SubmittedBy = fmt.Sprintf("farm-%d", i)
		rs = append(rs, x)
	}
	reg := Build(rs, 3)
	c := reg.Cells[0]
	if c.OwnerCount != 3 || c.Verdict != "works" {
		t.Fatalf("cell %+v", c)
	}
	// Owner medians: 10, 1000 (owner 3: 11 and 20×1000), 12 → median 12 → range 10-30.
	if c.P50Range != "10-30 ms" {
		t.Fatalf("per-owner median: %+v", c)
	}
	if reg := Build(rs, 1); reg.Cells[0].Versions == nil || len(reg.Cells[0].Versions) != 1 || *reg.Cells[0].Fails != 0 {
		t.Fatalf("versions multiplied: %+v", reg.Cells[0])
	}
}

func TestRounding(t *testing.T) {
	for in, want := range map[string]string{
		"2026-11-16T00:00:00Z": "2026-11-16", // Monday
		"2026-11-22T23:59:59Z": "2026-11-16", // Sunday
		"2026-11-23T00:00:01Z": "2026-11-23",
		"2027-01-01T12:00:00Z": "2026-12-28", // crosses the year
	} {
		tm, _ := time.Parse(time.RFC3339, in)
		if got := WeekOf(tm); got != want {
			t.Errorf("WeekOf(%s) = %s, want %s", in, got, want)
		}
	}
	tm := time.Date(2026, 11, 19, 23, 30, 0, 0, time.FixedZone("x", -3600))
	if DayOf(tm) != "2026-11-20" {
		t.Errorf("DayOf %s", DayOf(tm))
	}
}

func TestOnlyCuratedNotes(t *testing.T) {
	at := time.Now()
	rs := []store.Result{res(1, 2, "tweaks", 10, at), res(2, 3, "tweaks", 10, at), res(3, 4, "tweaks", 10, at)}
	rs[0].Tweaks, rs[0].Notes = "ran on bob-laptop 192.168.1.9", "secret"
	cur := res(4, store.HomeOwner, "tweaks", 10, at)
	cur.Source, cur.Tweaks = "manual", "set threads=4"
	rs = append(rs, cur)
	reg := Build(rs, 3)
	if len(reg.Cells) != 1 || len(reg.Cells[0].TweakNotes) != 1 || reg.Cells[0].TweakNotes[0] != "set threads=4" {
		t.Fatalf("notes %+v", reg.Cells)
	}
}

func TestFailuresHaveNoLatency(t *testing.T) {
	at := time.Now()
	rs := []store.Result{res(1, 2, "fails", 900, at), res(2, 3, "fails", 0, at), res(3, 4, "works", 10, at)}
	c := Build(rs, 1).Cells[0]
	if c.Verdict != "fails" || *c.P50MS != 10 || *c.Fails != 2 {
		t.Fatalf("%+v", c)
	}
}

func TestOutliers(t *testing.T) {
	at := time.Now()
	rs := []store.Result{res(1, 2, "works", 10, at), res(2, 3, "works", 11, at), res(3, 4, "works", 12, at), res(4, 5, "works", 100, at),
		res(5, 6, "works", 2, at)}
	out := Outliers(rs)
	if len(out) != 2 || out[4] == "" || out[5] == "" {
		t.Fatalf("outliers %v", out)
	}
	if out[4] != "p50 9.1× the cell median (11 ms)" {
		t.Fatalf("explanation %q", out[4])
	}
	if len(Outliers(rs[3:])) != 0 {
		t.Fatal("2-result cell flagged")
	}
	rs[3].Hidden = true
	if out := Outliers(rs); out[4] != "" {
		t.Fatalf("hidden result flagged: %v", out)
	}
}
