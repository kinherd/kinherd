// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"testing"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/store"
)

// GET /v1/admin/usage?by=owner totals each account's requests and relayed bytes per day; ?owner= narrows the rows.
func TestAdminUsageByOwner(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.mkAccount("alice")
	e.node("tv", fakenode.Options{})
	e.ownerNode(alice.Owner, "alice.tv", []string{"stub-embed"})
	_, ak, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.app", Owner: alice.Owner})
	if err != nil {
		t.Fatal(err)
	}
	home := e.key("home-app", store.KindClient, nil, 0)
	img := jpegBytes(t)
	var aliceOut int64
	for i := 0; i < 2; i++ {
		r := e.do("POST", "/v1/models/stub-embed/run", ak, img)
		if r.status != 200 {
			t.Fatalf("alice run: %d %s", r.status, r.body)
		}
		aliceOut += int64(len(r.body))
	}
	if r := e.do("POST", "/v1/models/stub-embed/run", home, img); r.status != 200 {
		t.Fatalf("home run: %d %s", r.status, r.body)
	}
	e.st.Flush()

	var by struct{ Usage []store.OwnerUsage }
	r := e.do("GET", "/v1/admin/usage?by=owner&days=1", adminKey, nil)
	if err := json.Unmarshal(r.body, &by); err != nil || r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	got := map[int64]store.OwnerUsage{}
	for _, u := range by.Usage {
		got[u.Owner] = u
	}
	a := got[alice.Owner]
	if a.Requests != 2 || a.Relayed() != 2 || a.BytesIn != 2*int64(len(img)) || a.BytesOut != aliceOut {
		t.Fatalf("alice %+v (out %d)", a, aliceOut)
	}
	if h := got[store.HomeOwner]; h.Requests < 1 {
		t.Fatalf("operator %+v", h)
	}

	var rows struct{ Usage []store.Usage }
	r = e.do("GET", "/v1/admin/usage?owner="+itoa64(alice.Owner), adminKey, nil)
	_ = json.Unmarshal(r.body, &rows)
	if len(rows.Usage) != 1 || rows.Usage[0].Key != "alice.app" || rows.Usage[0].Owner != alice.Owner || rows.Usage[0].BytesOut != aliceOut {
		t.Fatalf("alice's rows: %s", r.body)
	}
	r = e.do("GET", "/v1/admin/usage?by=owner&owner="+itoa64(alice.Owner), adminKey, nil)
	_ = json.Unmarshal(r.body, &by)
	if len(by.Usage) != 1 || by.Usage[0].Owner != alice.Owner {
		t.Fatalf("by owner for alice: %s", r.body)
	}
	for _, bad := range []string{"?by=model", "?owner=x", "?owner=-2"} {
		if r := e.do("GET", "/v1/admin/usage"+bad, adminKey, nil); r.status != 400 {
			t.Errorf("%s: %d", bad, r.status)
		}
	}
	if r := e.do("GET", "/v1/admin/usage?by=owner", ak, nil); r.status != 403 && r.status != 401 {
		t.Fatalf("a client key read the usage of all owners: %d", r.status)
	}
}
