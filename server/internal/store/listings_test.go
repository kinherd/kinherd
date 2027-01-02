// SPDX-License-Identifier: Apache-2.0

package store

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// Listings come from memory: a name nobody listed leaves nothing there, and every write is seen at once.
func TestListingsInMemory(t *testing.T) {
	s := open(t)
	u, _ := newAccount(t, s, "alice", "")
	get := func(model string) []Listing {
		t.Helper()
		ls, err := s.ListingsForModel(model)
		if err != nil {
			t.Fatal(err)
		}
		return ls
	}
	put := func(enabled bool) {
		t.Helper()
		if _, err := s.UpsertListing(Listing{Owner: u.Owner, Node: "tv", Model: "m", Enabled: enabled, Visibility: VisibilityMarket}); err != nil {
			t.Fatal(err)
		}
	}
	if len(get("m")) != 0 {
		t.Fatal("a listing nobody made")
	}
	put(true)
	if ls := get("m"); len(ls) != 1 || !ls[0].Enabled {
		t.Fatalf("after the first write: %+v", ls)
	}
	for _, c := range "abc" {
		get(strings.Repeat(string(c), 1000))
	}
	if n := len(s.listCache.byModel); n != 1 {
		t.Fatalf("%d models in memory, one has a listing", n)
	}
	// readers that started before a write never bring the old rows back
	var wg sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
					_, _ = s.ListingsForModel("m")
				}
			}
		}()
	}
	for i := range 200 {
		on := i%2 == 1
		put(on)
		if ls := get("m"); len(ls) != 1 || ls[0].Enabled != on {
			t.Errorf("write %d not seen: %+v", i, ls)
			break
		}
	}
	close(done)
	wg.Wait()
	if _, _, err := s.DeleteAccount(u.ID, "alice", "admin", ""); err != nil {
		t.Fatal(err)
	}
	if ls := get("m"); len(ls) != 0 {
		t.Fatalf("listings of a deleted account: %+v", ls)
	}
}

// All offers of one account to strangers end in one step, the paused ones too; the prices and everybody else's stay.
func TestStopOffering(t *testing.T) {
	s := open(t)
	u, _ := newAccount(t, s, "alice", "")
	o, _ := newAccount(t, s, "bob", "")
	put := func(l Listing) {
		t.Helper()
		if _, err := s.UpsertListing(l); err != nil {
			t.Fatal(err)
		}
	}
	put(Listing{Owner: u.Owner, Node: "tv", Model: "m", Price: 3, Enabled: true, Visibility: VisibilityMarket})
	put(Listing{Owner: u.Owner, Node: "phone", Model: "m", Price: 5, Enabled: false, Visibility: VisibilityMarket})
	put(Listing{Owner: u.Owner, Node: "pc", Model: "m", Price: 7, Enabled: true, Visibility: VisibilityPrivate})
	put(Listing{Owner: o.Owner, Node: "bobs", Model: "m", Price: 9, Enabled: true, Visibility: VisibilityMarket})
	if _, err := s.ListingsForModel("m"); err != nil { // now in memory
		t.Fatal(err)
	}
	now := time.UnixMilli(time.Now().UnixMilli() + 5000)
	ls, err := s.StopOffering(u.Owner, now)
	if err != nil || len(ls) != 2 || ls[0].Node != "phone" || ls[1].Node != "tv" || ls[1].Visibility != VisibilityPrivate || !ls[1].UpdatedAt.Equal(now) {
		t.Fatalf("stopped %+v %v", ls, err)
	}
	all, _ := s.ListingsForModel("m")
	got := map[string]Listing{}
	for _, l := range all {
		got[l.Node] = l
	}
	for node, want := range map[string]Listing{
		"tv": {Price: 3, Enabled: true, Visibility: VisibilityPrivate}, "phone": {Price: 5, Visibility: VisibilityPrivate},
		"pc": {Price: 7, Enabled: true, Visibility: VisibilityPrivate}, "bobs": {Price: 9, Enabled: true, Visibility: VisibilityMarket},
	} {
		if l := got[node]; l.Price != want.Price || l.Enabled != want.Enabled || l.Visibility != want.Visibility {
			t.Errorf("%s: %+v, want %+v", node, l, want)
		}
	}
	if got["pc"].UpdatedAt.Equal(now) {
		t.Error("a private listing was written")
	}
	if ls, err := s.StopOffering(u.Owner, now.Add(time.Second)); err != nil || len(ls) != 0 {
		t.Errorf("a second time: %+v %v", ls, err)
	}
}
