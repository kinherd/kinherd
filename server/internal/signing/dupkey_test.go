// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
)

// F2: a signed document with a duplicate key is refused, at any depth, so one signature never covers two readings.
func TestDecodeRefusesDuplicateKeys(t *testing.T) {
	for _, doc := range []string{
		`{"id":"evil","id":"good","v":1}`,
		`{"id":"good","v":1,"id":"good"}`, // same value twice: still refused, as on the node
		`{"a":{"x":1,"x":2}}`,
		`{"a":[{"k":"v"},{"k":"v","k":"w"}]}`,
		`{"a":"a","a":"b"}`, // "a" spelled with an escape
	} {
		if _, err := Decode([]byte(doc)); err == nil || !strings.Contains(err.Error(), "duplicate key") {
			t.Errorf("Decode(%s) = %v, want a duplicate key error", doc, err)
		}
		if _, err := CanonicalJSON([]byte(doc)); err == nil {
			t.Errorf("CanonicalJSON(%s) accepted", doc)
		}
	}
	for _, doc := range []string{`{"a":1,"b":{"a":2},"c":[{"a":3},{"a":4}]}`, `{}`, `[]`, `"s"`, `1.5e3`, `null`, `{"":1,"a":""}`} {
		if _, err := Decode([]byte(doc)); err != nil {
			t.Errorf("Decode(%s): %v", doc, err)
		}
	}
}

// The tamper of the F2 reproducer fails verification instead of passing as the signed document.
func TestVerifyJSONRefusesAPrependedDuplicate(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	k := NewKeyring(pub)
	doc := map[string]any{"id": "good", "v": json.Number("1")}
	if _, err := Sign(doc, priv); err != nil {
		t.Fatal(err)
	}
	signed, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.VerifyJSON(signed); err != nil {
		t.Fatalf("the signed document: %v", err)
	}
	tampered := append([]byte(`{"id":"evil",`), signed[1:]...)
	if _, err := k.VerifyJSON(tampered); err == nil {
		t.Fatalf("a duplicate id in front of the signed document verifies: %s", tampered)
	}
}
