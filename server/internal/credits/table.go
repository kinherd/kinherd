// SPDX-License-Identifier: Apache-2.0

package credits

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"kinherd.dev/hub/server/internal/jsonobj"
)

// Price tables (docs/CREDITS.md, "Size classes and prices"): the operator of a hub in price-table mode
// (market.priceTable) pushes one table of suggested per-request prices per model and size class. It counts from its
// effectiveAt, for every device whose owner set no price, and its multipliers and cap count for the others too.

// SizeClass is the size class of a request, taken from the size of its body (for a sealed request, the envelope):
// the only thing the hub can see about a sealed request's work without reading it.
type SizeClass string

// Size classes and their upper bounds in bytes (inclusive). L is everything above MediumMax, up to the hub's
// request size limit.
const (
	SizeS SizeClass = "S"
	SizeM SizeClass = "M"
	SizeL SizeClass = "L"

	SmallMax  = 64 << 10
	MediumMax = 1 << 20
)

// SizeClasses in ascending order.
var SizeClasses = []SizeClass{SizeS, SizeM, SizeL}

// ClassOf is the size class of a body of n bytes.
func ClassOf(n int) SizeClass {
	switch {
	case n <= SmallMax:
		return SizeS
	case n <= MediumMax:
		return SizeM
	}
	return SizeL
}

// Valid reports whether c is one of the size classes.
func (c SizeClass) Valid() bool { return c == SizeS || c == SizeM || c == SizeL }

// PriceTable is one pushed table of prices.
type PriceTable struct {
	Version     string              // operator-chosen, unique per hub
	EffectiveAt time.Time           // holds placed at or after this use the table
	Multipliers map[SizeClass]int64 // S, M and L; S is normally 1
	Max         Micro               // a price after the multiplier never exceeds this
	Welcome     Micro               // the welcome grant of a new account (0 = none)
	Models      map[string]Micro    // model id → what the multipliers count from: with S = 1, the suggested price of a small request
}

// Price is the suggested price of one request of size class c on model, and false when the table has no price for the model
// (a priced listing of that model is then not offered).
func (t PriceTable) Price(model string, c SizeClass) (Micro, bool) {
	base := t.Models[model]
	if base <= 0 || t.Multipliers[c] <= 0 {
		return 0, false
	}
	return t.capped(base * Micro(t.Multipliers[c])), true
}

// PriceAt is what a request of size class c costs where a small one costs small: as many times more as in the table.
func (t PriceTable) PriceAt(small Micro, c SizeClass) Micro {
	return t.capped(t.capped(small) * Micro(t.Multipliers[c]) / Micro(max(1, t.Multipliers[SizeS])))
}

func (t PriceTable) capped(p Micro) Micro {
	if t.Max > 0 {
		return min(p, t.Max)
	}
	return p
}

// PricesAt is PriceAt for every size class.
func (t PriceTable) PricesAt(small Micro) Prices {
	ps := Prices{}
	for _, c := range SizeClasses {
		ps[c] = t.PriceAt(small, c)
	}
	return ps
}

// Cheapest is the lowest price of size class c over every model in the table, 0 when the table is empty.
func (t PriceTable) Cheapest(c SizeClass) Micro {
	var low Micro
	for id := range t.Models {
		if p, ok := t.Price(id, c); ok && (low == 0 || p < low) {
			low = p
		}
	}
	return low
}

// TableJSON is the wire form of a price table: the body of PUT /v1/admin/credits/prices. Prices are credits
// (decimals with at most 6 places, as everywhere in the API).
type TableJSON struct {
	Version         string              `json:"version"`
	EffectiveAt     *time.Time          `json:"effectiveAt,omitempty"`
	SizeMultipliers map[SizeClass]int64 `json:"sizeMultipliers"`
	MaxPrice        Micro               `json:"maxPrice"`
	WelcomeGrant    Micro               `json:"welcomeGrant"`
	Models          map[string]Micro    `json:"models"`
}

// Limits of a pushed table.
const (
	MaxTableModels    = 4096
	MaxTableBody      = 256 << 10
	MaxSizeMultiplier = 1000
)

