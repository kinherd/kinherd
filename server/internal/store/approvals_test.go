// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// pairedFor pairs a device with the account of owner, as an approved device request does.
func pairedFor(s *Store, name string, owner int64) error {
	_, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: name, Status: ApprovalApproved, Source: "device", Owner: owner, MaxNodes: 1000})
	return err
}

// An account gets a key, for a device or on its page, only while it is on.
func TestNoKeyForAnAccountThatIsOff(t *testing.T) {
	s := open(t)
	alice, _ := newAccount(t, s, "alice", "")
	ways := map[string]func(name string) error{
		"device": func(name string) error { return pairedFor(s, "alice.d"+name, alice.Owner) },
		"page": func(name string) error {
			_, _, err := s.CreateOwnerKey("pep", NewKey{Name: "alice.p" + name, Owner: alice.Owner}, 1000)
			return err
		},
	}
	all := func(when string, want error) {
		t.Helper()
		before, _ := s.OwnerKeys(alice.Owner, true)
		for what, f := range ways {
			if err := f(when); !errors.Is(err, want) {
				t.Errorf("%s, %s: %v, want %v", what, when, err, want)
			}
		}
		after, _ := s.OwnerKeys(alice.Owner, true)
		if made := len(after) - len(before); want != nil && made != 0 {
			t.Errorf("%s: %d keys were made", when, made)
		}
	}
	all("on", nil)
	if err := s.SetUserStatus(alice.ID, UserDisabled); err != nil {
		t.Fatal(err)
	}
	all("off", ErrAccountDisabled)
	if err := s.SetUserStatus(alice.ID, UserActive); err != nil {
		t.Fatal(err)
	}
	all("on-again", nil)
	if _, _, err := s.DeleteAccount(alice.ID, "alice", "admin", ""); err != nil {
		t.Fatal(err)
	}
	all("deleted", ErrAccountDisabled)
	if err := pairedFor(s, "tv", 0); err != nil {
		t.Errorf("the operator's device: %v", err)
	}
}

// Keys made at the moment an account is switched off are off too, or not made.
func TestKeysRaceTheSwitchOff(t *testing.T) {
	s := open(t)
	alice, _ := newAccount(t, s, "alice", "")
	on := 0
	for i := range 300 {
		var wg sync.WaitGroup
		pause := time.Duration(i%30) * 10 * time.Microsecond
		wg.Go(func() {
			time.Sleep(pause)
			if err := pairedFor(s, fmt.Sprintf("alice.d%d", i), alice.Owner); err != nil && !errors.Is(err, ErrAccountDisabled) {
				t.Error(err)
			}
		})
		wg.Go(func() {
			time.Sleep(pause)
			if _, _, err := s.CreateOwnerKey("pep", NewKey{Name: fmt.Sprintf("alice.p%d", i), Owner: alice.Owner}, 1000); err != nil && !errors.Is(err, ErrAccountDisabled) {
				t.Error(err)
			}
		})
		if err := s.SetUserStatus(alice.ID, UserDisabled); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetOwnerKeysEnabled(alice.Owner, false); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		keys, err := s.OwnerKeys(alice.Owner, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if k.Enabled {
				on++
			}
			if err := s.RevokeKey(k.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.SetUserStatus(alice.ID, UserActive); err != nil {
			t.Fatal(err)
		}
	}
	if on > 0 {
		t.Errorf("%d keys of a disabled account were on", on)
	}
}

// A key that is revoked has nothing pending: neither answer is accepted, and its record stays as it was.
func TestDecideApprovalOfARevokedKey(t *testing.T) {
	s := open(t)
	for _, approve := range []bool{true, false} {
		k, _, err := s.CreatePairedNodeKey("pep", PairedKey{Name: "tv", Status: ApprovalPending, Source: "code"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RevokeKey(k.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.DecideApproval(k.ID, approve); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("approve %v: %v, want nothing pending", approve, err)
		}
		if st, err := s.ApprovalStatus(k.ID); err != nil || st != ApprovalPending {
			t.Errorf("approve %v: the record says %q, %v", approve, st, err)
		}
	}
}
