// SPDX-License-Identifier: Apache-2.0

package server

import (
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

// What keys were told goes from memory when their account is switched off or deleted; other keys keep theirs.
func TestToldPricesGoWithTheAccount(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice, bob := e.mkAccount("alice"), e.mkAccount("bob")
	var keys [3]int64
	for i, u := range []store.User{alice, alice, bob} {
		k, _, err := e.st.CreateOwnerKey(e.cfg.KeyPepper, store.NewKey{Name: u.Handle + "." + string(rune('a'+i)), Owner: u.Owner}, 5)
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = k.ID
	}
	tell := func() {
		for i, k := range keys {
			e.srv.noteShownPrice(k, "m", offer{keyID: 7, tier: tierPriced}, time.Now())
			e.srv.noteShownPrice(k, "m", offer{keyID: int64(8 + i), tier: tierShared}, time.Now())
		}
	}
	left := func(when string, want ...int64) {
		t.Helper()
		got := map[int64]int{}
		for k := range e.srv.mcache.shown {
			got[k.key]++
		}
		for _, k := range want {
			if got[k] != 2 {
				t.Errorf("%s: key %d has %d entries, want 2", when, k, got[k])
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s: entries of %d keys, want %d", when, len(got), len(want))
		}
	}
	tell()
	left("told", keys[:]...)
	if _, _, err := e.srv.setAccountEnabled("", alice.ID, false); err != nil {
		t.Fatal(err)
	}
	left("alice is off", keys[2])
	if _, _, err := e.srv.setAccountEnabled("", alice.ID, true); err != nil {
		t.Fatal(err)
	}
	tell()
	left("alice is on again", keys[:]...)
	if _, _, err := e.srv.deleteAccount("", alice.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	left("alice is deleted", keys[2])
}
