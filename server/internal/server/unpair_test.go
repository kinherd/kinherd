// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

// A node removes its own pairing (the app's Reset pairing): its key is revoked and an account's device slot frees up.
func TestNodeUnpairsItself(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	e.acctBrowser().register(newAuthenticator(), "alice", "")
	users, _ := e.st.Users()
	owner := users[0].Owner
	_, nodeKey, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.phone", Kind: store.KindNode, Owner: owner})
	if err != nil {
		t.Fatal(err)
	}
	_, otherNode, _ := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.tv", Kind: store.KindNode, Owner: owner})
	client := e.key("app", "client", nil, 0)
	before, _ := e.st.OwnerNodeSlots(owner)

	if r := e.do("GET", "/v1/nodes/unpair", nodeKey, nil); r.status != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", r.status)
	}
	for name, k := range map[string]string{"client": client, "admin": adminKey, "none": ""} {
		if r := e.do("POST", "/v1/nodes/unpair", k, nil); r.status != http.StatusForbidden && r.status != http.StatusUnauthorized {
			t.Fatalf("%s key: %d %s", name, r.status, r.body)
		}
	}
	if r := e.do("POST", "/v1/nodes/unpair", nodeKey, nil); r.status != 200 {
		t.Fatalf("unpair: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/publishers", nodeKey, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("revoked key still works: %d", r.status)
	}
	if r := e.do("POST", "/v1/nodes/unpair", nodeKey, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("second unpair: %d", r.status)
	}
	if after, _ := e.st.OwnerNodeSlots(owner); after != before-1 {
		t.Fatalf("slots %d -> %d", before, after)
	}
	// only itself: the other device is untouched
	if r := e.do("GET", "/v1/publishers", otherNode, nil); r.status != 200 {
		t.Fatalf("other device: %d", r.status)
	}
}

// A node still waiting for approval may withdraw itself, also over the LAN listener.
func TestPendingNodeUnpairsOverLAN(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.RequireNodeApproval = true })
	k, secret, _, err := e.srv.createPairedKey(store.PairedKey{Name: "tv", Source: "code"}, false)
	if err != nil {
		t.Fatal(err)
	}
	lan := httptest.NewServer(e.srv.LANHandler())
	defer lan.Close()
	req, _ := http.NewRequest("POST", lan.URL+"/v1/nodes/unpair", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("pending unpair over LAN: %d", res.StatusCode)
	}
	if got, _ := e.st.KeyByID(k.ID); got.RevokedAt == nil {
		t.Fatalf("key not revoked: %+v", got)
	}
}

// An answer from a page that is out of date, for a device that has removed itself meanwhile, finds nothing pending.
func TestStaleApprovalIsNotFound(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.RequireNodeApproval = true })
	for _, action := range []string{"approve", "reject"} {
		k, secret, _, err := e.srv.createPairedKey(store.PairedKey{Name: "tv", Source: "code"}, false)
		if err != nil {
			t.Fatal(err)
		}
		if r := e.do("POST", nodeUnpairPath, secret, nil); r.status != 200 {
			t.Fatalf("unpair: %d %s", r.status, r.body)
		}
		if r := e.do("POST", "/v1/admin/approvals/"+itoa64(k.ID)+"/"+action, adminKey, nil); r.status != 404 {
			t.Errorf("%s: %d %s", action, r.status, r.body)
		}
		if st, err := e.st.ApprovalStatus(k.ID); err != nil || st != store.ApprovalPending {
			t.Errorf("%s: the record says %q, %v", action, st, err)
		}
	}
}
