// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

// FuzzCanonicalJSON checks the properties signatures rely on, for any input CanonicalJSON accepts:
//   - the output is valid JSON and canonical already: CanonicalJSON(out) == out (a verifier that re-canonicalises
//     a canonical document gets the same bytes the signer signed);
//   - it means the same as the input (same tree after decoding, numbers compared as float64);
//   - re-encoding the decoded input with encoding/json (other key order and spacing) canonicalises to the same bytes.
//
// As a unit test it runs the seeds below; `go test -run '^$' -fuzz FuzzCanonicalJSON -fuzztime 30s` explores more.
func FuzzCanonicalJSON(f *testing.F) {
	for _, s := range []string{
		`{"b":1,"a":[true,false,null],"c":{"z":"x","y":2}}`,
		`{"n":[1.0,1.50,-0,0.48145466,1e21,1e-7,123456789012,0.000001,5e-324,1.7976931348623157e308]}`,
		`{"s":"<40 & \"q\" \\ é   \n\t\u0001 😀"}`,
		`{"é":1,"z":2,"A":3,"aa":4,"a":5,"😀":6,"￿":7}`,
		`[]`, `{}`, `"x"`, `0`, `null`, `[[[{"a":[{}]}]]]`,
		`{"a":1}}`, `{"a":1}]`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		out, err := CanonicalJSON(in)
		if err != nil {
			return // not JSON, or a value canonical JSON refuses (NaN cannot occur in JSON text; huge numbers can)
		}
		if !json.Valid(out) {
			t.Fatalf("canonical output is not valid JSON: %q", out)
		}
		again, err := CanonicalJSON(out)
		if err != nil || !bytes.Equal(again, out) {
			t.Fatalf("not idempotent: %q -> %q (%v)", out, again, err)
		}
		var a, b any
		if json.Unmarshal(in, &a) != nil || json.Unmarshal(out, &b) != nil {
			t.Fatalf("encoding/json disagrees on validity: in %q out %q", in, out)
		}
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("meaning changed:\n in %q\nout %q", in, out)
		}
		re, err := json.MarshalIndent(a, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if c, err := CanonicalJSON(re); err != nil || !bytes.Equal(c, out) {
			t.Fatalf("re-encoded input canonicalises differently:\n%q\n%q (%v)", out, c, err)
		}
	})
}
