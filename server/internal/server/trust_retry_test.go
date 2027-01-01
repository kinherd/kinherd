// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/trustupdate"
)

// Trust updates that cannot be read at a node's welcome reach it on the same connection once they can be read, and the lists
// that a key in them may have signed follow. Meanwhile nobody is told that there are none.
func TestUnreadableTrustUpdatesAreSentLater(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	e.srv.recipeRetry = 20 * time.Millisecond
	pub, _, _ := signing.GenerateKey()
	key := trustupdate.Key{KeyID: signing.KeyID(pub), PublicKey: signing.EncodePublic(pub)}
	u := trustDoc(t, 1, 0, []trustupdate.Key{key}, nil, []byte(signing.EncodePrivate(priv)))
	if r := e.do("POST", "/v1/admin/trust", adminKey, u); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	nodeKey := e.key("files", "node", nil, 0)
	rename := func(from, to string) {
		t.Helper()
		if _, err := e.st.DB().Exec("ALTER TABLE " + from + " RENAME TO " + to); err != nil {
			t.Fatal(err)
		}
	}
	rename("trust_updates", "trust_updates_away")

	frames := make(chan string, 32)
	e.node("living-room", fakenode.Options{Device: tvDevice(), OnFrame: func(typ string, data []byte) {
		if typ != protocol.TypeTrust {
			return
		}
		var f protocol.Trust
		if json.Unmarshal(data, &f) != nil || len(f.Updates) != 1 {
			typ = "a trust frame without the update"
		}
		frames <- typ
	}, OnRecipes: func(protocol.Recipes) []protocol.RecipeStatus {
		frames <- protocol.TypeRecipes
		return nil
	}})
	next := func(want string) {
		t.Helper()
		select {
		case got := <-frames:
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no %s frame", want)
		}
	}
	next(protocol.TypeRecipes) // the lists that can be read do not wait
	n := e.srv.nodes.WSNodes()[0]
	for path, k := range map[string]string{"/v1/trust": nodeKey, "/v1/admin/trust": adminKey} {
		if r := e.do("GET", path, k, nil); r.status != 500 {
			t.Errorf("GET %s while they cannot be read: %d %s", path, r.status, r.body)
		}
	}
	if r := e.do("POST", "/v1/admin/trust", adminKey, u); r.status != 500 {
		t.Errorf("upload while they cannot be read: %d %s", r.status, r.body)
	}
	time.Sleep(50 * time.Millisecond) // the first tries fail too
	rename("trust_updates_away", "trust_updates")
	next(protocol.TypeTrust)
	next(protocol.TypeRecipes)
	select {
	case typ := <-frames:
		t.Errorf("%s sent again without a reason", typ)
	case <-time.After(300 * time.Millisecond):
	}
	if ns := e.srv.nodes.WSNodes(); len(ns) != 1 || ns[0] != n {
		t.Error("the node reconnected")
	}
	if r := e.do("GET", "/v1/trust", nodeKey, nil); r.status != 200 || !strings.Contains(string(r.body), key.KeyID) {
		t.Errorf("GET /v1/trust afterwards: %d %s", r.status, r.body)
	}
}
