// SPDX-License-Identifier: Apache-2.0

package credits

import (
	"maps"
	"testing"
	"time"
)

func TestClassOf(t *testing.T) {
	for n, want := range map[int]SizeClass{0: SizeS, SmallMax: SizeS, SmallMax + 1: SizeM, MediumMax: SizeM, MediumMax + 1: SizeL} {
		if got := ClassOf(n); got != want {
			t.Errorf("ClassOf(%d) = %s, want %s", n, got, want)
		}
	}
}

const table = `{"version":"t1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,
	"models":{"stub-embed":1,"clip-vit-b16":10}}`

func TestParseTable(t *testing.T) {
	now := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	tb, err := ParseTable([]byte(table), Unit, 100*Unit, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		model string
		class SizeClass
		want  Micro
	}{{"stub-embed", SizeS, Unit}, {"stub-embed", SizeL, 16 * Unit}, {"clip-vit-b16", SizeM, 40 * Unit}, {"clip-vit-b16", SizeL, 100 * Unit}} {
		if p, ok := tb.Price(c.model, c.class); !ok || p != c.want {
			t.Errorf("%s %s: %s %v, want %s", c.model, c.class, p, ok, c.want)
		}
	}
	for base, want := range map[Micro]Prices{4_500_000: {SizeS: 4_500_000, SizeM: 18 * Unit, SizeL: 72 * Unit}, 12 * Unit: {SizeS: 12 * Unit, SizeM: 48 * Unit, SizeL: 100 * Unit}} {
		if got := tb.PricesAt(base); !maps.Equal(got, want) {
			t.Errorf("at %s: %v, want %v", base, got, want)
		}
	}
	double := PriceTable{Multipliers: map[SizeClass]int64{SizeS: 2, SizeM: 4, SizeL: 17}, Max: 100 * Unit, Models: map[string]Micro{"a": 10 * Unit, "b": 60 * Unit, "c": 1}}
	if got, want := double.PricesAt(12*Unit), (Prices{SizeS: 12 * Unit, SizeM: 24 * Unit, SizeL: 100 * Unit}); !maps.Equal(got, want) {
		t.Errorf("12 for a small request where S counts twice: %v, want %v", got, want)
	}
	for id, ps := range double.PricesOf() {
		for _, c := range SizeClasses {
			if p, ok := double.Price(id, c); !ok || p != ps[c] {
				t.Errorf("%s %s: the table says %s, the suggestion is %s", id, c, p, ps[c])
			}
		}
	}
	if _, ok := tb.Price("other", SizeS); ok {
		t.Error("a model without a price is priced")
	}
	if tb.Cheapest(SizeS) != Unit || tb.Welcome != 20*Unit || !tb.EffectiveAt.Equal(now) {
		t.Errorf("table %+v", tb)
	}
	for name, body := range map[string]string{
		"unknown field":   `{"version":"t","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"a":1},"x":1}`,
		"below the floor": `{"version":"t","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"a":0.5}}`,
		"max above hub":   `{"version":"t","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":101,"models":{"a":1}}`,
		"multipliers":     `{"version":"t","sizeMultipliers":{"S":4,"M":1,"L":16},"maxPrice":100,"models":{"a":1}}`,
		"bad model":       `{"version":"t","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"A b":1}}`,
		"bad version":     `{"version":"","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"a":1}}`,
	} {
		if _, err := ParseTable([]byte(body), Unit, 100*Unit, now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSplit(t *testing.T) {
	for _, c := range []struct {
		price, earn, fee Micro
		bps              int64
	}{{Unit, 850_000, 150_000, 1500}, {1, 0, 1, 1500}, {7, 5, 2, 1500}, {Unit, Unit, 0, 0}} {
		e, f := Split(c.price, c.bps)
		if e != c.earn || f != c.fee || e+f != c.price {
			t.Errorf("Split(%d, %d) = %d, %d", c.price, c.bps, e, f)
		}
	}
	p := EarnPolicy{Pending: 72 * time.Hour, PendingYoung: 14 * 24 * time.Hour, YoungAge: 30 * 24 * time.Hour, MaxPerDay: 1000 * Unit, PairShare: 25}
	now := time.Now()
	if p.PendingFor(now.Add(-24*time.Hour), now) != 14*24*time.Hour || p.PendingFor(now.Add(-60*24*time.Hour), now) != 72*time.Hour {
		t.Error("pending windows")
	}
	if p.PairCap() != 250*Unit {
		t.Error("pair cap")
	}
}

func TestTableJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	in, err := ParseTable([]byte(`{"version":"v1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"a":1,"b":10}}`),
		Unit, 100*Unit, now)
	if err != nil {
		t.Fatal(err)
	}
	out := in.JSON().Table()
	if out.Version != "v1" || !out.EffectiveAt.Equal(now) || out.Max != 100*Unit || out.Welcome != 20*Unit || out.Multipliers[SizeL] != 16 {
		t.Fatalf("round trip %+v", out)
	}
	if p, _ := out.Price("b", SizeL); p != 100*Unit {
		t.Fatalf("capped L price %s", p)
	}
	if p, _ := out.Price("a", SizeM); p != 4*Unit || out.Cheapest(SizeS) != Unit {
		t.Fatalf("M %s cheapest %s", p, out.Cheapest(SizeS))
	}
}
