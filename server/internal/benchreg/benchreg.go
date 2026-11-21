// SPDX-License-Identifier: Apache-2.0

// Package benchreg turns registry results into the public benchmark registry ("what can my device run?",
// docs/DEVICE_PROBE.md "Public benchmark registry"): k-anonymous aggregates per device class × model × backend, and
// the outlier flags of the moderation page. It is pure: the caller passes the visible results (hidden results and
// excluded nodes already left out, newest first, store.Result.Trusted set).
//
// Only results of registry-trusted owners count (the operator, the admin key, the seed and the operator's own nodes
// being one owner; accounts and node keys old enough, store.TrustOwnerAge / TrustKeyAge). A cell is public only
// with at least K trusted owners, and shows exact figures only with at least 2K: below that the latencies are
// ranges and there are no counts or versions. Each node counts once per cell (its newest result); each owner's
// nodes are reduced to that owner's median first, so many nodes of one owner do not move the cell. A public cell
// never carries a node name, owner, address, free-text note of a submitter or an exact time.
package benchreg

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// DefaultK is the default minimum number of distinct trusted owners of a public cell.
const DefaultK = 5

// Class is a device class: manufacturer, model and SoC (the OS version is not part of it, so updates do not split
// a class).
type Class struct {
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
	SoC          string `json:"soc,omitempty"`
}

// Cell is one public device class × model × backend aggregate. Exact (Detailed) cells have at least 2K trusted
// owners; the others publish only the verdict, latency ranges and the owner bucket.
type Cell struct {
	Class    Class  `json:"-"`
	ClassKey string `json:"class"`
	Model    string `json:"model"`
	Backend  string `json:"backend"`
	Verdict  string `json:"verdict"` // works | tweaks | fails: the most common owner verdict (ties: the better one)
	Owners   string `json:"owners"`  // bucket: "5-9", "10-49", "50+"
	Detailed bool   `json:"detailed"`
	// Exact figures (Detailed only): owners per verdict, medians across owners of each owner's median.
	Works    *int     `json:"works,omitempty"`
	Tweaks   *int     `json:"tweaks,omitempty"`
	Fails    *int     `json:"fails,omitempty"`
	P50MS    *float64 `json:"p50ms,omitempty"`
	P95MS    *float64 `json:"p95ms,omitempty"`
	Versions []string `json:"versions,omitempty"`
	// Ranges (cells that are not Detailed): "<10 ms", "10-30 ms", … ">1 s".
	P50Range string `json:"p50Range,omitempty"`
	P95Range string `json:"p95Range,omitempty"`
	// TweakNotes are the curated tweak texts (manual results of the operator) only; submitters' notes never leave.
	TweakNotes []string `json:"tweakNotes,omitempty"`
	// When: detailed cells the Monday (UTC) of the week of the newest result, coarse cells only its month, so a
	// single new filing is harder to spot.
	Week  string `json:"week,omitempty"`
	Month string `json:"month,omitempty"`

	OwnerCount int `json:"-"` // exact, for the moderation page only
}

// Registry is the public view. Withheld (cells below K) is for the operator only.
type Registry struct {
	K        int     `json:"minOwners"`
	Classes  []Class `json:"classes"`
	Cells    []Cell  `json:"cells"`
	Withheld int     `json:"-"`
}

// LatencyRange is the published range of a latency in milliseconds.
func LatencyRange(ms float64) string {
	switch {
	case ms < 10:
		return "<10 ms"
	case ms < 30:
		return "10-30 ms"
	case ms < 100:
		return "30-100 ms"
	case ms < 300:
		return "100-300 ms"
	case ms < 1000:
		return "300 ms-1 s"
	}
	return ">1 s"
}

// OwnerBucket is the published owner count of a cell with n ≥ k owners: "k-9", "10-49", "50+" (a bucket starts at
// k when k is above its lower bound).
func OwnerBucket(n, k int) string {
	switch {
	case n >= 50:
		return fmt.Sprintf("%d+", max(50, k))
	case n >= 10:
		return fmt.Sprintf("%d-49", max(10, k))
	}
	return fmt.Sprintf("%d-9", k)
}