var (
	versionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	modelRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// ErrTable is the error class of ParseTable.
var ErrTable = errors.New("price table")

// ParseTable reads and checks a pushed table. Every price after its multiplier (and the cap) must lie within
// [lo, hi], the hub's market.minPrice and market.maxPrice; unknown fields are refused. now is the default
// effectiveAt.
func ParseTable(body []byte, lo, hi Micro, now time.Time) (PriceTable, error) {
	bad := func(f string, a ...any) (PriceTable, error) {
		return PriceTable{}, fmt.Errorf("%w: %s", ErrTable, fmt.Sprintf(f, a...))
	}
	if len(body) > MaxTableBody {
		return bad("at most %d bytes", MaxTableBody)
	}
	var in TableJSON
	if err := jsonobj.DecodeStrict(body, &in); err != nil {
		return bad("%v", err)
	}
	if !versionRE.MatchString(in.Version) {
		return bad("version: 1-64 characters from A-Z a-z 0-9 . _ -")
	}
	t := PriceTable{Version: in.Version, EffectiveAt: now.UTC(), Multipliers: map[SizeClass]int64{}, Max: in.MaxPrice,
		Welcome: in.WelcomeGrant, Models: map[string]Micro{}}
	if in.EffectiveAt != nil {
		t.EffectiveAt = in.EffectiveAt.UTC()
	}
	if len(in.SizeMultipliers) != len(SizeClasses) {
		return bad("sizeMultipliers: S, M and L")
	}
	prev := int64(0)
	for _, c := range SizeClasses {
		m, ok := in.SizeMultipliers[c]
		if !ok || m < 1 || m > MaxSizeMultiplier || m < prev {
			return bad("sizeMultipliers: S, M and L, whole numbers 1..%d, S <= M <= L", MaxSizeMultiplier)
		}
		t.Multipliers[c], prev = m, m
	}
	if t.Max <= 0 || t.Max < lo || t.Max > hi {
		return bad("maxPrice: within %s..%s", lo, hi)
	}
	if t.Welcome < 0 || t.Welcome > 1_000_000*Unit {
		return bad("welcomeGrant: 0..1000000")
	}
	if len(in.Models) == 0 || len(in.Models) > MaxTableModels {
		return bad("models: 1..%d", MaxTableModels)
	}
	ids := make([]string, 0, len(in.Models))
	for id := range in.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := in.Models[id]
		if !modelRE.MatchString(id) {
			return bad("models: %q is not a model id", id)
		}
		t.Models[id] = p
		for _, c := range SizeClasses {
			v, ok := t.Price(id, c)
			if !ok || v < lo || v > hi {
				return bad("models[%s]: the %s price must be within %s..%s", id, c, lo, hi)
			}
		}
	}
	return t, nil
}

// JSON is the table in its wire form (what GET /v1/admin/credits/prices answers).
func (t PriceTable) JSON() TableJSON {
	eff := t.EffectiveAt
	out := TableJSON{Version: t.Version, EffectiveAt: &eff, SizeMultipliers: map[SizeClass]int64{}, MaxPrice: t.Max,
		WelcomeGrant: t.Welcome, Models: map[string]Micro{}}
	for c, m := range t.Multipliers {
		out.SizeMultipliers[c] = m
	}
	for id, p := range t.Models {
		out.Models[id] = p
	}
	return out
}

// Prices are a price per size class, as the owner API and the account pages show them.
type Prices map[SizeClass]Micro

// PricesOf lists every model's suggested prices per size class.
func (t PriceTable) PricesOf() map[string]Prices {
	out := map[string]Prices{}
	for id := range t.Models {
		small, _ := t.Price(id, SizeS)
		out[id] = t.PricesAt(small)
	}
	return out
}

// Table is the stored wire form read back as a table, without checking it again (ParseTable checked it when it
// was pushed). A missing effectiveAt is the zero time.
func (j TableJSON) Table() PriceTable {
	t := PriceTable{Version: j.Version, Multipliers: map[SizeClass]int64{}, Max: j.MaxPrice, Welcome: j.WelcomeGrant,
		Models: map[string]Micro{}}
	if j.EffectiveAt != nil {
		t.EffectiveAt = j.EffectiveAt.UTC()
	}
	for c, m := range j.SizeMultipliers {
		t.Multipliers[c] = m
	}
	for id, p := range j.Models {
		t.Models[id] = p
	}
	return t
}
