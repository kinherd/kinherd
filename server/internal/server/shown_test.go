// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/url"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

// What a key was told goes from memory when it is revoked, by the operator or on the account page.
func TestToldPricesGoWithTheKey(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	users, err := e.st.Users()
	if err != nil || len(users) != 1 {
		t.Fatal(users, err)
	}
	tok := alice.csrf("/account")
	for name, revoke := range map[string]func(id string) int{
		"operator": func(id string) int { return e.do("DELETE", "/v1/admin/keys/"+id, adminKey, nil).status },
		"account page": func(id string) int {
			res, _ := alice.form("/account/keys/"+id+"/revoke", tok, url.Values{})
			return res.StatusCode
		},
	} {
		k, _, err := e.st.CreateOwnerKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.app", Owner: users[0].Owner}, 5)
		if err != nil {
			t.Fatal(err)
		}
		e.srv.noteShownPrice(k.ID, "m", offer{keyID: 7, tier: tierPriced}, time.Now())
		e.srv.noteShownPrice(-1, "m", offer{keyID: 7, tier: tierPriced}, time.Now())
		if st := revoke(itoa64(k.ID)); st >= 400 {
			t.Fatalf("%s: %d", name, st)
		}
		if _, other := e.srv.mcache.shown[shownKey{-1, 7, "m"}]; len(e.srv.mcache.shown) != 1 || !other {
			t.Errorf("%s: %d entries, want the other key's", name, len(e.srv.mcache.shown))
		}
	}
}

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
