// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// Two changes of one device's listing at the same moment: each changes only what it names, so both are there afterwards.
func TestListingChangesAtOnce(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	carol := e.owner("carol")
	e.ownerKey("carol.tv", store.KindNode, carol)
	put := func(part string) {
		if r := e.do("PUT", "/v1/listings", adminKey, []byte(`{"node":"carol.tv","model":"stub-embed",`+part+`}`)); r.status != 200 {
			t.Errorf("%s: %d %s", part, r.status, r.body)
		}
	}
	price, share, pause := `"price":5`, `"visibility":"market"`, `"enabled":false`
	for _, c := range []struct {
		parts [2]string
		want  store.Listing
	}{
		{[2]string{price, share}, store.Listing{Price: 5 * credits.Unit, Enabled: true, Visibility: store.VisibilityMarket}},
		{[2]string{price, pause}, store.Listing{Price: 5 * credits.Unit, Visibility: store.VisibilityPrivate}},
		{[2]string{share, pause}, store.Listing{Price: 2 * credits.Unit, Visibility: store.VisibilityMarket}},
	} {
		put(`"price":2,"enabled":true,"visibility":"private"`)
		tx, err := e.st.DB().Begin() // while it is open nobody else can store anything: both changes get as far as they can
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, part := range c.parts {
			wg.Go(func() { put(part) })
		}
		time.Sleep(200 * time.Millisecond)
		_ = tx.Rollback()
		wg.Wait()
		ls, err := e.st.ListingsForOwner(carol)
		if err != nil || len(ls) != 1 {
			t.Fatal(ls, err)
		}
		if l := ls[0]; l.Price != c.want.Price || l.Enabled != c.want.Enabled || l.Visibility != c.want.Visibility {
			t.Errorf("%v: %+v", c.parts, l)
		}
		if ls, err := e.st.ListingsForModel("stub-embed"); err != nil || len(ls) != 1 || ls[0].Price != c.want.Price || ls[0].Enabled != c.want.Enabled {
			t.Errorf("%v: routing sees %+v %v", c.parts, ls, err)
		}
	}
}

// A change that is refused stores nothing, and what a device's former owner set does not count for the new one.
func TestListingChangeStartsFromItsOwners(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	carol, dan := e.owner("carol"), e.owner("dan")
	e.ownerKey("carol.tv", store.KindNode, carol)
	put := func(part string, status int) {
		t.Helper()
		if r := e.do("PUT", "/v1/listings", adminKey, []byte(`{"node":"carol.tv","model":"stub-embed",`+part+`}`)); r.status != status {
			t.Errorf("%s: %d %s", part, r.status, r.body)
		}
	}
	put(`"price":7.31`, 400)
	if ls, err := e.st.ListingsForOwner(carol); err != nil || len(ls) != 0 {
		t.Error(ls, err)
	}
	if _, err := e.st.UpsertListing(store.Listing{Owner: dan, Node: "carol.tv", Model: "stub-embed", Price: 9 * credits.Unit, Visibility: store.VisibilityMarket}); err != nil {
		t.Fatal(err)
	}
	put(`"price":5`, 200)
	if ls, err := e.st.ListingsForOwner(carol); err != nil || len(ls) != 1 || ls[0].Price != 5*credits.Unit || !ls[0].Enabled || ls[0].Visibility != store.VisibilityPrivate {
		t.Error(ls, err)
	}
}

