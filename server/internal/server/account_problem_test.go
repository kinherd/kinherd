// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// Every limited account route: n calls pass, the next one is 429 with Retry-After and says when to try again, as JSON
// for the API and as a page for people. The limit belongs to the address (or the account), not to everybody.
func TestAccountRouteLimits(t *testing.T) {
	for _, c := range []struct {
		name, method, path string
		n                  int
		user               bool
	}{
		{"register", "POST", "/account/api/register/begin", 5, false},
		{"signin begin", "POST", "/account/api/signin/begin", 20, false},
		{"signin finish", "POST", "/account/api/signin/finish", 20, false},
		{"export begin", "POST", "/account/api/export/begin", 20, false},
		{"export finish", "POST", "/account/api/export/finish", 20, false},
		{"enrol begin", "POST", "/account/api/enrol/begin", 20, false},
		{"enrol page", "GET", "/account/enrol?code=x", 20, false},
		{"invite page", "GET", "/account/register?invite=x", 20, false},
		{"reauth", "POST", "/account/api/reauth/begin", 20, true},
		{"add passkey", "POST", "/account/api/passkeys/begin", 10, true},
		{"keys", "POST", "/account/keys", 20, true},
		{"groups", "POST", "/account/groups/create", 60, true},
		{"provision", "POST", "/account/api/groups/1/provision-requests", 60, true},
		{"credits share", "POST", "/account/credits/share", 120, true},
		{"credits stop", "POST", "/account/credits/stop", 120, true},
		{"credits report", "POST", "/account/credits/report", 120, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _ := creditsUIEnv(t, func(cfg *config.Config) {
				cfg.Groups.Enabled, cfg.Groups.Provision = true, true
				if !c.user {
					cfg.Accounts.Registration = store.RegistrationInvite
				}
			})
			// caller answers one call of a new browser at ip (signed in as handle when the route needs it)
			caller := func(ip, handle string) func() (*http.Response, string) {
				b := e.acctBrowser()
				page := "/account/signin"
				if c.user {
					b.register(newAuthenticator(), handle, "")
					page = "/account"
				}
				tok := b.csrf(page)
				return func() (*http.Response, string) {
					hdr := map[string]string{"X-Forwarded-For": ip}
					switch {
					case c.method == "GET":
						return b.do("GET", c.path, "", nil, hdr)
					case strings.HasPrefix(c.path, "/account/api/"):
						hdr["X-CSRF-Token"] = tok
						return b.do("POST", c.path, "application/json", nil, hdr)
					}
					return b.do("POST", c.path, "application/x-www-form-urlencoded", strings.NewReader("csrf="+tok), hdr)
				}
			}
			call := caller("203.0.113.9", "alice")
			for i := range c.n {
				if res, _ := call(); res.StatusCode == http.StatusTooManyRequests {
					t.Fatalf("call %d of %d is refused already", i+1, c.n)
				}
			}
			res, body := call()
			if wait, _ := strconv.Atoi(res.Header.Get("Retry-After")); res.StatusCode != http.StatusTooManyRequests || wait <= 0 {
				t.Fatalf("call %d: %d, Retry-After %q", c.n+1, res.StatusCode, res.Header.Get("Retry-After"))
			}
			if strings.HasPrefix(c.path, "/account/api/") {
				var out struct{ Error string }
				if err := json.Unmarshal([]byte(body), &out); err != nil || !strings.HasPrefix(out.Error, "Too many attempts. Try again in ") {
					t.Fatalf("not the API's error shape: %s", body)
				}
			} else if !strings.Contains(body, "Too many attempts. Try again in ") || !strings.Contains(body, `<main id="main"`) || !strings.Contains(body, "Go back") {
				t.Fatalf("not a page with a way back: %s", body)
			}
			if res, _ := caller("198.51.100.7", "bob")(); res.StatusCode == http.StatusTooManyRequests {
				t.Fatal("somebody else is refused too")
			}
		})
	}
}

// Only the answer to a request without a session is marked "signin": a refused passkey is a 401 as well, and the
// page has to show its message.
func TestAccountAPISignedOutMark(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	anon := e.acctBrowser()
	tok := anon.csrf("/account/signin")
	if st, out := anon.api("/account/api/reauth/begin", tok, nil); st != http.StatusUnauthorized || out["signin"] != true {
		t.Fatalf("signed out: %d %v", st, out)
	}
	if st, out := anon.api("/account/api/reauth/begin", strings.Repeat("0", 64), nil); st != http.StatusForbidden || out["signin"] != true {
		t.Fatalf("signed out with the token of the ended session: %d %v", st, out)
	}
	if st, out := anon.signin(newAuthenticator()); st != http.StatusUnauthorized || out["signin"] != nil || out["error"] == nil {
		t.Fatalf("unknown passkey: %d %v", st, out)
	}
	if st, out := anon.api("/account/api/signin/begin", strings.Repeat("0", 64), nil); st != http.StatusForbidden || out["signin"] != nil {
		t.Fatalf("an old sign-in page: %d %v", st, out)
	}
	// a form without a session gets a page that says so
	if res, body := anon.form("/account/keys", anon.csrf("/account/signin"), url.Values{"name": {"x"}}); res.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(body, `<main id="main"`) || !strings.Contains(body, "/account/signin?next=%2Faccount") {
		t.Fatalf("form signed out: %d %s", res.StatusCode, body)
	}
}

