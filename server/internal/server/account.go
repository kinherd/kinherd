// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// Self-service accounts at /account (docs/ACCOUNTS.md): passkey registration (by the operator's policy) and
// sign-in, recovery codes, persistent hashed sessions, CSRF on every change, per-IP rate limits and an events log.
// Everything an account page reads or writes is scoped to the session's owner.

const (
	accountCookie   = "aigw_account"   // session token
	ceremonyCookie  = "aigw_ceremony"  // WebAuthn ceremony id (5 minutes)
	preCSRFCookie   = "aigw_account_p" // CSRF token before sign-in (double submit)
	accountIdle     = 12 * time.Hour
	accountAbsolute = 30 * 24 * time.Hour
	signinDays      = 30 // how long ended sessions and used or expired one-time codes stay in the database
	ceremonyTTL     = 5 * time.Minute
	maxCeremonyBody = 64 << 10
)

type ceremony struct {
	kind    string // register, signin, addkey
	data    webauthn.SessionData
	exp     time.Time
	handle  string
	display string
	invite  string
	wid     []byte
	uid     int64 // addkey, reauth, enrol
	name    string
	code    string // enrol: the enrolment code (checked again, and used, when the passkey is added)
}

// flashCodes are a new account's recovery codes, kept in memory only until the welcome page shows them (at most
// 10 minutes).
type flashCodes struct {
	codes []string
	exp   time.Time
}

// flashKey is a key just created, kept in memory only until the overview shows its secret once (at most 10 minutes).
// Creating a key redirects to the overview, so a reload cannot submit the form again.
type flashKey struct {
	secret, name   string
	market, shared bool
	exp            time.Time
}

type accounts struct {
	s     *Server
	wa    *webauthn.WebAuthn // nil without publicBase: accounts are then unavailable
	rpErr string
	pages map[string]*template.Template
	lim   *windowLimiter

	mu         sync.Mutex
	ceremonies map[string]*ceremony
	flash      map[string]flashCodes  // session hash → recovery codes to show once
	keyFlash   map[string]flashKey    // session hash → the key just created, to show once
	exports    map[string]exportGrant // download grant hash → account (account_export.go)
}

// tmplDict builds the named arguments of a shared template block: key, value, key, value …
func tmplDict(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			m[k] = kv[i+1]
		}
	}
	return m
}

func newAccounts(s *Server) *accounts {
	a := &accounts{s: s, pages: map[string]*template.Template{}, lim: newWindowLimiter(),
		ceremonies: map[string]*ceremony{}, flash: map[string]flashCodes{}, keyFlash: map[string]flashKey{}, exports: map[string]exportGrant{}}
	funcs := template.FuncMap{
		"ago": ago,
		// minutes until t, at least 1 (pairing codes)
		"left": func(t time.Time) string {
			return strconv.Itoa(max(1, int(time.Until(t).Round(time.Minute).Minutes()))) + " min"
		},
		"dict": tmplDict,
		// requestcap says how many requests an account may send ("" without a cap: 0 means none).
		"requestcap": func(l store.Limits) string {
			var parts []string
			if l.RatePerMin > 0 {
				parts = append(parts, strconv.Itoa(l.RatePerMin)+" per minute")
			}
			if l.DailyQuota > 0 {
				parts = append(parts, strconv.Itoa(l.DailyQuota)+" per day")
			}
			if parts == nil {
				return ""
			}
			return "up to " + strings.Join(parts, " and ")
		},
		"date": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") },
		"dateptr": func(t *time.Time) string {
			if t == nil {
				return "never"
			}
			return ago(*t)
		},
		"browser": browserName,
		"asset":   func(name string) string { return assetURL("/account/static/", name) },
		"event":   eventText,
	}
	layout := template.Must(template.New("layout.html").Funcs(funcs).ParseFS(webFS, "web/account/layout.html"))
	names, _ := fs.Glob(webFS, "web/account/*.html")
	for _, n := range names {
		base := strings.TrimSuffix(strings.TrimPrefix(n, "web/account/"), ".html")
		if base == "layout" {
			continue
		}
		a.pages[base] = template.Must(template.Must(layout.Clone()).ParseFS(webFS, n))
	}
	a.wa, a.rpErr = newRelyingParty(s.cfg.Name, s.cfg.PublicBase, s.cfg.Accounts.RPID, s.cfg.Accounts.ExtraOrigins)
	if a.rpErr != "" && s.cfg.Accounts.Enabled {
		slog.Warn("accounts: passkeys unavailable", "reason", a.rpErr)
	}
	return a
}

// available reports whether people can use /account on this hub (enabled and passkeys configured).
func (a *accounts) available() bool { return a != nil && a.s.cfg.Accounts.Enabled && a.wa != nil }

