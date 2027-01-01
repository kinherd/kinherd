// SPDX-License-Identifier: Apache-2.0

package store

import (
	"strings"
	"sync"
	"testing"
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
