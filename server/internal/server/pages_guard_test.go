// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

// The routes of /account and /admin as the handlers compare them: `path == "…"`, and a prefix with or without an end.
var (
	pageExactRe  = regexp.MustCompile(`[pP]ath == "(/(?:account|admin)(?:/[^"]*)?)"`)
	pagePrefixRe = regexp.MustCompile(`HasPrefix\(path, "(/(?:account|admin)/[^"]*)"\)(?: && strings\.HasSuffix\(path, "([^"]+)"\))?`)
)

// pageRoutes reads the routes from the code, so a new one is in the table without anybody thinking of it. What the
// handlers compare piece by piece is added here.
func pageRoutes(t *testing.T) []string {
	t.Helper()
	routes := []string{"/account/none", "/admin/none", "/account/keys/", "/admin/keys/",
		"/account/api/groups/1/provision-requests", "/account/api/provision-requests/1", "/account/api/provision-requests/1/close",
		"/account/api/provision-requests/1/optins", "/account/api/provision-requests/1/optins/1"}
	for _, a := range []string{"create", "delete", "invite", "remove", "share", "unshare", "join", "leave"} {
		routes = append(routes, "/account/groups/"+a)
	}
	for _, a := range []string{"disable", "enable", "limits", "delete"} {
		routes = append(routes, "/admin/accounts/1/"+a)
	}
	for _, a := range []string{"/admin/approvals/1/", "/admin/pair/1/"} {
		routes = append(routes, a+"approve", a+"reject")
	}
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range pageExactRe.FindAllStringSubmatch(string(src), -1) {
			routes = append(routes, m[1])
		}
		for _, m := range pagePrefixRe.FindAllStringSubmatch(string(src), -1) {
			routes = append(routes, m[1]+"1"+m[2])
		}
	}
	routes = slices.DeleteFunc(routes, func(r string) bool { return strings.Contains(r, "/static/") }) // files, the same for everybody
	slices.Sort(routes)
	return slices.Compact(routes)
}

// Who may do what on the pages of /account and /admin: the answer of every route to every method, signed out, and
// signed in without the page's token, from another site, and from the page itself (with an empty form). A changed cell
// is a changed permission or answer. When it is meant, copy the new line from the output to testdata/pages.txt.
func TestPageRouteTable(t *testing.T) {
	want, err := os.ReadFile("testdata/pages.txt")
	if err != nil {
		t.Error(err)
	}
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Groups.Enabled, c.Groups.Provision = true, true
		c.Market.Enabled, c.Market.PriceTable = true, true
	})
	e.acctBrowser().register(newAuthenticator(), "alice", "")
	u, err := e.st.UserByOwner(2)
	if err != nil {
		t.Fatal(err)
	}
	// signIn signs in anew for each request, because some routes end it
	signIn := func(path string) (cookie, token string) {
		if strings.HasPrefix(path, "/account") {
			s, csrf, err := e.st.CreateSession(u.ID, "", "", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if preSignIn(path) {
				csrf = strings.Repeat("a", 64)
			}
			return accountCookie + "=" + s + "; " + preCSRFCookie + "=" + strings.Repeat("a", 64), csrf
		}
		s, csrf := randomToken(), randomToken()
		e.srv.dash.mu.Lock()
		e.srv.dash.sessions[s] = &session{csrf: csrf, exp: time.Now().Add(time.Hour)}
		e.srv.dash.mu.Unlock()
		if path == "/admin/login" {
			return loginCookie + "=" + csrf, csrf
		}
		return sessionCookie + "=" + s, csrf
	}
	ask := func(method, path, cookie, token, origin string) string {
		ct, body := "application/x-www-form-urlencoded", "csrf="+token
		if strings.HasPrefix(path, "/account/api/") {
			ct, body = "application/json", "{}"
		}
		r := e.do(method, path, "", []byte(body), "Host", "hub.test", "Content-Type", ct, "Origin", origin, "Cookie", cookie, "X-CSRF-Token", token)
		if loc := r.header.Get("Location"); loc != "" {
			loc, _, _ = strings.Cut(loc, "?")
			return fmt.Sprint(r.status, " ", loc)
		}
		return fmt.Sprint(r.status)
	}
	got := []string{"# method path: signed out | signed in without the token | from another site | from the page"}
	for _, path := range pageRoutes(t) {
		var last string
		for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"} {
			cookie, token := signIn(path)
			out := ask(method, path, "", "", testOrigin)
			bare := ask(method, path, cookie, "", testOrigin)
			foreign := ask(method, path, cookie, token, "https://other.test")
			line := strings.Join([]string{out, bare, foreign, ask(method, path, cookie, token, testOrigin)}, " | ")
			if line == last {
				got[len(got)-1] = strings.Replace(got[len(got)-1], " "+path+":", ","+method+" "+path+":", 1)
			} else {
				got = append(got, method+" "+path+": "+line)
			}
			last = line
			if method == "GET" || method == "HEAD" {
				continue
			}
			if foreign != "403" {
				t.Errorf("%s %s from another site: %s, want 403", method, path, foreign)
			}
			if bare != "403" && !strings.HasPrefix(bare, "303 /account/signin") && path != "/admin/login" { // which shows its form again
				t.Errorf("%s %s without the token: %s, want a refusal", method, path, bare)
			}
		}
	}
	old := strings.Split(strings.TrimSpace(string(want)), "\n")
	for _, l := range old {
		if !slices.Contains(got, l) {
			t.Errorf("was %s", l)
		}
	}
	for _, l := range got {
		if !slices.Contains(old, l) {
			t.Errorf("now %s", l)
		}
	}
}