// newRelyingParty configures WebAuthn for publicBase: the RP ID is rpID (accounts.rpID, checked at startup to be
// the host or a registrable parent of it) or else the host. WebAuthn refuses IP addresses.
func newRelyingParty(name, publicBase, rpID string, extra []string) (*webauthn.WebAuthn, string) {
	if publicBase == "" {
		return nil, "publicBase is not set (passkeys need the hub's public https URL)"
	}
	u, err := url.Parse(publicBase)
	if err != nil || u.Hostname() == "" {
		return nil, "publicBase is not a URL"
	}
	host := u.Hostname()
	if strings.Trim(host, "0123456789.") == "" || strings.Contains(host, ":") {
		return nil, "publicBase is an IP address; passkeys need a domain name"
	}
	if u.Scheme != "https" && host != "localhost" {
		return nil, "publicBase must be https (or http://localhost)"
	}
	if rpID == "" {
		rpID = host
	} else if rpID != strings.ToLower(host) && !strings.HasSuffix(strings.ToLower(host), "."+rpID) {
		return nil, "accounts.rpID is neither publicBase's host nor a parent domain of it"
	}
	origins := append([]string{u.Scheme + "://" + u.Host}, extra...)
	wa, err := webauthn.New(&webauthn.Config{RPID: rpID, RPDisplayName: name, RPOrigins: origins,
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Enforce: true, Timeout: ceremonyTTL},
			Registration: webauthn.TimeoutConfig{Enforce: true, Timeout: ceremonyTTL},
		}})
	if err != nil {
		return nil, err.Error()
	}
	return wa, ""
}

// waUser adapts a stored account to webauthn.User.
type waUser struct {
	u     store.User
	creds []webauthn.Credential
}

func (w *waUser) WebAuthnID() []byte                         { return w.u.WebAuthnID }
func (w *waUser) WebAuthnName() string                       { return w.u.Handle }
func (w *waUser) WebAuthnDisplayName() string                { return firstNonEmpty(w.u.DisplayName, w.u.Handle) }
func (w *waUser) WebAuthnCredentials() []webauthn.Credential { return w.creds }

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func (a *accounts) loadUser(u store.User) (*waUser, error) {
	pks, err := a.s.st.Passkeys(u.ID)
	if err != nil {
		return nil, err
	}
	w := &waUser{u: u}
	for _, p := range pks {
		var c webauthn.Credential
		if json.Unmarshal(p.Data, &c) == nil {
			w.creds = append(w.creds, c)
		}
	}
	return w, nil
}

func (a *accounts) cookie(r *http.Request, name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/account", MaxAge: maxAge, HttpOnly: true,
		Secure: a.s.secureCookies(r), SameSite: http.SameSiteStrictMode}
}

func (a *accounts) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(a.s.cfg.PublicBase, "https://") {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if strings.HasPrefix(r.URL.Path, "/account/static/") {
			info(r).site = true // not audited, like the website's files and /admin/static/
			serveAsset(w, r, strings.TrimPrefix(r.URL.Path, "/account/static/"))
			return
		}
		h.Set("Cache-Control", "no-store")
		if !a.s.cfg.Accounts.Enabled {
			http.NotFound(w, r)
			return
		}
		if changes(r) && !a.originOK(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		if a.wa == nil || !a.onPublicHost(r) {
			a.render(w, r, "unavailable", map[string]any{"Title": "Accounts", "Reason": a.rpErr, "Public": a.s.cfg.PublicBase}, http.StatusOK)
			return
		}
		a.route(w, r)
	})
}

// originOK: a change must come from a page of this hub (changes.go); the API always needs the Origin.
func (a *accounts) originOK(r *http.Request) bool {
	hosts := []string{urlHost(a.s.cfg.PublicBase)}
	for _, e := range a.s.cfg.Accounts.ExtraOrigins {
		hosts = append(hosts, urlHost(e))
	}
	return sentFrom(r, strings.HasPrefix(r.URL.Path, "/account/api/"), hosts...)
}

// onPublicHost: passkeys are bound to publicBase's host; on the LAN listener (an IP) the page points there instead.
func (a *accounts) onPublicHost(r *http.Request) bool {
	pb, err := url.Parse(a.s.cfg.PublicBase)
	if err != nil {
		return false
	}
	if strings.EqualFold(r.Host, pb.Host) {
		return true
	}
	for _, e := range a.s.cfg.Accounts.ExtraOrigins {
		if eu, err := url.Parse(e); err == nil && strings.EqualFold(r.Host, eu.Host) {
			return true
		}
	}
	return false
}

