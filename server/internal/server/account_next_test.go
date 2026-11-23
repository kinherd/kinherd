// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"/account":                              "/account",
		"/account/devices?code=ABCD-EFGH":       "/account/devices?code=ABCD-EFGH",
		"/account/credits#share":                "/account/credits",
		"/account/groups/3":                     "/account/groups/3",
		"":                                      "",
		"https://evil.test/account":             "",
		"//evil.test/account":                   "",
		"/accountx":                             "",
		"/account/../admin":                     "",
		"/account/./devices":                    "",
		"/account/%2e%2e/admin":                 "",
		"/account/devices%2f..%2f..%2fx":        "",
		"/account\\evil":                        "",
		"/account/devices\r\nSet-Cookie:x":      "",
		"/account/api/keys":                     "",
		"/account/signout":                      "",
		"/account/signin?next=/account":         "",
		"/account/static/account.js":            "",
		"/account/welcome":                      "",
		"/account/recover":                      "",
		"/admin":                                "",
		"javascript:alert(1)":                   "",
		"/account/" + strings.Repeat("a", 1100): "",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
	if got := signinURL("/account/devices?code=AB"); got != "/account/signin?next=%2Faccount%2Fdevices%3Fcode%3DAB" {
		t.Fatalf("signinURL %q", got)
	}
	if got := withNext("/account/security?recovered=1", "/account/credits"); got != "/account/security?recovered=1&next=%2Faccount%2Fcredits" {
		t.Fatalf("withNext %q", got)
	}
}

// A signed-out deep link (the device-pairing link with its code) survives the passkey sign-in.
func TestAccountSigninReturnsToDeepLink(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	a := newAuthenticator()
	e.acctBrowser().register(a, "hana", "")

	b := e.acctBrowser()
	res, _ := b.get("/account/devices?code=ABCD-EFGH")
	loc := res.Header.Get("Location")
	if res.StatusCode != http.StatusSeeOther || loc != "/account/signin?next=%2Faccount%2Fdevices%3Fcode%3DABCD-EFGH" {
		t.Fatalf("signed-out deep link: %d %q", res.StatusCode, loc)
	}
	_, page := b.get(loc)
	if !strings.Contains(page, `data-next="/account/devices?code=ABCD-EFGH"`) || !strings.Contains(page, `name="next" value="/account/devices?code=ABCD-EFGH"`) {
		t.Fatalf("sign-in page does not carry next: %s", page)
	}
	tok := b.csrf(loc)
	st, opts := b.api("/account/api/signin/begin", tok, nil)
	if st != 200 {
		t.Fatalf("begin %d", st)
	}
	st, out := b.api("/account/api/signin/finish?next="+url.QueryEscape("/account/devices?code=ABCD-EFGH"), tok, a.get(t, opts, b.origin))
	if st != 200 || out["redirect"] != "/account/devices?code=ABCD-EFGH" {
		t.Fatalf("finish: %d %v", st, out)
	}
	// signed in, the sign-in page forwards to next as well
	if res, _ := b.get(loc); res.Header.Get("Location") != "/account/devices?code=ABCD-EFGH" {
		t.Fatalf("signed-in sign-in page: %q", res.Header.Get("Location"))
	}

	// an off-site or API next is ignored: the redirect is the overview
	c := e.acctBrowser()
	tok = c.csrf("/account/signin")
	_, opts = c.api("/account/api/signin/begin", tok, nil)
	if st, out := c.api("/account/api/signin/finish?next="+url.QueryEscape("//evil.test/account"), tok, a.get(t, opts, c.origin)); st != 200 || out["redirect"] != "/account" {
		t.Fatalf("hostile next: %d %v", st, out)
	}
	if _, page := e.acctBrowser().get("/account/signin?next=https://evil.test/"); strings.Contains(page, "evil.test") {
		t.Fatal("hostile next rendered on the sign-in page")
	}
}

func TestAccountRecoveryKeepsNext(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	codes := e.acctBrowser().register(newAuthenticator(), "ivan", "")
	b := e.acctBrowser()
	tok := b.csrf("/account/signin?next=%2Faccount%2Fcredits")
	res, _ := b.form("/account/recover", tok, url.Values{"handle": {"ivan"}, "code": {codes[0]}, "next": {"/account/credits"}})
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || loc != "/account/security?recovered=1&next=%2Faccount%2Fcredits" {
		t.Fatalf("recover: %d %q", res.StatusCode, loc)
	}
	if _, body := b.get("/account/security?recovered=1&next=%2Faccount%2Fcredits"); !strings.Contains(body, `<a href="/account/credits">continue where you were</a>`) {
		t.Fatalf("security page has no way on: %s", body)
	}
	// a hostile next is dropped
	d := e.acctBrowser()
	tok = d.csrf("/account/signin")
	res, _ = d.form("/account/recover", tok, url.Values{"handle": {"ivan"}, "code": {codes[1]}, "next": {"https://evil.test/"}})
	if loc := res.Header.Get("Location"); loc != "/account/security?recovered=1" {
		t.Fatalf("hostile next kept: %q", loc)
	}
}

// A form from a tab that outlived its session is refused as before, but with a page and a way back.
func TestAccountStaleFormIsRefusedWithAPage(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	a := newAuthenticator()
	b := e.acctBrowser()
	b.register(a, "jade", "")
	stale := b.csrf("/account")
	// sign out and back in (another tab): the old token no longer matches
	b.form("/account/signout", stale, url.Values{})
	if st, _ := b.signin(a); st != 200 {
		t.Fatal("sign in again")
	}
	before, _ := e.st.OwnerKeys(1, false)
	res, body := b.form("/account/keys", stale, url.Values{"name": {"laptop"}})
	if res.StatusCode != http.StatusForbidden || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") ||
		!strings.Contains(body, "This page was out of date") || !strings.Contains(body, `href="/account"`) {
		t.Fatalf("signed-in stale form: %d %s %s", res.StatusCode, res.Header.Get("Content-Type"), body)
	}
	res, body = b.form("/account/credits/share", stale, url.Values{"node": {"x"}})
	if res.StatusCode != http.StatusForbidden || !strings.Contains(body, `href="/account/credits"`) {
		t.Fatalf("stale credits form: %d %s", res.StatusCode, body)
	}
	if after, _ := e.st.OwnerKeys(1, false); len(after) != len(before) {
		t.Fatal("a stale form changed something")
	}
	// JSON callers get JSON
	if st, out := b.api("/account/api/passkeys/begin", stale, nil); st != http.StatusForbidden || out["error"] == nil {
		t.Fatalf("stale JSON: %d %v", st, out)
	}
	// no session at all: sign in, then back to the form's page
	anon := e.acctBrowser()
	res, _ = anon.form("/account/devices/pair", stale, url.Values{})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/account/signin?next=%2Faccount%2Fdevices" {
		t.Fatalf("signed-out stale form: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	// cross-origin is still refused before any of this
	b.origin = "https://evil.test"
	if res, _ := b.form("/account/keys", stale, url.Values{}); res.StatusCode != http.StatusForbidden || strings.Contains(res.Header.Get("Content-Type"), "html") {
		t.Fatalf("cross-origin: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
}