// Data the database does not give is an error page, never "No keys yet".
func TestAccountUnreadableDataIsAnError(t *testing.T) {
	e, _ := creditsUIEnv(t, nil)
	e.srv.setLedger(e.st)
	b, _ := creditsUser(e, "alice")
	for i, c := range []struct{ table, page string }{
		{"keys", "/account"}, {"account_limits", "/account"}, {"usage_daily", "/account"}, {"keys", "/account/devices"}, {"pairings", "/account/devices"},
		{"account_events", "/account/security"}, {"group_members", "/account/groups"}, {"keys", "/account/credits"}, {"listings", "/account/credits"},
	} {
		if res, body := b.get(c.page); res.StatusCode != http.StatusOK {
			t.Fatalf("%s before: %d %s", c.page, res.StatusCode, body)
		}
		gone := "gone" + strconv.Itoa(i) // a new name each time: a pooled connection may still know the last one
		if _, err := e.st.DB().Exec("ALTER TABLE " + c.table + " RENAME TO " + gone); err != nil {
			t.Fatal(err)
		}
		res, body := b.get(c.page)
		if res.StatusCode != http.StatusServiceUnavailable || strings.Contains(body, "No keys yet") || strings.Contains(body, "No devices yet") {
			t.Errorf("%s without %s: %d", c.page, c.table, res.StatusCode)
		}
		if _, err := e.st.DB().Exec("ALTER TABLE " + gone + " RENAME TO " + c.table); err != nil {
			t.Fatal(err)
		}
	}
}

// All keys of an account share its daily quota for direct tickets too: a fresh key whose own quota allows far more
// gets a ticket for no more uses than the account has left.
func TestAccountQuotaBoundsTicketsOfAllKeys(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.DailyQuota = 4
	})
	e.acctBrowser().register(newAuthenticator(), "alice", "")
	us, _ := e.st.Users()
	owner := us[0].Owner
	_, tok, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.phone", Kind: store.KindNode, Owner: owner})
	if err != nil {
		t.Fatal(err)
	}
	e.directNode("alice.phone", tok, fakenode.Options{Name: "alice.phone", Direct: &protocol.Direct{Endpoints: []string{"https://192.168.100.2:9443"},
		CertSha256: certA, Subnets: []string{"192.168.100.0/24"}}})
	key := func(name string) string {
		_, s, err := e.st.CreateOwnerKey(e.cfg.KeyPepper, store.NewKey{Name: "alice." + name, Kind: store.KindClient, Owner: owner, Scopes: []string{"*"}, DailyQuota: 100}, 10)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	one, two := key("one"), key("two")
	for range 2 {
		if r := e.do("POST", "/v1/models/stub-embed/run", one, jpegBytes(t)); r.status != 200 {
			t.Fatalf("run: %d %s", r.status, r.body)
		}
	}
	// Two requests are used and the route call is the third, so one of the account's four is left.
	r, a := e.route(two, `{"model":"stub-embed","client":{"addrs":["192.168.100.78"]}}`)
	if r.status != 200 || len(directNodes(a)) != 1 || a.Candidates[0].Uses > 1 {
		t.Fatalf("want one ticket for one use: %d %s", r.status, r.body)
	}
	// The ticket holds the last one. The day's quota is not used up: no wait until midnight, and no event about it.
	rr := e.do("POST", "/v1/models/stub-embed/run", one, jpegBytes(t))
	wait, _ := strconv.Atoi(rr.header.Get("Retry-After"))
	if rr.status != http.StatusTooManyRequests || errCode(t, rr) != "rate_limited" || wait < 1 || wait > 90 {
		t.Errorf("while the last request is reserved: %d, Retry-After %d, %s", rr.status, wait, rr.body)
	}
	if evs := quotaEvents(t, e, "dailyQuota"); len(evs) != 0 {
		t.Errorf("quota.reached for reserved uses: %v", evs)
	}
}

// A new key's secret survives a page that could not be read: the next load still shows it, once.
func TestAccountSecretSurvivesAFailedRead(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	alice.do(http.MethodPost, "/account/keys", "application/x-www-form-urlencoded",
		strings.NewReader(url.Values{"name": {"laptop"}, "csrf": {alice.csrf("/account")}}.Encode()), nil)
	rename := func(from, to string) {
		if _, err := e.st.DB().Exec("ALTER TABLE " + from + " RENAME TO " + to); err != nil {
			t.Fatal(err)
		}
	}
	rename("usage_daily", "gone")
	if res, body := alice.get("/account"); res.StatusCode != http.StatusServiceUnavailable || secretRE.MatchString(body) {
		t.Fatalf("unreadable: %d", res.StatusCode)
	}
	rename("gone", "usage_daily")
	if _, body := alice.get("/account"); !secretRE.MatchString(body) {
		t.Error("the secret is lost")
	}
	if _, body := alice.get("/account"); secretRE.MatchString(body) {
		t.Error("the secret shows twice")
	}
}