// slugify lowercases s and keeps letters and digits, other runs become one '-'.
func slugify(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

// ClassOf is the class of a registry device. The name is derived from manufacturer and model (never the
// submitted display name, which a submitter chooses).
func ClassOf(d store.Device) Class {
	man, mod, soc := strings.TrimSpace(d.Manufacturer), strings.TrimSpace(d.Model), strings.TrimSpace(d.SoC)
	name := man + " " + mod
	if strings.HasPrefix(strings.ToLower(mod), strings.ToLower(man)) {
		name = mod
	}
	slug := slugify(man + " " + mod + " " + soc)
	if slug == "" {
		slug = "unknown"
	}
	return Class{Slug: slug, Name: name, Manufacturer: man, Model: mod, SoC: soc}
}

// NormBackend folds spelling differences of a backend name.
func NormBackend(b string) string { return strings.ToLower(strings.TrimSpace(b)) }

// WeekOf is the Monday (UTC) of t's week, as 2006-01-02.
func WeekOf(t time.Time) string {
	t = t.UTC()
	wd := (int(t.Weekday()) + 6) % 7 // Monday = 0
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -wd)
	return d.Format("2006-01-02")
}

// MonthOf is t's UTC month as 2006-01.
func MonthOf(t time.Time) string { return t.UTC().Format("2006-01") }

// DayOf is t's UTC day as 2006-01-02.
func DayOf(t time.Time) string { return t.UTC().Format("2006-01-02") }

// Curated reports whether a result's free text may be published: a manual result of the operator.
func Curated(r store.Result) bool {
	return r.Source == "manual" && r.Owner == store.HomeOwner
}

func cellKey(r store.Result) string {
	return ClassOf(r.Device).Slug + "\x00" + r.Model + "\x00" + NormBackend(r.Backend)
}

