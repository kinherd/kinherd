// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/store"
)

// A body that the admin API reads strictly is one JSON object and nothing after it, also not a bracket too many.
func TestStrictBodiesEndAfterTheObject(t *testing.T) {
	e := creditsEnv(t, nil)
	alice := e.mkAccount("alice")
	owner := fmt.Sprintf("/v1/admin/owners/%d", alice.Owner)
	key, _, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "app", Kind: store.KindClient, Owner: alice.Owner})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path, key, body string }{
		{"POST", "/v1/admin/keys", adminKey, `{"name":"second","kind":"client"}`},
		{"PATCH", "/v1/admin/keys/" + itoa64(key.ID), adminKey, `{"reach":"own"}`},
		{"PUT", "/v1/admin/keys/" + itoa64(key.ID) + "/limits", adminKey, `{"tpmLimit":100}`},
		{"POST", "/v1/admin/owners", adminKey, `{"name":"robot"}`},
		{"POST", owner + "/keys", adminKey, `{"name":"third","kind":"client"}`},
		{"POST", owner + "/teams", adminKey, `{"name":"ml"}`},
		{"PUT", owner + "/alerts", adminKey, `{"thresholds":[50]}`},
		{"POST", "/v1/admin/accounts/invites", adminKey, `{}`},
		{"POST", "/v1/admin/credits/grants", creditsWriteKey, fmt.Sprintf(`{"owner":%d,"credits":"1","ref":"r1","actor":"ops"}`, alice.Owner)},
		{"PUT", "/v1/admin/credits/prices", adminKey, `{"version":"v1","sizeMultipliers":{"S":1,"M":2,"L":4},"maxPrice":1,"models":{"stub-embed":0.1}}`},
	} {
		sep := ","
		if c.body == "{}" {
			sep = ""
		}
		for _, bad := range []string{c.body + " }", c.body + "]", c.body + " {}", c.body + "x", `{"unknownField":1` + sep + strings.TrimPrefix(c.body, "{")} {
			if r := e.do(c.method, c.path, c.key, []byte(bad)); r.status != 400 {
				t.Errorf("%s %s %s: %d %s", c.method, c.path, bad, r.status, r.body)
			}
		}
		if r := e.do(c.method, c.path, c.key, []byte(c.body+"\n")); r.status/100 != 2 {
			t.Errorf("%s %s %s: %d %s", c.method, c.path, c.body, r.status, r.body)
		}
	}
}