func (a *accounts) render(w http.ResponseWriter, r *http.Request, page string, data map[string]any, status int) {
	t := a.pages[page]
	if t == nil {
		http.NotFound(w, r)
		return
	}
	data["Page"] = page
	data["Hub"] = a.s.cfg.Name
	data["Version"] = a.s.build.Version
	data["Brand"] = a.s.brand()
	data["Hosted"] = a.s.cfg.Hosted
	data["Credits"] = a.s.creditsMode() // the nav link
	data["Commit"] = shortCommit(a.s.build.Commit)
	data["SignupURL"] = a.s.cfg.Accounts.SignupURL
	data["FooterLinks"] = a.s.cfg.Accounts.FooterLinks
	if _, ok := data["Notice"]; !ok {
		if n, ok := accountNotices[r.URL.Query().Get("notice")]; ok { // fixed texts only: nothing from the URL is shown
			data["Notice"] = n
		}
	}
	if u, ok := data["User"].(store.User); ok && a.s.groupsEnabled() {
		if gs, err := a.s.st.GroupsOf(u.Owner); err == nil {
			n := 0
			for _, g := range gs {
				if g.Owner != u.Owner && g.MyStatus != store.MemberActive {
					n++
				}
			}
			data["Invites"] = n
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := t.ExecuteTemplate(w, "layout.html", data); err != nil {
		slog.Error("account render", "page", page, "err", err)
	}
}

// accountNotices are the one-line confirmations shown after an action redirects back (?notice=key).
var accountNotices = map[string]string{
	"key-revoked":    "Key revoked. Apps that used it can no longer sign in.",
	"device-removed": "Device removed.",
	"group-deleted":  "Group deleted.",
}

// brand is the product name the pages show (brandName, default "Kinherd").
func (s *Server) brand() string {
	if b := strings.TrimSpace(s.cfg.BrandName); b != "" {
		return b
	}
	return "Kinherd"
}

// shortCommit is the first 8 characters of a build's commit, or "" when the build has none.
func shortCommit(c string) string {
	if c == "unknown" {
		return ""
	}
	if len(c) > 8 {
		return c[:8]
	}
	return c
}

// current returns the signed-in session, its user and the raw token.
func (a *accounts) current(r *http.Request) (store.AccountSession, store.User, string, bool) {
	c, err := r.Cookie(accountCookie)
	if err != nil {
		return store.AccountSession{}, store.User{}, "", false
	}
	sess, u, ok := a.s.st.Session(c.Value, accountIdle)
	return sess, u, c.Value, ok
}

func (a *accounts) event(owner int64, event string, r *http.Request, detail string) {
	if err := a.s.st.LogAccountEvent(owner, "account", event, a.s.storedIP(info(r).ip), detail); err != nil {
		slog.Error("account event", "event", event, "err", err)
	}
}

// preCSRF returns (and sets when missing) the pre-sign-in CSRF token.
func (a *accounts) preCSRF(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(preCSRFCookie); err == nil && len(c.Value) == 64 {
		return c.Value
	}
	t := store.RandomToken(32)
	http.SetCookie(w, a.cookie(r, preCSRFCookie, t, 3600))
	return t
}

func tokenOK(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// csrfOK checks a change: the session's token when signed in, else the pre-sign-in double-submit cookie.
func (a *accounts) csrfOK(r *http.Request, sess *store.AccountSession) bool {
	got := sentToken(r)
	if sess != nil {
		return tokenOK(got, sess.CSRF)
	}
	c, err := r.Cookie(preCSRFCookie)
	return err == nil && tokenOK(got, c.Value)
}

// preSignIn are the POSTs that use the pre-sign-in token, also while signed in (a new session replaces the old one).
func preSignIn(path string) bool {
	return path == "/account/api/signin/begin" || path == "/account/api/signin/finish" || path == "/account/api/register/begin" ||
		path == "/account/api/register/finish" || path == "/account/recover" || path == "/account/api/enrol/begin" ||
		path == "/account/api/enrol/finish"
}

// eitherSignedIn: the export ceremony runs signed in (the security page) or signed out (a disabled account, the
// sign-in page).
func eitherSignedIn(path string) bool {
	return path == "/account/api/export/begin" || path == "/account/api/export/finish"
}

func (a *accounts) route(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	ip := ipBucket(info(r).ip)
	sess, u, token, signedIn := a.current(r)
	get, post := r.Method == http.MethodGet, r.Method == http.MethodPost
	if changes(r) {
		// a sealed body is not a form: its route reads it, up to the API's size (account_try.go)
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") && !(path == "/account/api/try/run" && sealing.IsContentType(ct)) {
			r.Body = http.MaxBytesReader(w, r.Body, maxCeremonyBody)
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
		}
		var sp *store.AccountSession
		if signedIn {
			sp = &sess
		}
		if preSignIn(path) {
			sp = nil
		}
		if !a.csrfOK(r, sp) && !(eitherSignedIn(path) && a.csrfOK(r, nil)) {
			var cur *store.AccountSession
			if signedIn {
				cur = &sess
			}
			a.csrfRefused(w, r, cur, u, path) // account_next.go
			return
		}
	}
	switch {
	case path == "/account" && get:
		if !signedIn {
			http.Redirect(w, r, "/account/signin", http.StatusSeeOther)
			return
		}
		a.home(w, r, sess, u, token)
	case path == "/account/signin" && get:
		next := safeNext(r.URL.Query().Get("next"))
		if signedIn {
			http.Redirect(w, r, firstNonEmpty(next, "/account"), http.StatusSeeOther)
			return
		}
		a.render(w, r, "signin", map[string]any{"Title": "Sign in", "CSRF": a.preCSRF(w, r),
			"Policy": a.policy(), "Next": next}, http.StatusOK)
	case path == "/account/register" && get:
		if signedIn { // a signed-in person has an account; the back button after sign-up lands here
			http.Redirect(w, r, "/account", http.StatusSeeOther)
			return
		}
		a.registerPage(w, r)
	case path == "/account/api/register/begin" && post:
		if a.limited(w, "acct-reg|"+ip, 5, time.Hour) {
			return
		}
		a.registerBegin(w, r)
	case path == "/account/api/register/finish" && post:
		a.registerFinish(w, r)
	case path == "/account/api/signin/begin" && post:
		if a.limited(w, "acct-signin|"+ip, 20, 10*time.Minute) {
			return
		}
		a.signinBegin(w, r)
	case path == "/account/api/signin/finish" && post:
		if a.limited(w, "acct-signin|"+ip, 20, 10*time.Minute) {
			return
		}
		a.signinFinish(w, r)
	case path == "/account/recover" && post:
		a.recover(w, r)
	case path == "/account/export" && get: // account_export.go
		a.exportDownload(w, r, signedIn, sess, u, token)
	case path == "/account/api/export/begin" && post:
		if a.limited(w, "acct-export|"+ip, 20, 10*time.Minute) {
			return
		}
		a.exportBegin(w, r)
	case path == "/account/api/export/finish" && post:
		if a.limited(w, "acct-export|"+ip, 20, 10*time.Minute) {
			return
		}
		a.exportFinish(w, r)
	case path == "/account/enrol" && get:
		a.enrolPage(w, r)
	case path == "/account/api/enrol/begin" && post:
		if a.limited(w, "acct-enrol|"+ip, 20, 10*time.Minute) {
			return
		}
		a.enrolBegin(w, r)
	case path == "/account/api/enrol/finish" && post:
		a.enrolFinish(w, r)
	case !signedIn:
		if strings.HasPrefix(path, "/account/api/") {
			signedOut(w, http.StatusUnauthorized)
			return
		}
		if post {
			a.problem(w, r, sess, u, "Sign in first", "You are signed out, so nothing was changed.", signinURL(formPage(path)), "Sign in", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, signinURL(safeNext(r.URL.RequestURI())), http.StatusSeeOther) // back here after signing in
	case path == "/account/signout" && post:
		_ = a.s.st.DeleteSession(token)
		http.SetCookie(w, a.cookie(r, accountCookie, "", -1))
		a.event(u.Owner, "sign-out", r, "")
		http.Redirect(w, r, "/account/signin", http.StatusSeeOther)
	case path == "/account/sessions/signout-others" && post:
		n, _ := a.s.st.DeleteSessions(u.ID, token)
		a.event(u.Owner, "sessions-revoked", r, strconv.Itoa(n)+" other session(s)")
		http.Redirect(w, r, "/account/security", http.StatusSeeOther)
	case path == "/account/security" && get:
		a.security(w, r, sess, u, token)
	case post && sensitive(path) && !fresh(sess):
		// a stolen session cookie must not be enough to take the account over: these need a recent proof
		if strings.HasPrefix(path, "/account/api/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "confirm it is you with your passkey first", "reauth": true})
			return
		}
		a.securityWith(w, r, sess, u, token, "Confirm it is you with your passkey first, then try again.")
	case path == "/account/api/reauth/begin" && post:
		if a.limited(w, "acct-reauth|"+strconv.FormatInt(u.ID, 10), 20, time.Hour) {
			return
		}
		a.reauthBegin(w, r, u)
	case path == "/account/api/reauth/finish" && post:
		a.reauthFinish(w, r, u, token)
	case path == "/account/recovery/regenerate" && post:
		codes, err := a.s.st.RegenerateRecoveryCodes(u.ID)
		if err != nil {
			http.Error(w, "could not create recovery codes", http.StatusInternalServerError)
			return
		}
		a.event(u.Owner, "recovery-codes-regenerated", r, "")
		a.render(w, r, "codes", map[string]any{"Title": "Recovery codes", "CSRF": sess.CSRF, "User": u, "Codes": codes}, http.StatusOK)
	case strings.HasPrefix(path, "/account/passkeys/") && strings.HasSuffix(path, "/remove") && post:
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/account/passkeys/"), "/remove"), 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if err := a.s.st.RemovePasskey(u.ID, id); err != nil {
			a.securityWith(w, r, sess, u, token, err.Error())
			return
		}
		a.event(u.Owner, "passkey-removed", r, strconv.FormatInt(id, 10))
		http.Redirect(w, r, "/account/security", http.StatusSeeOther)
	case path == "/account/api/passkeys/begin" && post:
		if a.limited(w, "acct-addkey|"+strconv.FormatInt(u.ID, 10), 10, time.Hour) {
			return
		}
		a.addKeyBegin(w, r, u)
	case path == "/account/api/passkeys/finish" && post:
		a.addKeyFinish(w, r, u, token)
	case strings.HasPrefix(path, "/account/api/") && isProvisionPath(strings.TrimPrefix(path, "/account/api")): // provision.go
		a.provisionAPI(w, r, path, sess, u)
	case path == "/account/try" && get: // account_try.go
		a.tryPage(w, r, sess, u)
	case path == "/account/api/try/keys" && get:
		a.tryKeys(w, r, u)
	case path == "/account/api/try/run" && post:
		a.tryRun(w, r, u)
	default:
		a.ownerRoute(w, r, path, sess, u, token)
	}
}

// reauthWindow: how long a sign-in or passkey confirmation counts as fresh for account-changing actions.
const reauthWindow = 10 * time.Minute

// sensitive are the actions that change how the account is signed in to.
func sensitive(path string) bool {
	return path == "/account/recovery/regenerate" || path == "/account/api/passkeys/begin" ||
		(strings.HasPrefix(path, "/account/passkeys/") && strings.HasSuffix(path, "/remove"))
}

func fresh(sess store.AccountSession) bool { return time.Since(sess.ReauthAt) < reauthWindow }

func (a *accounts) reauthBegin(w http.ResponseWriter, r *http.Request, u store.User) {
	wu, err := a.loadUser(u)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not load the account")
		return
	}
	opts, data, err := a.wa.BeginLogin(wu, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not start the confirmation")
		return
	}
	a.newCeremony(w, r, &ceremony{kind: "reauth", data: *data, uid: u.ID})
	jsonOK(w, opts)
}

func (a *accounts) reauthFinish(w http.ResponseWriter, r *http.Request, u store.User, token string) {
	cer := a.takeCeremony(w, r, "reauth")
	if cer == nil || cer.uid != u.ID {
		jsonError(w, http.StatusBadRequest, "the confirmation expired; try again")
		return
	}
	wu, err := a.loadUser(u)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not load the account")
		return
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(io.LimitReader(r.Body, maxCeremonyBody))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "the passkey response could not be read")
		return
	}
	cred, err := a.wa.ValidateLogin(wu, cer.data, parsed)
	if err != nil {
		a.event(u.Owner, "reauth-failed", r, protocolDetail(err))
		jsonError(w, http.StatusUnauthorized, "this passkey could not confirm it is you")
		return
	}
	if cred.Authenticator.CloneWarning {
		a.refuseCopied(w, r, u, "reauth-failed")
		return
	}
	raw, _ := json.Marshal(cred)
	_ = a.s.st.PasskeyUsed(u.ID, cred.ID, raw)
	_ = a.s.st.MarkReauth(token)
	a.event(u.Owner, "reauth", r, "passkey")
	jsonOK(w, map[string]string{"redirect": "/account/security"})
}

