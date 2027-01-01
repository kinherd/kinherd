// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"net/url"
	"path"
	"strings"

	"kinherd.dev/hub/server/internal/store"
)

// Return paths after sign-in (docs/ACCOUNTS.md): a signed-out visit to a deep link such as
// /account/devices?code=… goes to /account/signin?next=…, and signing in (passkey or recovery code) lands back there.
// Only same-origin account pages are accepted, so next can never send a browser to another site or to an API.

// nextBlocked are account paths a sign-in must never return to: ceremonies, one-time pages and sign-out.
var nextBlocked = []string{"/account/api", "/account/static", "/account/signin", "/account/signout", "/account/register",
	"/account/recover", "/account/welcome", "/account/export", "/account/enrol"}

// safeNext returns raw as a relative /account page path (with its query) when it is safe to redirect to, else "".
func safeNext(raw string) string {
	if raw == "" || len(raw) > 1024 || !strings.HasPrefix(raw, "/account") || strings.HasPrefix(raw, "//") ||
		strings.ContainsAny(raw, "\\\r\n\t") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return ""
	}
	p := u.Path
	if p != "/account" && !strings.HasPrefix(p, "/account/") {
		return "" // /accountx is not an account page
	}
	if path.Clean(p) != p || strings.Contains(u.RawPath, "%2") || strings.Contains(u.RawPath, "%5") {
		return "" // dot segments or encoded slashes
	}
	for _, b := range nextBlocked {
		if p == b || strings.HasPrefix(p, b+"/") {
			return ""
		}
	}
	u.Fragment, u.RawFragment = "", ""
	return u.RequestURI()
}

// signinURL is the sign-in page that returns to next (already checked by safeNext) afterwards.
func signinURL(next string) string {
	if next == "" {
		return "/account/signin"
	}
	return "/account/signin?next=" + url.QueryEscape(next)
}

// withNext appends next (already checked) to a local URL as its next parameter.
func withNext(u, next string) string {
	if next == "" {
		return u
	}
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	return u + sep + "next=" + url.QueryEscape(next)
}

// formPage is the page a form POST to p was most likely sent from: its section's page (/account/keys/7/revoke ->
// /account, /account/credits/share -> /account/credits), so a refused stale form can offer the way back.
func formPage(p string) string {
	section, _, _ := strings.Cut(strings.TrimPrefix(p, "/account/"), "/")
	switch section {
	case "devices", "credits", "groups", "security":
		return "/account/" + section
	}
	return "/account"
}

// csrfRefused answers a POST whose CSRF token does not match (a tab left open across a sign-out or a new sign-in):
// JSON for the API, a sign-in that returns to the form's page when there is no session any more, and otherwise the
// account layout with a way back, instead of bare text. The request is refused either way.
func (a *accounts) csrfRefused(w http.ResponseWriter, r *http.Request, sess *store.AccountSession, u store.User, path string) {
	if strings.HasPrefix(path, "/account/api/") || strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if sess == nil && !preSignIn(path) && !eitherSignedIn(path) {
			signedOut(w, http.StatusForbidden)
			return
		}
		jsonError(w, http.StatusForbidden, "this page is out of date (you signed in or out in another tab); reload it and try again")
		return
	}
	back := safeNext(r.PostFormValue("back"))
	if back == "" {
		back = formPage(path)
	}
	if sess == nil || path == "/account/recover" {
		http.Redirect(w, r, signinURL(back), http.StatusSeeOther)
		return
	}
	a.render(w, r, "stale", map[string]any{"Title": "Try again", "CSRF": sess.CSRF, "User": u, "Back": back}, http.StatusForbidden)
}
