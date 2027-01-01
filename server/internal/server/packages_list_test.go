// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strings"
	"testing"
)

// The admin address lists the packages as /v1/packages does, and every other list of the admin API answers too.
func TestAdminLists(t *testing.T) {
	priv, trusted := publisher(t)
	e := newEnv(t, trusted)
	if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(pkgFiles(t, priv, "pkg-a", "1", []byte("model")))); r.status != 201 {
		t.Fatalf("upload: %d %s", r.status, r.body)
	}
	want := e.do("GET", "/v1/packages", adminKey, nil)
	if want.status != 200 || !strings.Contains(string(want.body), `"id":"pkg-a"`) {
		t.Fatalf("/v1/packages: %d %s", want.status, want.body)
	}
	for _, path := range []string{"/v1/admin/packages", "/v1/admin/packages/"} {
		if r := e.do("GET", path, adminKey, nil); r.status != 200 || string(r.body) != string(want.body) {
			t.Errorf("%s: %d %s", path, r.status, r.body)
		}
	}
	for _, list := range []string{"accounts", "accounts/invites", "approvals", "audit", "events", "keys", "market", "owners", "pairings", "probes",
		"recipes", "releases", "revocations", "trust", "usage"} {
		if r := e.do("GET", "/v1/admin/"+list, adminKey, nil); r.status != 200 {
			t.Errorf("%s: %d %s", list, r.status, r.body)
		}
	}
}
