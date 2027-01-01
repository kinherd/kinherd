// SPDX-License-Identifier: Apache-2.0

package server

import (
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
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

// The limits form refuses a field that is not a number (an empty one must not become "no cap") and keeps a monthly
// cap it did not change, which is stored in bytes and shown in MiB.
func TestDashboardAccountLimitsForm(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	e.acctBrowser().register(newAuthenticator(), "alice", "")
	us, _ := e.st.Users()
	before := store.Limits{MaxKeys: 3, MaxNodes: 2, RatePerMin: 60, DailyQuota: 1000, MonthlyBytes: 5_000_000_000, MaxInFlight: 4}
	if err := e.st.SetAccountLimits(us[0].Owner, before); err != nil {
		t.Fatal(err)
	}
	b := login(t, e)
	_, page, _ := b.get("/admin/accounts")
	path := "/admin/accounts/" + strconv.FormatInt(us[0].ID, 10) + "/limits"
	form := func(field, value string) url.Values {
		f := url.Values{"csrf": {csrfOf(t, page)}}
		for _, m := range regexp.MustCompile(`<input name="(\w+)" type="number" min="0" required value="(\d+)">`).FindAllStringSubmatch(page, -1) {
			f.Set(m[1], m[2])
		}
		if len(f) != 7 {
			t.Fatalf("want six required limit fields: %v", f)
		}
		f.Set(field, value)
		return f
	}
	stored := func() store.Limits { l, _ := e.st.AccountLimits(us[0].Owner); return l }
	for _, name := range []string{"maxKeys", "maxNodes", "ratePerMin", "dailyQuota", "monthlyMiB", "maxInFlight"} {
		for _, v := range []string{"", "ten", "-1", "1.5"} {
			if st, body, _ := b.post(path, form(name, v)); st != http.StatusBadRequest || !strings.Contains(body, "enter a whole number, 0 or more") || stored() != before {
				t.Errorf("%s=%q: %d, stored %+v", name, v, st, stored())
			}
		}
	}
	if st, _, _ := b.post(path, form("maxKeys", "5")); st != http.StatusSeeOther || stored().MaxKeys != 5 || stored().MonthlyBytes != before.MonthlyBytes {
		t.Errorf("one field changed: %d, stored %+v", st, stored())
	}
	if st, _, _ := b.post(path, form("monthlyMiB", "10")); st != http.StatusSeeOther || stored().MonthlyBytes != 10<<20 {
		t.Errorf("monthly cap changed: %d, stored %+v", st, stored())
	}
	if st, _, _ := b.post(path, form("monthlyMiB", "99999999999999")); st != http.StatusBadRequest {
		t.Errorf("monthly cap too large: %d", st)
	}
}

// A key whose quota is not a number is refused, not created without a quota.
func TestDashboardKeyNumbers(t *testing.T) {
	e := newEnv(t, nil)
	b := login(t, e)
	_, page, _ := b.get("/admin/keys")
	f := url.Values{"csrf": {csrfOf(t, page)}, "name": {"lamp"}, "kind": {"client"}, "quota": {"1,000"}}
	if st, body, _ := b.post("/admin/keys", f); st != http.StatusBadRequest || !strings.Contains(body, "Daily quota: enter a whole number") {
		t.Fatalf("quota 1,000: %d", st)
	}
	f.Set("quota", "1000")
	if st, _, _ := b.post("/admin/keys", f); st != http.StatusOK {
		t.Fatalf("quota 1000: %d", st)
	}
}

// Revoke, Remove, Reject and Delete ask once more before they act, without a script: their forms sit in a <details>.
func TestPagesAskBeforeRemoving(t *testing.T) {
	form := regexp.MustCompile(`<form [^>]*action="[^"]*/(?:revoke|remove|reject|delete)"`)
	asked := 0
	for _, glob := range []string{"web/templates/*.html", "web/account/*.html"} {
		files, _ := fs.Glob(webFS, glob)
		for _, f := range files {
			b, _ := webFS.ReadFile(f)
			page := string(b)
			asked += strings.Count(page, `{{template "confirm"`)
			for _, m := range form.FindAllStringIndex(page, -1) {
				if strings.LastIndex(page[:m[0]], "<details") <= strings.LastIndex(page[:m[0]], "</details") {
					t.Errorf("%s: acts on the first click: %s", f, page[m[0]:m[1]])
				}
			}
		}
	}
	if asked < 10 {
		t.Errorf("only %d confirmations", asked)
	}
}