func (a *accounts) policy() string { return a.s.st.RegistrationPolicy(a.s.cfg.Accounts.Registration) }

func (a *accounts) registerPage(w http.ResponseWriter, r *http.Request) {
	invite := r.URL.Query().Get("invite")
	data := map[string]any{"Title": "Create an account", "CSRF": a.preCSRF(w, r), "Invite": invite}
	switch a.policy() {
	case store.RegistrationClosed:
		data["Closed"] = true
	case store.RegistrationInvite:
		if invite == "" {
			data["NeedInvite"] = true
		} else {
			if a.limitedPage(w, r, store.AccountSession{}, store.User{}, "acct-invite|"+ipBucket(info(r).ip), 20, 10*time.Minute) {
				return
			}
			if pinned, ok := a.s.st.InviteHandle(invite); !ok {
				data["BadInvite"] = true
			} else if pinned != "" {
				data["PinnedHandle"] = pinned
			}
		}
	}
	a.render(w, r, "register", data, http.StatusOK)
}

func (a *accounts) newCeremony(w http.ResponseWriter, r *http.Request, c *ceremony) {
	id := store.RandomToken(32)
	c.exp = time.Now().Add(ceremonyTTL)
	a.mu.Lock()
	for k, v := range a.ceremonies {
		if time.Now().After(v.exp) {
			delete(a.ceremonies, k)
		}
	}
	if len(a.ceremonies) > 10000 { // bounded memory under abuse; the rate limits make this rare
		for k := range a.ceremonies {
			delete(a.ceremonies, k)
			break
		}
	}
	a.ceremonies[id] = c
	a.mu.Unlock()
	http.SetCookie(w, a.cookie(r, ceremonyCookie, id, int(ceremonyTTL.Seconds())))
}

