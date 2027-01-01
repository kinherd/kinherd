// SPDX-License-Identifier: Apache-2.0

package jsonobj

import (
	"encoding/json"
	"testing"
)

func TestParseTakesOneObjectOnly(t *testing.T) {
	for in, ok := range map[string]bool{
		`{}`: true, " {\"a\": 1, \"b\": [{}]} \n\t\r": true,
		`{}}`: false, `{}]`: false, `{} }`: false, `{"a":1}]}`: false, `{}{}`: false, `{} x`: false, `{},`: false, "{}\x00": false,
		`{`: false, `{"a":1`: false, `{"a"}`: false, `[]`: false, `1`: false, ``: false,
	} {
		_, err := Parse([]byte(in))
		if (err == nil) != ok || ok != (json.Valid([]byte(in)) && in != `[]` && in != `1`) {
			t.Errorf("%q: %v, want taken %v", in, err, ok)
		}
	}
}