// A chat model that no signed package backs cannot be put on the market, paused or not, in credits mode or not. One that is
// there from before can be paused, resumed and taken back, also by a client that sends every field.
func TestListingOfAModelForItsOwner(t *testing.T) {
	for _, mode := range []string{"listings", "credits"} {
		t.Run(mode, func(t *testing.T) {
			var e *env
			if mode == "credits" {
				e, _ = marketCreditsEnv(t, nil)
				e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"stub-embed":1,"talk":1}}`)
			} else {
				e = newMarketEnv(t, nil)
			}
			carol := e.owner("carol")
			e.chatNode(carol, "carol.pc", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("talk"), fakenode.DefaultModels()[0]}})
			lister := e.ownerKey("carol.k", store.KindClient, carol, ScopeListingsWrite)
			put := func(body string, status int, want string) {
				t.Helper()
				if r := e.do("PUT", "/v1/listings", lister, []byte(body)); r.status != status || !strings.Contains(string(r.body), want) {
					t.Errorf("%s: %d %s", body, r.status, r.body)
				}
			}
			const talk, embed = `{"node":"carol.pc","model":"talk",`, `{"node":"carol.pc","model":"stub-embed","price":1,"visibility":"market"}`
			put(talk+`"price":1,"visibility":"market"}`, 400, `listings[0]: talk: `+onlyYou)
			put(talk+`"price":1,"enabled":true,"visibility":"market"}`, 400, onlyYou)
			put(talk+`"price":1,"enabled":false,"visibility":"market"}`, 400, onlyYou) // else "enabled": true would share it
			put(`{"listings":[`+embed+`,`+talk+`"price":1,"visibility":"market"}]}`, 400, `listings[1]: talk: `+onlyYou)
			if ls, err := e.st.ListingsForOwner(carol); err != nil || len(ls) != 1 || ls[0].Model != "stub-embed" {
				t.Errorf("stored: %+v %v", ls, err)
			}

			e.list("carol.pc", "talk", credits.Unit, store.VisibilityMarket) // from before
			put(talk+`"visibility":"market","enabled":false}`, 200, `"enabled":false,"visibility":"market"`)
			put(talk+`"price":1,"visibility":"market","enabled":true}`, 200, `"enabled":true,"visibility":"market"`)
			put(talk+`"enabled":false}`, 200, `"enabled":false,"visibility":"market"`)
			put(talk+`"enabled":true}`, 200, `"enabled":true,"visibility":"market"`)
			put(talk+`"visibility":"private"}`, 200, `"enabled":true,"visibility":"private"`)
			put(talk+`"visibility":"market"}`, 400, onlyYou)
		})
	}
}

// A device of another account gets the answer of one that does not exist, whatever the key may change of its own.
func TestListingOfAnotherAccount(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	bob, carol := e.owner("bob"), e.owner("carol")
	e.ownerKey("carol.tv", store.KindNode, carol)
	e.ownerKey("bob.pc", store.KindNode, bob)
	put := func(key, node string) resp {
		return e.do("PUT", "/v1/listings", key, []byte(`{"node":"`+node+`","model":"stub-embed","enabled":false}`))
	}
	plain, lister, device := e.ownerKey("bob-app", store.KindClient, bob), e.ownerKey("bob-lister", store.KindClient, bob, "*", ScopeListingsWrite), e.ownerKey("bob.tv", store.KindNode, bob)
	for who, key := range map[string]string{"plain": plain, "lister": lister, "device": device} {
		there, none := put(key, "carol.tv"), put(key, "carol.pc")
		if there.status != 404 || none.status != 404 || strings.ReplaceAll(string(there.body), "carol.tv", "carol.pc") != string(none.body) {
			t.Errorf("%s: %d %s, and for a device that does not exist %d %s", who, there.status, there.body, none.status, none.body)
		}
	}
	for _, c := range []struct {
		who, key, node string
		status         int
	}{{"plain", plain, "bob.pc", 403}, {"device", device, "bob.pc", 403}, {"lister", lister, "bob.pc", 200}, {"device", device, "bob.tv", 200},
		{"admin", adminKey, "carol.tv", 200}, {"admin", adminKey, "carol.pc", 404}} {
		if r := put(c.key, c.node); r.status != c.status {
			t.Errorf("%s for %s: %d %s, want %d", c.who, c.node, r.status, r.body, c.status)
		}
	}
}