// takeCeremony returns the request's ceremony of kind and forgets it (each works once).
func (a *accounts) takeCeremony(w http.ResponseWriter, r *http.Request, kind string) *ceremony {
	c, err := r.Cookie(ceremonyCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(w, a.cookie(r, ceremonyCookie, "", -1))
	a.mu.Lock()
	defer a.mu.Unlock()
	cer := a.ceremonies[c.Value]
	delete(a.ceremonies, c.Value)
	if cer == nil || cer.kind != kind || time.Now().After(cer.exp) {
		return nil
	}
	return cer
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, maxCeremonyBody)).Decode(v)
}

var regSelection = protocol.AuthenticatorSelection{ResidentKey: protocol.ResidentKeyRequirementRequired,
	UserVerification: protocol.VerificationRequired}

func (a *accounts) registerBegin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Handle, DisplayName, Invite string }
	if err := readJSON(r, &in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	var pinned string
	switch a.policy() {
	case store.RegistrationClosed:
		jsonError(w, http.StatusForbidden, "this hub does not accept new accounts")
		return
	case store.RegistrationInvite:
		var ok bool
		if pinned, ok = a.s.st.InviteHandle(in.Invite); !ok {
			jsonError(w, http.StatusForbidden, store.ErrInviteInvalid.Error())
			return
		}
	default:
		in.Invite = "" // open: an invite is not needed and not consumed
	}
	h, err := store.NormalizeHandle(in.Handle)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if pinned != "" && h != pinned { // the store checks again when the account is created
		jsonError(w, http.StatusForbidden, store.ErrInviteHandle.Error())
		return
	}
	if !a.s.st.HandleAvailable(h) {
		jsonError(w, http.StatusConflict, store.ErrHandleTaken.Error())
		return
	}
	display := strings.TrimSpace(in.DisplayName)
	if len(display) > 64 {
		display = display[:64]
	}
	wid := make([]byte, 32)
	if _, err := rand.Read(wid); err != nil {
		jsonError(w, http.StatusInternalServerError, "no randomness")
		return
	}
	user := &waUser{u: store.User{Handle: h, DisplayName: display, WebAuthnID: wid}}
	opts, data, err := a.wa.BeginRegistration(user, webauthn.WithAuthenticatorSelection(regSelection),
		webauthn.WithConveyancePreference(protocol.PreferNoAttestation))
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not start the passkey registration")
		return
	}
	a.newCeremony(w, r, &ceremony{kind: "register", data: *data, handle: h, display: display, invite: in.Invite, wid: wid})
	jsonOK(w, opts)
}