// Median is the median of v rounded to 0.1 (nil when empty).
func Median(v []float64) *float64 {
	if len(v) == 0 {
		return nil
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	m := s[n/2]
	if n%2 == 0 {
		m = (s[n/2-1] + s[n/2]) / 2
	}
	m = math.Round(m*10) / 10
	return &m
}

// Build aggregates results (visible ones only, newest first) into the public registry with minimum trusted owner
// count k (values below 1 mean DefaultK). Untrusted and unattributed results are ignored.
func Build(results []store.Result, k int) Registry {
	if k < 1 {
		k = DefaultK
	}
	type ownerAcc struct {
		p50, p95             []float64
		works, tweaks, fails int
	}
	type acc struct {
		cell     Cell
		seen     map[string]bool // nodes already counted (newest result wins)
		owners   map[int64]*ownerAcc
		versions map[string]bool
		notes    map[string]bool
		newest   time.Time
	}
	cells := map[string]*acc{}
	var order []string
	classes := map[string]Class{}
	for _, r := range results {
		if !r.Trusted || r.Owner <= 0 {
			continue
		}
		key := cellKey(r)
		a := cells[key]
		if a == nil {
			cl := ClassOf(r.Device)
			if _, ok := classes[cl.Slug]; !ok {
				classes[cl.Slug] = cl
			}
			a = &acc{cell: Cell{Class: classes[cl.Slug], ClassKey: cl.Slug, Model: r.Model, Backend: NormBackend(r.Backend)},
				seen: map[string]bool{}, owners: map[int64]*ownerAcc{}, versions: map[string]bool{}, notes: map[string]bool{}}
			cells[key] = a
			order = append(order, key)
		}
		node := fmt.Sprintf("%d\x00%s\x00%s", r.Owner, r.Source, r.SubmittedBy)
		if a.seen[node] {
			continue // one result per node and cell: versions do not multiply
		}
		a.seen[node] = true
		o := a.owners[r.Owner]
		if o == nil {
			o = &ownerAcc{}
			a.owners[r.Owner] = o
		}
		a.versions[r.Version] = true
		switch r.Status {
		case "works":
			o.works++
		case "tweaks":
			o.tweaks++
		default:
			o.fails++
		}
		if r.Status != "fails" {
			if r.P50MS != nil && *r.P50MS > 0 {
				o.p50 = append(o.p50, *r.P50MS)
			}
			if r.P95MS != nil && *r.P95MS > 0 {
				o.p95 = append(o.p95, *r.P95MS)
			}
		}
		if Curated(r) && r.Tweaks != "" && len(a.notes) < 3 {
			a.notes[r.Tweaks] = true
		}
		if r.Date.After(a.newest) {
			a.newest = r.Date
		}
	}
	reg := Registry{K: k, Classes: []Class{}, Cells: []Cell{}}
	used := map[string]bool{}
	for _, key := range order {
		a := cells[key]
		n := len(a.owners)
		if n < k {
			reg.Withheld++
			continue
		}
		c := a.cell
		c.OwnerCount, c.Owners, c.Detailed = n, OwnerBucket(n, k), n >= 2*k
		var p50, p95 []float64
		works, tweaks, fails := 0, 0, 0
		for _, o := range a.owners {
			switch verdict(o.works, o.tweaks, o.fails) {
			case "works":
				works++
			case "tweaks":
				tweaks++
			default:
				fails++
			}
			if m := Median(o.p50); m != nil {
				p50 = append(p50, *m)
			}
			if m := Median(o.p95); m != nil {
				p95 = append(p95, *m)
			}
		}
		c.Verdict = verdict(works, tweaks, fails)
		m50, m95 := Median(p50), Median(p95)
		if c.Detailed {
			c.Works, c.Tweaks, c.Fails = &works, &tweaks, &fails
			c.P50MS, c.P95MS = m50, m95
			for v := range a.versions {
				c.Versions = append(c.Versions, v)
			}
			sort.Strings(c.Versions)
		} else {
			if m50 != nil {
				c.P50Range = LatencyRange(*m50)
			}
			if m95 != nil {
				c.P95Range = LatencyRange(*m95)
			}
		}
		for t := range a.notes {
			c.TweakNotes = append(c.TweakNotes, t)
		}
		sort.Strings(c.TweakNotes)
		if c.Detailed {
			c.Week = WeekOf(a.newest)
		} else {
			c.Month = MonthOf(a.newest)
		}
		reg.Cells = append(reg.Cells, c)
		used[c.ClassKey] = true
	}
	sort.Slice(reg.Cells, func(i, j int) bool {
		a, b := reg.Cells[i], reg.Cells[j]
		if a.Class.Name != b.Class.Name {
			return a.Class.Name < b.Class.Name
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Backend < b.Backend
	})
	for slug := range used {
		reg.Classes = append(reg.Classes, classes[slug])
	}
	sort.Slice(reg.Classes, func(i, j int) bool { return reg.Classes[i].Name < reg.Classes[j].Name })
	return reg
}

func verdict(works, tweaks, fails int) string {
	switch {
	case works >= tweaks && works >= fails && works > 0:
		return "works"
	case tweaks >= fails && tweaks > 0:
		return "tweaks"
	}
	return "fails"
}

// Class returns the class with that slug.
func (r Registry) Class(slug string) (Class, bool) {
	for _, c := range r.Classes {
		if c.Slug == slug {
			return c, true
		}
	}
	return Class{}, false
}

// CellsOfClass are the class's public cells.
func (r Registry) CellsOfClass(slug string) []Cell {
	out := []Cell{}
	for _, c := range r.Cells {
		if c.ClassKey == slug {
			out = append(out, c)
		}
	}
	return out
}

// CellsOfModel are the model's public cells.
func (r Registry) CellsOfModel(model string) []Cell {
	out := []Cell{}
	for _, c := range r.Cells {
		if c.Model == model {
			out = append(out, c)
		}
	}
	return out
}

// Models are the models with at least one public cell, sorted.
func (r Registry) Models() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, c := range r.Cells {
		if !seen[c.Model] {
			seen[c.Model] = true
			out = append(out, c.Model)
		}
	}
	sort.Strings(out)
	return out
}

// Outlier factor: a result whose p50 is more than OutlierFactor times the cell median, or less than its
// 1/OutlierFactor, is flagged (cells of at least OutlierMinResults timed results).
const (
	OutlierFactor     = 3.0
	OutlierMinResults = 3
)

// Outliers flags results far from their cell's median p50: result id → explanation. Results of every owner count
// (moderation sees what the aggregate would use); failures carry no latency and are never flagged.
func Outliers(results []store.Result) map[int64]string {
	byCell := map[string][]store.Result{}
	for _, r := range results {
		if r.Status != "fails" && r.P50MS != nil && *r.P50MS > 0 && !r.Hidden && !r.NodeExcluded {
			byCell[cellKey(r)] = append(byCell[cellKey(r)], r)
		}
	}
	out := map[int64]string{}
	for _, rs := range byCell {
		if len(rs) < OutlierMinResults {
			continue
		}
		v := make([]float64, len(rs))
		for i, r := range rs {
			v[i] = *r.P50MS
		}
		med := *Median(v)
		if med <= 0 {
			continue
		}
		for _, r := range rs {
			ratio := *r.P50MS / med
			if ratio > OutlierFactor || ratio < 1/OutlierFactor {
				out[r.ID] = "p50 " + fmtRatio(ratio) + " the cell median (" + fmtMS(med) + ")"
			}
		}
	}
	return out
}

func fmtRatio(x float64) string {
	if x >= 1 {
		return trimF(x) + "×"
	}
	return "1/" + trimF(1/x) + " of"
}

func trimF(x float64) string {
	return strings.TrimSuffix(strings.TrimSuffix(strconv.FormatFloat(x, 'f', 1, 64), "0"), ".")
}

func fmtMS(x float64) string { return trimF(x) + " ms" }
