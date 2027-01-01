// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
)

// Nothing but white space may follow the value, closing brackets included: a document has one reading everywhere.
func TestDecodeRefusesAnythingAfterTheValue(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	doc := map[string]any{"id": "good", "v": json.Number("1")}
	if _, err := Sign(doc, priv); err != nil {
		t.Fatal(err)
	}
	signed, _ := json.Marshal(doc)
	k := NewKeyring(pub)
	for _, tail := range []string{"}", "]", "}}garbage", "]{\"id\":\"evil\"}", "\n}", " {}", "x", ",", ":", "1", "\x00"} {
		if _, err := Decode([]byte(`{"a":1}` + tail)); err == nil || !strings.Contains(err.Error(), "trailing data") {
			t.Errorf("Decode with %q after the value: %v", tail, err)
		}
		if _, err := CanonicalJSON([]byte(`[1]` + tail)); err == nil {
			t.Errorf("CanonicalJSON accepts %q after the value", tail)
		}
		if _, err := k.VerifyJSON(append(signed[:len(signed):len(signed)], tail...)); err == nil {
			t.Errorf("a signed document with %q after it verifies", tail)
		}
	}
	for _, tail := range []string{"", "\n", " \t\r\n"} {
		if _, err := k.VerifyJSON(append(signed[:len(signed):len(signed)], tail...)); err != nil {
			t.Errorf("a signed document with %q after it: %v", tail, err)
		}
	}
}
