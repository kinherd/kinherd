// SPDX-License-Identifier: Apache-2.0

package trustupdate

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/signing"
)

// Throwaway test keys, the same seeds as the Android tests (TestKeys): A = bytes 1..32, B = bytes 100..131, C =
// bytes 200..231. Never use them for anything real.
func seedKey(start byte) ed25519.PrivateKey {
	s := make([]byte, 32)
	for i := range s {
		s[i] = start + byte(i)
	}
	return ed25519.NewKeyFromSeed(s)
}

var (
	keyA, keyB, keyC = seedKey(1), seedKey(100), seedKey(200)
	now              = time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
)

func pub(k ed25519.PrivateKey) ed25519.PublicKey { return k.Public().(ed25519.PublicKey) }

func key(k ed25519.PrivateKey, name string) Key {
	return Key{KeyID: signing.KeyID(pub(k)), PublicKey: signing.EncodePublic(pub(k)), Name: name}
}

func id(k ed25519.PrivateKey) string { return signing.KeyID(pub(k)) }

// mk builds and signs an update, then round-trips it through JSON as a node would receive it.
func mk(t *testing.T, serial, prev int64, add []Key, remove []string, threshold int, signers ...ed25519.PrivateKey) *Update {
	t.Helper()
	doc := New(serial, prev, now.Add(-time.Hour), now.Add(90*24*time.Hour), add, remove, threshold, "")
	for _, s := range signers {
		if _, err := Sign(doc, s); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := signing.Canonical(doc)
	u, err := Parse(b)
	if err != nil {
		t.Fatalf("parse %s: %v", b, err)
	}
	return u
}

func stateOf(keys ...ed25519.PrivateKey) State {
	var st State
	for _, k := range keys {
		st.Keys = append(st.Keys, key(k, ""))
	}
	return st
}

func keyIDs(st State) string { return strings.Join(ids(st.Keys), ",") }

func TestRotation(t *testing.T) {
	st := stateOf(keyA)
	u1 := mk(t, 1, 0, []Key{key(keyB, "production")}, nil, 0, keyA)
	st, ch, err := Apply(st, u1, now)
	if err != nil || keyIDs(st) != id(keyA)+","+id(keyB) || st.Serial != 1 || len(ch.Added) != 1 || ch.Signers[0] != id(keyA) {
		t.Fatalf("u1: %v %+v %+v", err, st, ch)
	}
	u2 := mk(t, 2, 1, nil, []string{id(keyA)}, 0, keyB)
	st, ch, err = Apply(st, u2, now)
	if err != nil || keyIDs(st) != id(keyB) || st.Serial != 2 || ch.Removed[0] != id(keyA) {
		t.Fatalf("u2: %v %+v %+v", err, st, ch)
	}
	// replay of either is refused
	for _, u := range []*Update{u1, u2} {
		if _, _, err := Apply(st, u, now); !errors.Is(err, ErrStale) {
			t.Errorf("replay %d: %v", u.Serial, err)
		}
	}
}

func TestRefusals(t *testing.T) {
	st := stateOf(keyA)
	cases := []struct {
		name string
		st   State
		u    *Update
		now  time.Time
		want error
	}{
		{"self-signed by the key it adds", st, mk(t, 1, 0, []Key{key(keyB, "")}, nil, 0, keyB), now, ErrSelfSigned},
		{"untrusted signer", st, mk(t, 1, 0, []Key{key(keyB, "")}, nil, 0, keyC), now, ErrUntrusted},
		{"unsigned", st, mk(t, 1, 0, []Key{key(keyB, "")}, nil, 0), now, ErrUnsigned},
		{"expired", st, mk(t, 1, 0, []Key{key(keyB, "")}, nil, 0, keyA), now.Add(91 * 24 * time.Hour), ErrExpired},
		{"not yet valid", st, mk(t, 1, 0, []Key{key(keyB, "")}, nil, 0, keyA), now.Add(-2 * time.Hour), ErrNotYet},
		{"removes the last key", st, mk(t, 1, 0, nil, []string{id(keyA)}, 0, keyA), now, ErrEmptyResult},
		{"gap", State{Keys: st.Keys, Serial: 3}, mk(t, 5, 4, []Key{key(keyB, "")}, nil, 0, keyA), now, ErrGap},
		{"older", State{Keys: st.Keys, Serial: 3}, mk(t, 2, 1, []Key{key(keyB, "")}, nil, 0, keyA), now, ErrStale},
		{"threshold above the key count", st, mk(t, 1, 0, []Key{key(keyB, "")}, nil, 3, keyA), now, ErrThreshold},
		{"threshold 2 needs two trusted signers", State{Keys: stateOf(keyA, keyB).Keys, Threshold: 2}, mk(t, 1, 0, []Key{key(keyC, "")}, nil, 0, keyA, keyC), now, ErrThreshold},
	}
	for _, c := range cases {
		if _, _, err := Apply(c.st, c.u, c.now); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
	// threshold 2 met by A and B (C's own signature does not count)
	st2, _, err := Apply(State{Keys: stateOf(keyA, keyB).Keys, Threshold: 2}, mk(t, 1, 0, []Key{key(keyC, "")}, nil, 0, keyA, keyB, keyC), now)
	if err != nil || len(st2.Keys) != 3 || st2.Threshold != 2 {
		t.Fatalf("threshold met: %v %+v", err, st2)
	}
	// a first update with any prev is accepted (a node that never applied one); clock skew tolerated
	if _, _, err := Apply(st, mk(t, 7, 6, []Key{key(keyB, "")}, nil, 0, keyA), now.Add(-time.Hour-4*time.Minute)); err != nil {
		t.Errorf("bootstrap: %v", err)
	}
}

func TestTamperAndStructure(t *testing.T) {
	u := mk(t, 1, 0, []Key{key(keyB, "prod")}, nil, 0, keyA)
	b := string(u.Canonical())
	tampered, _ := Parse([]byte(strings.Replace(b, `"name":"prod"`, `"name":"evil"`, 1)))
	if _, _, err := Apply(stateOf(keyA), tampered, now); !errors.Is(err, ErrBadSig) {
		t.Errorf("tampered: %v", err)
	}
	for _, s := range []string{
		strings.Replace(b, `"type":"trustUpdate"`, `"type":"recipe"`, 1),
		strings.Replace(b, `"schema":1`, `"schema":2`, 1),
		strings.Replace(b, `"serial":1`, `"serial":1.5`, 1),
		strings.Replace(b, `"prev":0`, `"prev":1`, 1),
		strings.Replace(b, `"type"`, `"extra":1,"type"`, 1),
		strings.Replace(b, `"type"`, `"type":"trustUpdate","type"`, 1),
		strings.Replace(b, `T11:00:00Z`, `T11:00:00+01:00`, 1),
		strings.Replace(b, id(keyB), id(keyC), 1),
		b + " x",
	} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestCheckNext(t *testing.T) {
	hub := KeyMap([]Key{key(keyA, "")})
	u1 := mk(t, 1, 0, []Key{key(keyB, "")}, nil, 0, keyA)
	if err := CheckNext(nil, hub, u1, now); err != nil {
		t.Fatal(err)
	}
	u2 := mk(t, 2, 1, nil, []string{id(keyA)}, 0, keyB) // signed by the key u1 added
	if err := CheckNext([]*Update{u1}, hub, u2, now); err != nil {
		t.Fatal(err)
	}
	if err := CheckNext([]*Update{u1}, hub, mk(t, 3, 2, nil, nil, 1, keyA), now); !errors.Is(err, ErrGap) {
		t.Errorf("gap: %v", err)
	}
	if err := CheckNext(nil, hub, mk(t, 1, 0, []Key{key(keyB, "")}, nil, 0, keyC), now); !errors.Is(err, ErrUntrusted) {
		t.Errorf("untrusted: %v", err)
	}
}

// The cross-implementation vector (testdata/trust-update-vector.json, also in node-linux/internal/trust/testdata
// and app/src/test/resources): a node trusting only A applies update 1 (signed by A, adds B) and update 2 (signed
// by B, removes A) and ends up trusting only B at serial 2. Regenerate with AIGW_WRITE_VECTORS=1 go test.
func TestVector(t *testing.T) {
	path := "testdata/trust-update-vector.json"
	if os.Getenv("AIGW_WRITE_VECTORS") == "1" {
		nb, na := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC)
		d1 := New(1, 0, nb, na, []Key{key(keyB, "Produção key é 😀")}, nil, 0, "Rotation \"dev\" → prod\n(test vector)")
		Sign(d1, keyA)
		d2 := New(2, 1, nb, na, nil, []string{id(keyA)}, 0, "")
		Sign(d2, keyB)
		v := map[string]any{"comment": "Throwaway test keys (seeds 1..32 and 100..131). A node trusting only `trusted` applies updates in order and ends at `expect`.",
			"trusted": []Key{key(keyA, "")}, "now": "2026-11-19T12:00:00Z", "updates": []any{d1, d2},
			"expect": map[string]any{"serial": 2, "keys": []string{id(keyB)}}}
		b, _ := json.MarshalIndent(v, "", "  ")
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Trusted []Key             `json:"trusted"`
		Updates []json.RawMessage `json:"updates"`
		Expect  struct {
			Serial int64    `json:"serial"`
			Keys   []string `json:"keys"`
		} `json:"expect"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	var us []*Update
	for _, raw := range v.Updates {
		u, err := Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		us = append(us, u)
	}
	st, outs := ApplyChain(State{Keys: v.Trusted}, us, now)
	for _, o := range outs {
		if o.Err != nil {
			t.Fatalf("update %d: %v", o.Serial, o.Err)
		}
	}
	if st.Serial != v.Expect.Serial || keyIDs(st) != strings.Join(v.Expect.Keys, ",") || st.Keys[0].Name != "Produção key é 😀" {
		t.Fatalf("vector state %+v", st)
	}
}
