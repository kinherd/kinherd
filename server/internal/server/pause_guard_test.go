// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/store"
)

// Pausing one model on one device ("enabled": false on its listing) works with the marketplace off too: nobody gets
// it, neither the device's owner nor a member of a trusted group it is shared with, until it is resumed.
func TestPausedModelWithMarketOff(t *testing.T) {
	e := accountEnv(t, nil)
	if e.srv.marketEnabled() || !e.srv.groupsEnabled() {
		t.Fatal("this test needs the default settings: market off, groups on")
	}
	bob, carol := e.mkAccount("bob").Owner, e.mkAccount("carol").Owner
	nodeKey := e.ownerKey("bob-tv", "node", bob)
	e.directNode("bob-tv", nodeKey, fakenode.Options{})
	g, err := e.st.CreateGroup(bob, "family")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.InviteToGroup(bob, g.ID, "carol"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AnswerGroupInvite(carol, g.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := e.st.ShareNode(bob, g.ID, keyIDByName(t, e, "bob-tv"), nil); err != nil {
		t.Fatal(err)
	}
	_, member, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "carol-app", Kind: store.KindClient, Owner: carol, Scopes: []string{"*"}, Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{"owner": e.ownerKey("bob-app", "client", bob), "group member": member}

	check := func(when string, want int) {
		t.Helper()
		for who, key := range keys {
			if r, _ := e.run(key); r.status != want || want == 404 && errCode(t, r) != "model_not_found" {
				t.Errorf("%s: run by the %s: %d %s, want %d", when, who, r.status, r.body, want)
			}
			if r := e.do("POST", "/openai/v1/embeddings", key, embedBody(t)); r.status != want {
				t.Errorf("%s: embeddings by the %s: %d %s, want %d", when, who, r.status, r.body, want)
			}
			if r := e.do("GET", "/v1/models", key, nil); strings.Contains(string(r.body), "stub-embed") != (want == 200) {
				t.Errorf("%s: models listed to the %s: %s", when, who, r.body)
			}
		}
	}
	pause := func(enabled string) {
		t.Helper()
		if r := e.do("PUT", "/v1/listings", nodeKey, []byte(`{"node":"bob-tv","model":"stub-embed","enabled":`+enabled+`}`)); r.status != 200 {
			t.Fatalf("listing: %d %s", r.status, r.body)
		}
	}
	check("before", 200)
	pause("false")
	check("paused", 404)
	pause("true")
	check("resumed", 200)
}