func credentialName(r *http.Request) string {
	n := strings.TrimSpace(r.URL.Query().Get("name"))
	if n == "" {
		n = deviceFromUA(r.UserAgent())
	}
	return n
}

// deviceFromUA names a passkey after the browser's platform, so the list is readable without asking.
func deviceFromUA(ua string) string {
	for _, p := range []struct{ k, v string }{{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"},
		{"Macintosh", "Mac"}, {"Windows", "Windows"}, {"CrOS", "Chromebook"}, {"Linux", "Linux"}} {
		if strings.Contains(ua, p.k) {
			return p.v
		}
	}
	return "Passkey"
}

func (a *accounts) registerFinish(w http.ResponseWriter, r *http.Request) {
	cer := a.takeCeremony(w, r, "register")
	if cer == nil {
		jsonError(w, http.StatusBadRequest, "the registration expired; start again")
		return
	}
	switch a.policy() { // the operator may have changed it during the ceremony
	case store.RegistrationClosed:
		jsonError(w, http.StatusForbidden, "this hub does not accept new accounts")
		return
	case store.RegistrationInvite:
		if cer.invite == "" {
			jsonError(w, http.StatusForbidden, store.ErrInviteInvalid.Error())
			return
		}
	}
	user := &waUser{u: store.User{Handle: cer.handle, DisplayName: cer.display, WebAuthnID: cer.wid}}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxCeremonyBody))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	parsed, err := protocol.ParseCredentialCreationResponseBody(bytes.NewReader(body))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "the passkey response could not be read")
		return
	}
	cred, err := a.wa.CreateCredential(user, cer.data, parsed)
	if err != nil {
		a.event(0, "register-failed", r, cer.handle+": "+protocolDetail(err))
		jsonError(w, http.StatusBadRequest, "the passkey could not be verified")
		return
	}
	raw, _ := json.Marshal(cred)
	d := a.s.cfg.Accounts.Defaults
	u, codes, err := a.s.st.CreateAccount(store.NewAccount{Handle: cer.handle, DisplayName: cer.display, WebAuthnID: cer.wid,
		Passkey:    store.Passkey{CredentialID: cred.ID, Data: raw, Name: credentialName(r)},
		InviteCode: cer.invite, MaxAccounts: a.s.st.MaxAccounts(a.s.cfg.Accounts.MaxAccounts),
		Limits: store.Limits{MaxKeys: d.MaxKeys, MaxNodes: d.MaxNodes, RatePerMin: d.RatePerMin, DailyQuota: d.DailyQuota}})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrHandleTaken) {
			status = http.StatusConflict
		} else if errors.Is(err, store.ErrInviteInvalid) || errors.Is(err, store.ErrInviteHandle) || errors.Is(err, store.ErrTooManyAccounts) {
			status = http.StatusForbidden
		}
		jsonError(w, status, err.Error())
		return
	}
	detail := "policy " + a.policy()
	if cer.invite != "" {
		detail += ", with an invite"
	}
	a.event(u.Owner, "registered", r, detail)
	a.s.emit("", EventAccountCreated, u.Owner, accountData{Account: u.ID, Invite: u.InviteID})
	a.s.welcomeGrant(u.Owner) // credits_ledger.go
	tok := a.startSession(w, r, u)
	a.mu.Lock()
	for k, f := range a.flash {
		if time.Now().After(f.exp) {
			delete(a.flash, k)
		}
	}
	a.flash[store.TokenHash(tok)] = flashCodes{codes, time.Now().Add(10 * time.Minute)}
	a.mu.Unlock()
	jsonOK(w, map[string]string{"redirect": "/account/welcome"})
}

