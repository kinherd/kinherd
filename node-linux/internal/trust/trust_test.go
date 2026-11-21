// SPDX-License-Identifier: Apache-2.0

package trust

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"testing"
)

const devKeyID = "9f5f41fe560113f7"

func devRing(t *testing.T) *Keyring {
	t.Helper()
	b, err := os.ReadFile("testdata/dev-publisher.pub") // server/seed/keys/dev-publisher.pub
	if err != nil {
		t.Fatal(err)
	}
	k, err := NewKeyring([]Key{{KeyID: devKeyID, PublicKey: strings.TrimSpace(string(b))}})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// hub-signed-recipe.json is the Android node's cross-implementation vector (app/src/test/resources): signed by
// the hub's signer with the DEV key, pretty-printed, unsorted, with non-ASCII text, U+2028, 1e21, 1e-7, -0.0 and a
// 20-digit integer.
func TestHubSignedRecipeVector(t *testing.T) {
	b, _ := os.ReadFile("testdata/hub-signed-recipe.json")
	doc, kid, err := devRing(t).VerifyJSON(b)
	if err != nil || kid != devKeyID {
		t.Fatalf("verify: %v %s", err, kid)
	}
	c, _ := SignedBytes(doc)
	s := string(c)
	for _, want := range []string{`"Zed":1e+21`, `"memoryBudgetMB":300`, `"neg":0`, `"tiny":1e-7`, `"small":0.000001`, `"big":12345678901234567000`, " ", "é😀"} {
		if !strings.Contains(s, want) {
			t.Errorf("canonical bytes lack %q: %s", want, s)
		}
	}
	for _, tamper := range [][2]string{{`"version": 7`, `"version": 8`}, {"mtk-mdla_shim", "mtk-gpu_shim"}, {`"<40"`, `"<400"`}} {
		if !strings.Contains(string(b), tamper[0]) {
			t.Fatalf("vector lacks %s", tamper[0])
		}
		if _, _, err := devRing(t).VerifyJSON([]byte(strings.Replace(string(b), tamper[0], tamper[1], 1))); !errors.Is(err, ErrBadSig) {
			t.Errorf("tampered %s: %v", tamper[1], err)
		}
	}
}

func TestCanonical(t *testing.T) {
	cases := map[string]string{
		` { "z" : "s", "b": {"d": null, "c": true},` + "\n" + ` "a": [ {"y":2, "x":1} ] } `:               `{"a":[{"x":1,"y":2}],"b":{"c":true,"d":null},"z":"s"}`,
		`{"ｚ":5,"😀":4,"é":3,"a":2,"A":1}`:                                                                 `{"A":1,"a":2,"é":3,"😀":4,"ｚ":5}`,
		`{"n":[1.0, 1e3, 5E-1, -0, 0.0, -1.25, 1e21, 1e-7, 0.000001, 123456789, 1e20, 1.5e300, 3.14159]}`: `{"n":[1,1000,0.5,0,0,-1.25,1e+21,1e-7,0.000001,123456789,100000000000000000000,1.5e+300,3.14159]}`,
		`{"s":"a\"b\\c\n\t\r\b\f\u0001é\/ <>&"}`:                                                          `{"s":"a\"b\\c\n\t\r\b\f\u0001é/ <>&"}`,
	}
	for in, want := range cases {
		m, err := ParseObject([]byte(in))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		got, _ := Canonical(m)
		if string(got) != want {
			t.Errorf("canonical(%s)\n got %s\nwant %s", in, got, want)
		}
	}
}

func TestStrictParse(t *testing.T) {
	for _, bad := range []string{`{"a":1,"a":2}`, `{"a":1} x`, `[1,]`, `{'a':1}`, `[1]`, ``, `{"a":{"b":1,"b":2}}`} {
		if _, err := ParseObject([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestKeyringRules(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	k, err := NewKeyring([]Key{{KeyID: KeyID(pub), PublicKey: base64.StdEncoding.EncodeToString(pub)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewKeyring([]Key{{KeyID: "0000000000000000", PublicKey: base64.StdEncoding.EncodeToString(pub)}}); err == nil {
		t.Error("a wrong keyId was accepted")
	}
	doc, _ := ParseObject([]byte(`{"id":"x","version":1}`))
	c, _ := SignedBytes(doc)
	doc["signature"] = map[string]any{"keyId": KeyID(pub), "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, c))}
	if kid, err := k.Verify(doc); err != nil || kid != KeyID(pub) {
		t.Errorf("own signature: %v", err)
	}
	if _, err := devRing(t).Verify(doc); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("unknown key: %v", err)
	}
	delete(doc, "signature")
	if _, err := k.Verify(doc); !errors.Is(err, ErrUnsigned) {
		t.Errorf("unsigned: %v", err)
	}
}
