// SPDX-License-Identifier: Apache-2.0

package server

import (
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// A dashboard page whose data cannot be read says so (503); it does not show an empty list.
func TestDashboardUnreadableDataIsAnError(t *testing.T) {
	e := newMarketEnv(t, nil)
	b := login(t, e)
	for i, c := range []struct{ table, page string }{
		{"keys", "/admin/keys"}, {"keys", "/admin/nodes"}, {"node_approvals", "/admin/nodes"}, {"recipe_status", "/admin/nodes"},
		{"results", "/admin/models"}, {"results", "/admin/registry"}, {"registry_moderation", "/admin/registry"}, {"audit", "/admin/audit"},
		{"waitlist", "/admin/waitlist"}, {"pairings", "/admin/devices/add"}, {"users", "/admin/accounts"}, {"invites", "/admin/accounts"},
		{"account_events", "/admin/accounts"}, {"owners", "/admin/owners"}, {"holds", "/admin/earnings"}, {"holds", "/admin/wallet"},
		{"listings", "/admin/prices"},
	} {
		if st, body, _ := b.get(c.page); st != http.StatusOK {
			t.Fatalf("%s before: %d %s", c.page, st, body)
		}
		gone := "gone" + strconv.Itoa(i) // a new name each time: a pooled connection may still know the last one
		if _, err := e.st.DB().Exec("ALTER TABLE " + c.table + " RENAME TO " + gone); err != nil {
			t.Fatal(err)
		}
		if st, _, _ := b.get(c.page); st != http.StatusServiceUnavailable {
			t.Errorf("%s without %s: %d", c.page, c.table, st)
		}
		if _, err := e.st.DB().Exec("ALTER TABLE " + gone + " RENAME TO " + c.table); err != nil {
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

// Looking at the dashboard does not change the numbers on it.
func TestDashboardOverviewDoesNotCountItself(t *testing.T) {
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{})
	key := e.key("app", "client", nil, 0)
	b := login(t, e)
	num := func() string {
		e.st.Flush()
		_, page, _ := b.get("/admin")
		m := regexp.MustCompile(`<span class="n">(\d+)</span><span>requests / 24 h`).FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("no number: %s", page)
		}
		return m[1]
	}
	before := num()
	for range 5 {
		num()
	}
	if got := num(); got != before {
		t.Errorf("page views counted: %s, then %s", before, got)
	}
	if r := e.do("POST", "/v1/models/stub-embed/run", key, jpegBytes(t)); r.status != 200 {
		t.Fatal(r.status)
	}
	n, _ := strconv.Atoi(before)
	if got := num(); got != strconv.Itoa(n+1) {
		t.Errorf("one request: %s, then %s", before, got)
	}
}

// The checklist follows what is stored: each step gets ticked off, and it goes after the first answer.
func TestDashboardGetStarted(t *testing.T) {
	e := newEnv(t, nil)
	b := login(t, e)
	page := func() string { e.st.Flush(); _, p, _ := b.get("/admin"); return p }
	p := page()
	if !strings.Contains(p, "Get started") || strings.Contains(p, `class="error"`) || !strings.Contains(p, "kinherd-node up") || strings.Contains(p, "offline.") ||
		strings.Index(p, "Add a device.") > strings.Index(p, "publisher key") || !strings.Contains(p, "/openai/v1/chat/completions") {
		t.Fatalf("new hub: %s", p)
	}
	e.node("tv", fakenode.Options{})
	if p = page(); strings.Count(p, `<span class="badge works">done</span>`) != 2 {
		t.Errorf("device and model are not ticked off: %s", p)
	}
	key := e.key("app", "client", nil, 0)
	if r := e.do("POST", "/v1/models/stub-embed/run", key, jpegBytes(t)); r.status != 200 {
		t.Fatal(r.status)
	}
	if p = page(); strings.Contains(p, "Get started") {
		t.Error("still shown after the first answer")
	}
}

// Paired devices that are not connected are offline, not missing: their step stays ticked off, and a finished
// checklist does not come back.
func TestDashboardDevicesOffline(t *testing.T) {
	e := newEnv(t, nil)
	e.key("tv", "node", nil, 0)
	b := login(t, e)
	_, p, _ := b.get("/admin")
	if !strings.Contains(p, "<strong>Your devices are offline.</strong> 1 paired") || !strings.Contains(p, "<small>/1</small>") || strings.Contains(p, "No device yet") {
		t.Errorf("a sleeping device looks like none: %s", p)
	}
	if !strings.Contains(p, `<span class="badge works">done</span> <strong>Add a device.</strong>`) {
		t.Errorf("a sleeping device is not ticked off: %s", p)
	}
	e.key("app", "client", nil, 0)
	e.st.Record(store.Entry{Time: time.Now(), Key: "app", Method: "POST", Endpoint: "/v1/models/m/run", Model: "m", Status: 200})
	e.st.Flush()
	if _, p, _ = b.get("/admin"); strings.Contains(p, "Get started") || !strings.Contains(p, "Your devices are offline.") {
		t.Errorf("the finished checklist came back: %s", p)
	}
}

func TestDashboardGetStartedHosted(t *testing.T) {
	if _, p := adminDashboard(t, hostedEnv(t), "/admin"); strings.Contains(p, "/openai/v1/chat") || !strings.Contains(p, "/v1/models</code>") {
		t.Errorf("hosted: shows a request this hub refuses: %s", p)
	}
}

// A key with 450 requests shows 450, also behind thousands of busier rows, and every row is on some page.
func TestDashboardUsageTotals(t *testing.T) {
	e := newEnv(t, nil)
	today := store.Day(time.Now())
	ins := func(key, n, rows string) {
		if _, err := e.st.DB().Exec(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<` + rows + `)
			INSERT INTO usage_daily(day,key_name,model,requests,errors,bytes_in,ms_total) SELECT '` + today + `','` + key + `','m'||i,` + n + `,0,0,0 FROM c`); err != nil {
			t.Fatal(err)
		}
	}
	ins("busy", "10", "5000")
	ins("quiet", "9", "50")
	b := login(t, e)
	_, p, _ := b.get("/admin/usage?days=30")
	if !regexp.MustCompile(`<td>quiet</td><td class="num">450</td>`).MatchString(p) {
		t.Error("the key's 450 requests are not its total")
	}
	if !strings.Contains(p, `page 1 of 51`) || !strings.Contains(p, `href="/admin/usage?days=30&amp;page=2"`) {
		t.Error("no pages")
	}
	_, p, _ = b.get("/admin/usage?days=30&page=51")
	if !strings.Contains(p, "quiet</td><td>m") || !strings.Contains(p, `href="/admin/usage?days=30&amp;page=50"`) || strings.Contains(p, "Older") {
		t.Error("the last page is not the end")
	}
}

// A moderation form comes back to the filter it was sent from.
func TestDashboardModerationKeepsFilter(t *testing.T) {
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{})
	b := login(t, e)
	_, p, _ := b.get("/admin/registry?status=works&all=1")
	m := regexp.MustCompile(`name="back" value="([^"]+)"`).FindStringSubmatch(p)
	if m == nil {
		t.Fatal("the page has no moderation form that names its filter")
	}
	st, _, h := b.post("/admin/registry/nodes/exclude", url.Values{"csrf": {csrfOf(t, p)}, "node": {"tv"}, "owner": {"1"}, "back": {html.UnescapeString(m[1])}})
	if st != http.StatusSeeOther || h.Get("Location") != "/admin/registry?status=works&all=1" {
		t.Errorf("exclude: %d to %s", st, h.Get("Location"))
	}
}

// The audit log does not call a self-hosted public address and an AI provider the same thing.
func TestDashboardPathLabels(t *testing.T) {
	e := newEnv(t, nil)
	for _, p := range []string{protocol.PathHubLAN, protocol.PathHubPublic, protocol.PathCloudProvider} {
		e.st.Record(store.Entry{Time: time.Now(), Key: "app", Method: "POST", Endpoint: "/v1/models/m/run", Status: 200, Path: p})
	}
	e.st.Flush()
	_, p, _ := login(t, e).get("/admin/audit?key=app")
	for _, want := range []string{"Local ✓", "Not on your network</span><br><span class=\"muted small\">hub-public", "Cloud provider</span><br><span class=\"muted small\">cloud-provider"} {
		if !strings.Contains(p, want) {
			t.Errorf("audit log lacks %q", want)
		}
	}
}