func protocolDetail(err error) string {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe.Type + ": " + pe.DevInfo
	}
	return err.Error()
}

// refuseCopied answers a passkey whose sign counter did not go up, which happens when a copy of it was used: one log
// line, and event in the account's activity.
func (a *accounts) refuseCopied(w http.ResponseWriter, r *http.Request, u store.User, event string) {
	slog.Warn("passkey refused: its sign counter went backwards, it may have been copied", "account", u.ID, "event", event,
		"ip", a.s.storedIP(info(r).ip), "requestId", info(r).id)
	a.event(u.Owner, event, r, "sign counter went backwards (possible cloned authenticator)")
	jsonError(w, http.StatusUnauthorized, "this passkey reported an old sign counter; use another passkey or sign in with a recovery code")
}

// startSession signs u in on a fresh token (rotation: any old cookie is replaced).
func (a *accounts) startSession(w http.ResponseWriter, r *http.Request, u store.User) string {
	if c, err := r.Cookie(accountCookie); err == nil {
		_ = a.s.st.DeleteSession(c.Value)
	}
	tok, _, err := a.s.st.CreateSession(u.ID, a.s.storedIP(info(r).ip), r.UserAgent(), accountAbsolute)
	if err != nil {
		slog.Error("account session", "err", err)
		return ""
	}
	http.SetCookie(w, a.cookie(r, accountCookie, tok, int(accountAbsolute.Seconds())))
	http.SetCookie(w, a.cookie(r, preCSRFCookie, "", -1))
	return tok
}

func (a *accounts) signinBegin(w http.ResponseWriter, r *http.Request) {
	opts, data, err := a.wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not start the sign-in")
		return
	}
	a.newCeremony(w, r, &ceremony{kind: "signin", data: *data})
	jsonOK(w, opts)
}

func (a *accounts) signinFinish(w http.ResponseWriter, r *http.Request) {
	cer := a.takeCeremony(w, r, "signin")
	if cer == nil {
		jsonError(w, http.StatusBadRequest, "the sign-in expired; try again")
		return
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(io.LimitReader(r.Body, maxCeremonyBody))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "the passkey response could not be read")
		return
	}
	var found *waUser
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		u, err := a.s.st.UserByWebAuthnID(userHandle)
		if err != nil || u.Status != store.UserActive {
			return nil, errors.New("unknown or disabled account")
		}
		found, err = a.loadUser(u)
		return found, err
	}
	cred, err := a.wa.ValidateDiscoverableLogin(handler, cer.data, parsed)
	if err != nil || found == nil {
		a.event(0, "sign-in-failed", r, protocolDetail(err))
		jsonError(w, http.StatusUnauthorized, "this passkey is not registered on this hub, or the account is disabled")
		return
	}
	if cred.Authenticator.CloneWarning {
		a.refuseCopied(w, r, found.u, "sign-in-refused")
		return
	}
	raw, _ := json.Marshal(cred)
	_ = a.s.st.PasskeyUsed(found.u.ID, cred.ID, raw)
	a.startSession(w, r, found.u)
	a.event(found.u.Owner, "sign-in", r, "passkey")
	jsonOK(w, map[string]string{"redirect": firstNonEmpty(safeNext(r.URL.Query().Get("next")), "/account")})
}

