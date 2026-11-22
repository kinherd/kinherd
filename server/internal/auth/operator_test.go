// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"strings"
	"testing"
)

func TestOperatorAllows(t *testing.T) {
	all := []string{"accounts:read", "accounts:invites", "accounts:limits", "accounts:disable", "events:read"}
	for _, c := range []struct {
		scopes       []string
		method, path string
		want         bool
	}{
		{all, "GET", "/v1/admin/events", true},
		{all, "GET", "/v1/admin/events/", true},
		{all, "GET", "/v1/admin/accounts", true},
		{all, "POST", "/v1/admin/accounts/invites", true},
		{all, "DELETE", "/v1/admin/accounts/invites/12", true},
		{all, "PUT", "/v1/admin/accounts/7/limits", true},
		{all, "POST", "/v1/admin/accounts/7/disable", true},
		{all, "POST", "/v1/admin/accounts/7/enable", false},    // not in the scopes
		{all, "DELETE", "/v1/admin/accounts/7", false},         // delete an account
		{all, "GET", "/v1/admin/accounts/7/export", false},     // export an account
		{all, "POST", "/v1/admin/accounts/7/enrolment", false}, // an owner enrolment code
		{all, "POST", "/v1/admin/import", false},
		{all, "GET", "/v1/admin/keys", false},
		{all, "POST", "/v1/admin/events", false},
		{all, "PUT", "/v1/admin/accounts/007/limits", false},
		{all, "PUT", "/v1/admin/accounts/0/limits", false},
		{all, "PUT", "/v1/admin/accounts/-1/limits", false},
		{all, "PUT", "/v1/admin/accounts//limits", false},
		{all, "PUT", "/v1/admin/accounts/policy/limits", false},
		{all, "GET", "/v1/admin//events", false},
		{all, "GET", "/v1/nodes", false},
		{all, "GET", "/v1/models", false},
		{[]string{"events:read"}, "GET", "/v1/admin/accounts", false},
		{[]string{"usage:read"}, "GET", "/v1/admin/usage", true},
		{nil, "GET", "/v1/admin/events", false},
		{[]string{"*"}, "GET", "/v1/admin/events", false},
	} {
		if got := OperatorAllows(c.scopes, c.method, c.path); got != c.want {
			t.Errorf("%v %s %s: %v, want %v", c.scopes, c.method, c.path, got, c.want)
		}
	}
}

func TestOperatorKeyPrincipal(t *testing.T) {
	a := New(nil, "pepper", strings.Repeat("a", 40), 60)
	a.SetOperatorKeys([]OperatorKey{{Name: "signup", Key: strings.Repeat("o", 40), Scopes: []string{"events:read"}}})
	p := a.Authenticate(strings.Repeat("o", 40))
	if p == nil || p.Kind != KindOperator || p.Name != "operator:signup" || len(p.Scopes) != 1 || p.Scopes[0] != "events:read" {
		t.Fatalf("operator principal %+v", p)
	}
	if p := a.Authenticate(strings.Repeat("a", 40)); p == nil || p.Kind != KindAdmin {
		t.Fatalf("admin principal %+v", p)
	}
	if d := a.Admit(p); d != nil {
		t.Fatalf("admit %+v", d)
	}
}
