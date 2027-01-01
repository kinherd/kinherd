// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"testing"
)

// A dashboard page whose data cannot be read says so (503); it does not show an empty list.
func TestDashboardUnreadableDataIsAnError(t *testing.T) {
	e := newMarketEnv(t, nil)
	b := login(t, e)
	for _, c := range []struct{ table, page string }{
		{"keys", "/admin/keys"}, {"keys", "/admin/nodes"}, {"node_approvals", "/admin/nodes"}, {"recipe_status", "/admin/nodes"},
		{"results", "/admin/models"}, {"results", "/admin/registry"}, {"registry_moderation", "/admin/registry"}, {"audit", "/admin/audit"},
		{"waitlist", "/admin/waitlist"}, {"pairings", "/admin/devices/add"}, {"users", "/admin/accounts"}, {"invites", "/admin/accounts"},
		{"account_events", "/admin/accounts"}, {"owners", "/admin/owners"}, {"holds", "/admin/earnings"}, {"holds", "/admin/wallet"},
		{"listings", "/admin/prices"},
	} {
		if st, body, _ := b.get(c.page); st != http.StatusOK {
			t.Fatalf("%s before: %d %s", c.page, st, body)
		}
		if _, err := e.st.DB().Exec("ALTER TABLE " + c.table + " RENAME TO gone"); err != nil {
			t.Fatal(err)
		}
		if st, _, _ := b.get(c.page); st != http.StatusServiceUnavailable {
			t.Errorf("%s without %s: %d", c.page, c.table, st)
		}
		if _, err := e.st.DB().Exec("ALTER TABLE gone RENAME TO " + c.table); err != nil {
			t.Fatal(err)
		}
	}
}