func (a *accounts) recover(w http.ResponseWriter, r *http.Request) {
	ip := ipBucket(info(r).ip)
	handle := r.PostFormValue("handle")
	next := safeNext(r.PostFormValue("next"))
	data := map[string]any{"Title": "Sign in", "CSRF": a.preCSRF(w, r), "Policy": a.policy(), "Next": next}
	if ok, _ := a.lim.allow("acct-recover|"+ip, 5, 15*time.Minute); !ok {
		data["RecoverError"] = "Too many attempts; wait 15 minutes."
		a.render(w, r, "signin", data, http.StatusTooManyRequests)
		return
	}
	if h, err := store.NormalizeHandle(handle); err == nil {
		// per handle and address, so wrong codes from others do not lock the owner out: a limit shared by all
		// addresses would be used up by whoever holds enough of them (a code has 80 bits, and each address is held to
		// 5 attempts per 15 minutes above)
		if okIP, _ := a.lim.allow("acct-recover-day|"+h+"|"+ip, 10, 24*time.Hour); !okIP {
			data["RecoverError"] = "Too many attempts for this account today; ask the hub operator."
			a.render(w, r, "signin", data, http.StatusTooManyRequests)
			return
		}
	}
	u, err := a.s.st.UseRecoveryCode(handle, r.PostFormValue("code"))
	if err != nil {
		a.event(0, "recovery-failed", r, strings.ToLower(strings.TrimSpace(handle)))
		data["RecoverError"] = "That name and recovery code do not match an active account."
		a.render(w, r, "signin", data, http.StatusUnauthorized)
		return
	}
	a.startSession(w, r, u)
	left, _ := a.s.st.RecoveryCodesLeft(u.ID)
	a.event(u.Owner, "sign-in", r, "recovery code ("+strconv.Itoa(left)+" left)")
	http.Redirect(w, r, withNext("/account/security?recovered=1", next), http.StatusSeeOther) // add a passkey first, then continue
}

func (a *accounts) addKeyBegin(w http.ResponseWriter, r *http.Request, u store.User) {
	wu, err := a.loadUser(u)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not load the account")
		return
	}
	opts, data, err := a.wa.BeginRegistration(wu, webauthn.WithAuthenticatorSelection(regSelection),
		webauthn.WithConveyancePreference(protocol.PreferNoAttestation),
		webauthn.WithExclusions(webauthn.Credentials(wu.creds).CredentialDescriptors()))
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not start the passkey registration")
		return
	}
	a.newCeremony(w, r, &ceremony{kind: "addkey", data: *data, uid: u.ID})
	jsonOK(w, opts)
}

func (a *accounts) addKeyFinish(w http.ResponseWriter, r *http.Request, u store.User, token string) {
	cer := a.takeCeremony(w, r, "addkey")
	if cer == nil || cer.uid != u.ID {
		jsonError(w, http.StatusBadRequest, "the registration expired; start again")
		return
	}
	wu, err := a.loadUser(u)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not load the account")
		return
	}
	parsed, err := protocol.ParseCredentialCreationResponseBody(io.LimitReader(r.Body, maxCeremonyBody))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "the passkey response could not be read")
		return
	}
	cred, err := a.wa.CreateCredential(wu, cer.data, parsed)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "the passkey could not be verified")
		return
	}
	raw, _ := json.Marshal(cred)
	if err := a.s.st.AddPasskey(u.ID, store.Passkey{CredentialID: cred.ID, Data: raw, Name: credentialName(r)}); err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	a.event(u.Owner, "passkey-added", r, credentialName(r))
	// a privilege change: rotate the session token
	_ = a.s.st.DeleteSession(token)
	a.startSession(w, r, u)
	jsonOK(w, map[string]string{"redirect": "/account/security"})
}

func (a *accounts) security(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, token string) {
	a.securityWith(w, r, sess, u, token, "")
}

func (a *accounts) securityWith(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, token, problem string) {
	pks, err1 := a.s.st.Passkeys(u.ID)
	sessions, err2 := a.s.st.Sessions(u.ID, accountIdle)
	left, err3 := a.s.st.RecoveryCodesLeft(u.ID)
	events, err4 := a.s.st.AccountEvents(u.Owner, 30)
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		a.unreadable(w, r, sess, u, err)
		return
	}
	type sessRow struct {
		store.AccountSession
		Current bool
	}
	rows := make([]sessRow, 0, len(sessions))
	for _, s := range sessions {
		rows = append(rows, sessRow{s, s.Hash == store.TokenHash(token)})
	}
	data := map[string]any{"Title": "Security", "CSRF": sess.CSRF, "User": u, "Passkeys": pks, "Sessions": rows,
		"CodesLeft": left, "Events": events, "Problem": problem, "Recovered": r.URL.Query().Get("recovered") == "1", "Fresh": fresh(sess),
		"Next": safeNext(r.URL.Query().Get("next"))}
	status := http.StatusOK
	if problem != "" {
		status = http.StatusBadRequest
	}
	a.render(w, r, "security", data, status)
}

// welcome shows the new account's recovery codes once.
func (a *accounts) welcome(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, token string) {
	a.mu.Lock()
	f := a.flash[store.TokenHash(token)]
	delete(a.flash, store.TokenHash(token))
	a.mu.Unlock()
	codes := f.codes
	if codes == nil || time.Now().After(f.exp) {
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	a.render(w, r, "codes", map[string]any{"Title": "Welcome", "CSRF": sess.CSRF, "User": u, "Codes": codes, "New": true}, http.StatusOK)
}
