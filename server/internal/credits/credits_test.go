// SPDX-License-Identifier: Apache-2.0

package credits

import (
	"encoding/json"
	"testing"
)

func TestParseAndFormat(t *testing.T) {
	for in, want := range map[string]Micro{"0": 0, "1": Unit, "0.0001": 100, "0.000001": 1, ".5": 500000, "12.25": 12_250_000, "-1.5": -1_500_000,
		" 3 ": 3 * Unit} {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Fatalf("Parse(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", ".", "1.", "0.0000001", "1e-4", "abc", "1,5", "--1", "99999999999", "1.2.3", "+1"} {
		if _, err := Parse(bad); err == nil {
			t.Fatalf("Parse(%q) accepted", bad)
		}
	}
	for m, want := range map[Micro]string{0: "0", 1: "0.000001", 100: "0.0001", 1_450_000: "1.45", -2_500_000: "-2.5", 7 * Unit: "7"} {
		if got := m.String(); got != want {
			t.Fatalf("%d.String() = %q, want %q", int64(m), got, want)
		}
	}
	for s, want := range map[string]bool{"0": true, "12": true, "4.5": true, "0.03": true, "100": true, "99000000": true, "0.000001": true, "-12": true,
		"7.31": false, "101": false, "100.5": false, "-7.31": false, "0.000101": false} {
		if m, _ := Parse(s); m.TwoDigits() != want {
			t.Errorf("%s has at most two digits that count: %v", s, !want)
		}
	}
	if FromFloat(0.0001) != 100 || FromFloat(1) != Unit {
		t.Fatal("FromFloat")
	}
}

func TestJSON(t *testing.T) {
	var v struct{ A, B Micro }
	if err := json.Unmarshal([]byte(`{"A":0.0025,"B":"1.5"}`), &v); err != nil || v.A != 2500 || v.B != 1_500_000 {
		t.Fatalf("%+v %v", v, err)
	}
	b, _ := json.Marshal(v)
	if string(b) != `{"A":0.0025,"B":1.5}` {
		t.Fatalf("%s", b)
	}
	if err := json.Unmarshal([]byte(`{"A":1e-3}`), &v); err == nil {
		t.Fatal("exponent accepted")
	}
	if Micro(1000).MulDiv(1500, 10000) != 150 || Micro(7).MulDiv(1500, 10000) != 1 {
		t.Fatal("MulDiv")
	}
	if Max.MulDiv(8500, 10000) != Max/100*85 || Micro(-7).MulDiv(1500, 10000) != -1 || Micro(7).MulDiv(-1500, 10000) != -1 {
		t.Fatal("MulDiv on large or negative amounts")
	}
	if e, f := Split(Max, 1500); e+f != Max || e != Max/100*85 {
		t.Fatalf("Split(Max) = %d, %d", e, f)
	}
}
