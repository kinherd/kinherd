// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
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

// The number of a device request is given once: after the account that approved the newest ones was deleted, after a
// restart, after an update from a hub that kept no number, and after that hub ran in between.
func TestDeviceRequestNumbersAreGivenOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	restart := func() {
		t.Helper()
		s.Close()
		if s, err = Open(path, ""); err != nil {
			t.Fatal(err)
		}
	}
	var last int64
	n := 0
	request := func(when string, older bool) int64 {
		t.Helper()
		n++
		var id int64
		if older { // the statement of earlier hubs, where SQLite gives the number
			res, err := s.db.Exec(`INSERT INTO device_auth(device_hash,user_hash,name,device,ip,created_at,expires_at,interval_sec,status)
				VALUES(?,?,'','','',0,?,5,'pending')`, n, n, time.Now().Add(time.Hour).UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			id, _ = res.LastInsertId()
		} else {
			d, _, _, err := s.CreateDeviceAuth("pep", "pi", "", "192.0.2.1", time.Hour, 5)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := s.DeviceAuthByID(d.ID); err != nil || got.Name != "pi" {
				t.Errorf("%s: request %d is %+v, %v", when, d.ID, got, err)
			}
			id = d.ID
		}
		if id <= last {
			t.Errorf("%s: number %d after %d", when, id, last)
		}
		last = max(last, id)
		return id
	}
	deleteOwnerOf := func(id int64) {
		t.Helper()
		n++
		u, _ := newAccount(t, s, fmt.Sprintf("user%d", n), "")
		if err := s.ApproveDeviceAuthFor(id, u.Owner, 5); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.DeleteAccount(u.ID, u.Handle, "admin", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DeviceAuthByID(id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("request %d is still there: %v", id, err)
		}
	}
	request("the first", false)
	deleteOwnerOf(request("the second", false))
	request("after a deletion", false)
	deleteOwnerOf(request("the next", false))
	restart()
	request("after a deletion and a restart", false)

	// both hubs on one database: the older one gives numbers and does not write them down
	request("an older hub beside this one", true)
	request("an older hub beside this one", true)
	request("after the older hub's", false)

	// an older hub knows nothing of the number: as its database is, and as it leaves one that was updated before
	for _, when := range []string{"from an older hub", "back from an older hub"} {
		if when == "from an older hub" {
			if _, err := s.db.Exec(`DELETE FROM meta WHERE k=?`, deviceAuthLast); err != nil {
				t.Fatal(err)
			}
		}
		request(when, true)
		id := request(when, true)
		restart()
		deleteOwnerOf(id)
		request("updated "+when, false)
	}
}
