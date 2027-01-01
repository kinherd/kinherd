// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// A software passkey authenticator and a browser with its own cookie jar (the test server is http, the cookies are
// Secure, so the standard jar would drop them), talking to the hub as https://hub.test.

const testOrigin = "https://hub.test"

var b64u = base64.RawURLEncoding

type authenticator struct {
	key     *ecdsa.PrivateKey
	credID  []byte
	userID  []byte
	counter uint32
	uv      bool
}

func newAuthenticator() *authenticator {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &authenticator{key: k, credID: id, uv: true}
}

func (a *authenticator) flags(attested bool) byte {
	f := byte(0x01) // UP
	if a.uv {
		f |= 0x04
	}
	if attested {
		f |= 0x40
	}
	return f
}

func rpHash() []byte { h := sha256.Sum256([]byte("hub.test")); return h[:] }

func clientData(typ, challenge, origin string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return b
}

// create answers navigator.credentials.create for the options the hub sent.
func (a *authenticator) create(t *testing.T, opts map[string]any, origin string) map[string]any {
	t.Helper()
	pk := opts["publicKey"].(map[string]any)
	user := pk["user"].(map[string]any)
	a.userID, _ = b64u.DecodeString(user["id"].(string))
	cose, _ := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: a.key.PublicKey.X.FillBytes(make([]byte, 32)), -3: a.key.PublicKey.Y.FillBytes(make([]byte, 32))})
	var ad bytes.Buffer
	ad.Write(rpHash())
	ad.WriteByte(a.flags(true))
	_ = binary.Write(&ad, binary.BigEndian, a.counter)
	ad.Write(make([]byte, 16)) // AAGUID
	_ = binary.Write(&ad, binary.BigEndian, uint16(len(a.credID)))
	ad.Write(a.credID)
	ad.Write(cose)
	att, _ := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": ad.Bytes()})
	cd := clientData("webauthn.create", pk["challenge"].(string), origin)
	return map[string]any{"id": b64u.EncodeToString(a.credID), "rawId": b64u.EncodeToString(a.credID), "type": "public-key",
		"response":               map[string]any{"attestationObject": b64u.EncodeToString(att), "clientDataJSON": b64u.EncodeToString(cd)},
		"clientExtensionResults": map[string]any{}}
}

// get answers navigator.credentials.get.
func (a *authenticator) get(t *testing.T, opts map[string]any, origin string) map[string]any {
	t.Helper()
	pk := opts["publicKey"].(map[string]any)
	a.counter++
	var ad bytes.Buffer
	ad.Write(rpHash())
	ad.WriteByte(a.flags(false))
	_ = binary.Write(&ad, binary.BigEndian, a.counter)
	cd := clientData("webauthn.get", pk["challenge"].(string), origin)
	h := sha256.Sum256(cd)
	digest := sha256.Sum256(append(ad.Bytes(), h[:]...))
	sig, _ := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	return map[string]any{"id": b64u.EncodeToString(a.credID), "rawId": b64u.EncodeToString(a.credID), "type": "public-key",
		"response": map[string]any{"authenticatorData": b64u.EncodeToString(ad.Bytes()), "clientDataJSON": b64u.EncodeToString(cd),
			"signature": b64u.EncodeToString(sig), "userHandle": b64u.EncodeToString(a.userID)},
		"clientExtensionResults": map[string]any{}}
}

type acctBrowser struct {
	t       *testing.T
	base    string
	cookies map[string]string
	origin  string
}

func (e *env) acctBrowser() *acctBrowser {
	return &acctBrowser{t: e.t, base: e.ts.URL, cookies: map[string]string{}, origin: testOrigin}
}

func (b *acctBrowser) do(method, path, ctype string, body io.Reader, hdr map[string]string) (*http.Response, string) {
	b.t.Helper()
	req, _ := http.NewRequest(method, b.base+path, body)
	req.Host = "hub.test"
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if method == http.MethodPost && b.origin != "" {
		req.Header.Set("Origin", b.origin)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	var parts []string
	for k, v := range b.cookies {
		parts = append(parts, k+"="+v)
	}
	if len(parts) > 0 {
		req.Header.Set("Cookie", strings.Join(parts, "; "))
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	for _, ck := range res.Cookies() {
		if ck.MaxAge < 0 || ck.Value == "" {
			delete(b.cookies, ck.Name)
		} else {
			b.cookies[ck.Name] = ck.Value
		}
	}
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

func (b *acctBrowser) get(path string) (*http.Response, string) {
	return b.do(http.MethodGet, path, "", nil, nil)
}

var csrfRE = regexp.MustCompile(`data-csrf="([0-9a-f]{64})"`)

// csrf loads a page and returns its CSRF token.
func (b *acctBrowser) csrf(path string) string {
	b.t.Helper()
	_, body := b.get(path)
	m := csrfRE.FindStringSubmatch(body)
	if m == nil {
		b.t.Fatalf("no csrf token on %s: %s", path, body)
	}
	return m[1]
}

func (b *acctBrowser) api(path, csrf string, in any) (int, map[string]any) {
	b.t.Helper()
	raw, _ := json.Marshal(in)
	res, body := b.do(http.MethodPost, path, "application/json", bytes.NewReader(raw), map[string]string{"X-CSRF-Token": csrf})
	out := map[string]any{}
	_ = json.Unmarshal([]byte(body), &out)
	return res.StatusCode, out
}

func (b *acctBrowser) form(path, csrf string, v url.Values) (*http.Response, string) {
	b.t.Helper()
	v.Set("csrf", csrf)
	res, body := b.do(http.MethodPost, path, "application/x-www-form-urlencoded", strings.NewReader(v.Encode()), nil)
	if path == "/account/keys" && res.StatusCode == http.StatusSeeOther { // a created key's secret is shown once on the overview
		return b.get("/account")
	}
	return res, body
}

func accountEnv(t *testing.T, mut func(*config.Config)) *env {
	return newEnv(t, func(c *config.Config) {
		c.PublicBase = testOrigin
		if mut != nil {
			mut(c)
		}
	})
}

// register runs the whole registration and returns the recovery codes shown on the welcome page.
func (b *acctBrowser) register(a *authenticator, handle, invite string) []string {
	b.t.Helper()
	tok := b.csrf("/account/register?invite=" + invite)
	st, opts := b.api("/account/api/register/begin", tok, map[string]string{"handle": handle, "invite": invite})
	if st != 200 {
		b.t.Fatalf("register begin: %d %v", st, opts)
	}
	sel := opts["publicKey"].(map[string]any)["authenticatorSelection"].(map[string]any)
	if sel["residentKey"] != "required" || sel["userVerification"] != "required" {
		b.t.Fatalf("selection %v", sel)
	}
	st, done := b.api("/account/api/register/finish", tok, a.create(b.t, opts, b.origin))
	if st != 200 || done["redirect"] != "/account/welcome" {
		b.t.Fatalf("register finish: %d %v", st, done)
	}
	_, body := b.get("/account/welcome")
	codes := regexp.MustCompile(`[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}`).FindAllString(body, -1)
	if len(codes) != store.RecoveryCodes {
		b.t.Fatalf("welcome page codes %d: %s", len(codes), body)
	}
	if _, again := b.get("/account/welcome"); strings.Contains(again, codes[0]) {
		b.t.Fatal("recovery codes shown twice")
	}
	return codes
}

func (b *acctBrowser) signin(a *authenticator) (int, map[string]any) {
	b.t.Helper()
	tok := b.csrf("/account/signin")
	st, opts := b.api("/account/api/signin/begin", tok, nil)
	if st != 200 {
		b.t.Fatalf("signin begin: %d %v", st, opts)
	}
	return b.api("/account/api/signin/finish", tok, a.get(b.t, opts, b.origin))
}

func TestAccountRegisterWithInviteAndSignIn(t *testing.T) {
	e := accountEnv(t, nil)
	_, invite, _ := e.st.CreateInvite("alice", time.Hour, 1)
	b := e.acctBrowser()
	// no invite, bad invite: the form is not offered
	if _, body := b.get("/account/register"); !strings.Contains(body, "by invite") {
		t.Fatal("invite-only hub offered registration without an invite")
	}
	if _, body := b.get("/account/register?invite=" + strings.Repeat("a", 32)); !strings.Contains(body, "not valid") {
		t.Fatal("bad invite accepted")
	}
	tok := b.csrf("/account/register?invite=" + invite)
	if st, _ := b.api("/account/api/register/begin", tok, map[string]string{"handle": "alice"}); st != http.StatusForbidden {
		t.Fatalf("begin without invite: %d", st)
	}
	a := newAuthenticator()
	b.register(a, "Alice", invite)
	if _, body := b.get("/account"); !strings.Contains(body, "<span class=\"muted small\">alice</span>") {
		t.Fatalf("home: %s", body)
	}
	// the invite is used up
	b2 := e.acctBrowser()
	if _, body := b2.get("/account/register?invite=" + invite); !strings.Contains(body, "not valid") {
		t.Fatal("used invite still offered")
	}
	// a fresh acctBrowser signs in with the passkey
	st, out := b2.signin(a)
	if st != 200 || out["redirect"] != "/account" {
		t.Fatalf("signin: %d %v", st, out)
	}
	if _, body := b2.get("/account"); !strings.Contains(body, "alice") {
		t.Fatal("not signed in")
	}
	ev, _ := e.st.AccountEvents(0, 20)
	var kinds []string
	for _, x := range ev {
		kinds = append(kinds, x.Event)
	}
	if !strings.Contains(strings.Join(kinds, ","), "registered") || !strings.Contains(strings.Join(kinds, ","), "sign-in") {
		t.Fatalf("events %v", kinds)
	}
}

func TestAccountRegistrationPolicies(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b := e.acctBrowser()
	b.register(newAuthenticator(), "bob", "")
	// handle taken (and an existing owner's name)
	b2 := e.acctBrowser()
	tok := b2.csrf("/account/register")
	for _, h := range []string{"bob", "home"} {
		if st, _ := b2.api("/account/api/register/begin", tok, map[string]string{"handle": h}); st != http.StatusConflict {
			t.Fatalf("handle %s: %d", h, st)
		}
	}
	// the operator closes registration; it wins over the config
	if err := e.st.SetRegistrationPolicy(store.RegistrationClosed); err != nil {
		t.Fatal(err)
	}
	if st, _ := b2.api("/account/api/register/begin", tok, map[string]string{"handle": "carol"}); st != http.StatusForbidden {
		t.Fatalf("closed: %d", st)
	}
	if _, body := b2.get("/account/register"); !strings.Contains(body, "not accepting new accounts") {
		t.Fatal("closed hub offered registration")
	}
}

func TestAccountCeremonyChecks(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b := e.acctBrowser()
	a := newAuthenticator()
	b.register(a, "dana", "")
	// wrong origin in clientDataJSON
	other := e.acctBrowser()
	tok := other.csrf("/account/signin")
	_, opts := other.api("/account/api/signin/begin", tok, nil)
	if st, _ := other.api("/account/api/signin/finish", tok, a.get(t, opts, "https://evil.test")); st != http.StatusUnauthorized {
		t.Fatalf("wrong origin: %d", st)
	}
	// the ceremony worked once: replaying a valid answer fails
	_, opts = other.api("/account/api/signin/begin", tok, nil)
	answer := a.get(t, opts, testOrigin)
	if st, _ := other.api("/account/api/signin/finish", tok, answer); st != 200 {
		t.Fatalf("valid sign-in: %d", st)
	}
	if st, _ := other.api("/account/api/signin/finish", tok, answer); st == 200 {
		t.Fatal("replayed sign-in accepted")
	}
	// user verification is required
	nouv := e.acctBrowser()
	a.uv = false
	if st, _ := nouv.signin(a); st == 200 {
		t.Fatal("sign-in without user verification accepted")
	}
	a.uv = true
	// a sign counter that goes backwards is refused
	a.counter = 0
	if st, _ := e.acctBrowser().signin(a); st == 200 {
		t.Fatal("cloned authenticator accepted")
	}
	// an unknown passkey
	if st, _ := e.acctBrowser().signin(newAuthenticator()); st == 200 {
		t.Fatal("unknown passkey accepted")
	}
}

func TestAccountCSRFAndOrigin(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b := e.acctBrowser()
	b.register(newAuthenticator(), "erin", "")
	tok := b.csrf("/account/security")
	// form without the token
	if res, _ := b.form("/account/recovery/regenerate", "", url.Values{}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("no csrf: %d", res.StatusCode)
	}
	// cross-origin
	b.origin = "https://evil.test"
	if res, _ := b.form("/account/recovery/regenerate", tok, url.Values{}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin: %d", res.StatusCode)
	}
	// JSON ceremonies need an Origin
	b.origin = ""
	if st, _ := b.api("/account/api/passkeys/begin", tok, nil); st != http.StatusForbidden {
		t.Fatalf("no origin: %d", st)
	}
	b.origin = testOrigin
	if res, body := b.form("/account/recovery/regenerate", tok, url.Values{}); res.StatusCode != 200 || !strings.Contains(body, "New recovery codes") {
		t.Fatalf("regenerate: %d", res.StatusCode)
	}
	// not signed in
	anon := e.acctBrowser()
	if res, _ := anon.get("/account/security"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("anonymous security page: %d", res.StatusCode)
	}
	// session cookie flags
	res, _ := e.acctBrowser().get("/account/signin")
	for _, c := range res.Cookies() {
		if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/account" {
			t.Fatalf("cookie %s flags: %+v", c.Name, c)
		}
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe") {
		t.Fatalf("csp %q", csp)
	}
}

func TestAccountRecoveryCodeAndPasskeys(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b := e.acctBrowser()
	a := newAuthenticator()
	codes := b.register(a, "frank", "")
	lost := e.acctBrowser()
	tok := lost.csrf("/account/signin")
	if res, _ := lost.form("/account/recover", tok, url.Values{"handle": {"frank"}, "code": {"AAAA-BBBB-CCCC-DDDD"}}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad code: %d", res.StatusCode)
	}
	tok = lost.csrf("/account/signin")
	res, _ := lost.form("/account/recover", tok, url.Values{"handle": {"frank"}, "code": {codes[0]}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/account/security?recovered=1" {
		t.Fatalf("recover: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	_, body := lost.get("/account/security?recovered=1")
	if !strings.Contains(body, "Add a new passkey now") || !strings.Contains(body, "9 of 10 unused") {
		t.Fatalf("security page after recovery: %s", body)
	}
	// add a second passkey from the recovered session
	tok = lost.csrf("/account/security")
	phone := newAuthenticator()
	st, opts := lost.api("/account/api/passkeys/begin", tok, nil)
	if st != 200 {
		t.Fatalf("addkey begin: %d %v", st, opts)
	}
	if ex, _ := opts["publicKey"].(map[string]any)["excludeCredentials"].([]any); len(ex) != 1 {
		t.Fatalf("existing passkey not excluded: %v", opts)
	}
	if st, out := lost.api("/account/api/passkeys/finish", tok, phone.create(t, opts, testOrigin)); st != 200 {
		t.Fatalf("addkey finish: %d %v", st, out)
	}
	if st, _ := e.acctBrowser().signin(phone); st != 200 {
		t.Fatal("new passkey does not sign in")
	}
	// another account cannot remove frank's passkey
	other := e.acctBrowser()
	other.register(newAuthenticator(), "gina", "")
	pks, _ := e.st.Passkeys(1)
	otok := other.csrf("/account/security")
	other.form("/account/passkeys/"+itoa64(pks[0].ID)+"/remove", otok, url.Values{})
	if left, _ := e.st.Passkeys(1); len(left) != 2 {
		t.Fatal("another account removed a passkey")
	}
	// sign out others ends the first acctBrowser's session
	tok = lost.csrf("/account/security")
	lost.form("/account/sessions/signout-others", tok, url.Values{})
	if res, _ := b.get("/account"); res.StatusCode != http.StatusSeeOther {
		t.Fatal("signed-out acctBrowser still signed in")
	}
	if res, _ := lost.get("/account"); res.StatusCode != 200 {
		t.Fatal("current acctBrowser was signed out")
	}
}

// The security page lists the browsers that are signed in, not those whose session ended and waits for the clean-up; one
// that ends while the page is open changes nothing for "Sign out all other browsers".
func TestSecurityPageListsLiveSessions(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	phone := newAuthenticator()
	b := e.acctBrowser()
	b.register(phone, "frank", "")
	us, _ := e.st.Users()
	add := func(ua string) {
		t.Helper()
		if _, _, err := e.st.CreateSession(us[0].ID, "", ua, accountAbsolute); err != nil {
			t.Fatal(err)
		}
	}
	end := func(column string, ago time.Duration, ua string) {
		t.Helper()
		if _, err := e.st.DB().Exec(`UPDATE account_sessions SET `+column+`=? WHERE user_agent=?`, time.Now().Add(-ago).UnixMilli(), ua); err != nil {
			t.Fatal(err)
		}
	}
	for _, ua := range []string{"idle", "almost idle", "expired"} {
		add(ua)
	}
	end("last_seen", accountIdle+time.Minute, "idle")
	end("last_seen", accountIdle-time.Minute, "almost idle")
	end("expires_at", time.Minute, "expired")
	listed := func() int {
		t.Helper()
		res, page := b.get("/account/security")
		if res.StatusCode != 200 || !strings.Contains(page, "this one") {
			t.Fatalf("security page: %d", res.StatusCode)
		}
		return strings.Count(page, "Last seen ")
	}
	if n := listed(); n != 2 {
		t.Errorf("%d browsers listed, want 2", n)
	}
	tok := b.csrf("/account/security")
	end("last_seen", accountIdle+time.Minute, "almost idle")
	if res, _ := b.form("/account/sessions/signout-others", tok, url.Values{}); res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/account/security" {
		t.Errorf("sign out the others: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if n := listed(); n != 1 {
		t.Errorf("%d browsers listed afterwards, want 1", n)
	}
}

func TestAccountRecoveryRateLimit(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b := e.acctBrowser()
	for i := 0; i < 5; i++ {
		tok := b.csrf("/account/signin")
		b.form("/account/recover", tok, url.Values{"handle": {"nobody"}, "code": {"AAAA-BBBB-CCCC-DDDD"}})
	}
	tok := b.csrf("/account/signin")
	if res, _ := b.form("/account/recover", tok, url.Values{"handle": {"nobody"}, "code": {"AAAA-BBBB-CCCC-DDDD"}}); res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("6th attempt: %d", res.StatusCode)
	}
}

func TestAccountsUnavailableWithoutDomain(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.PublicBase = "https://192.168.1.10" })
	res, body := e.acctBrowser().get("/account/signin")
	if res.StatusCode != 200 || !strings.Contains(body, "has not turned on accounts") || strings.Contains(body, "publicBase") {
		t.Fatalf("ip publicBase: %d %s", res.StatusCode, body)
	}
	off := newEnv(t, func(c *config.Config) { c.PublicBase = testOrigin; c.Accounts.Enabled = false })
	if res, _ := off.acctBrowser().get("/account/signin"); res.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled accounts: %d", res.StatusCode)
	}
}

// ownerNode connects a fake node whose key belongs to owner and waits until it is online; cancel disconnects it.
func (e *env) ownerNode(owner int64, name string, models []string) (cancel context.CancelFunc) {
	e.t.Helper()
	_, tok, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: name, Kind: store.KindNode, Owner: owner})
	if err != nil {
		e.t.Fatal(err)
	}
	o := fakenode.Options{HubURL: e.ts.URL, Token: tok, Name: name}
	for _, m := range models {
		o.Models = append(o.Models, protocol.Model{ID: m, Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"})
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	go func() { _ = fakenode.Run(ctx, o) }()
	for i := 0; i < 300; i++ {
		for _, n := range e.srv.Nodes().Snapshot() {
			if n.Name == name && n.Online {
				return cancel
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("node %s never connected", name)
	return cancel
}

// The overview's "last seen" of an account device is set once it connects and kept after it disconnects (it is
// stored on the node key, not only in the live registry).
func TestAccountDeviceLastSeenSurvivesDisconnect(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	users, _ := e.st.Users()
	u := users[0]
	lastSeen := func() time.Time {
		data := map[string]any{}
		e.srv.acct.overview(data, u)
		for _, n := range data["Nodes"].([]acctNode) {
			if n.Name == "pi" {
				return n.LastSeen
			}
		}
		t.Fatalf("pi not listed: %+v", data["Nodes"])
		return time.Time{}
	}
	before := time.Now().Add(-time.Second)
	disconnect := e.ownerNode(u.Owner, "alice.pi", []string{"alice-model"})
	if ls := lastSeen(); ls.Before(before) {
		t.Fatalf("connected: last seen %v", ls)
	}
	disconnect()
	waitFor(t, "alice.pi gone", func() bool {
		for _, n := range e.srv.Nodes().Snapshot() {
			if n.Name == "alice.pi" {
				return false
			}
		}
		return true
	})
	if ls := lastSeen(); ls.Before(before) {
		t.Fatalf("disconnected: last seen %v", ls)
	}
	if _, body := alice.get("/account"); strings.Contains(body, ">never<") {
		t.Fatalf("overview says never: %s", body)
	}
}

var secretRE = regexp.MustCompile(`sk-aigw-[A-Za-z0-9_-]{20,}`)

func TestAccountKeysAndDevices(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.MaxKeys = 2
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	users, _ := e.st.Users()
	aliceOwner := users[0].Owner
	// alice's device serves "alice-model"; the operator's node serves "home-model"
	e.ownerNode(aliceOwner, "alice.tv", []string{"alice-model"})
	e.ownerNode(store.HomeOwner, "home-tv", []string{"home-model"})

	tok := alice.csrf("/account")
	res, body := alice.form("/account/keys", tok, url.Values{"name": {"laptop"}})
	secret := secretRE.FindString(body)
	if res.StatusCode != 200 || secret == "" || !strings.Contains(body, "New key: laptop") {
		t.Fatalf("create key: %d %s", res.StatusCode, body)
	}
	if _, again := alice.get("/account"); strings.Contains(again, secret) {
		t.Fatal("key secret shown twice")
	}
	k, _ := e.st.OwnerKeys(aliceOwner, false)
	var client store.Key
	for _, x := range k {
		if x.Kind == store.KindClient {
			client = x
		}
	}
	if client.Name != "alice.laptop" || client.Reach != store.ReachOwn || client.RatePerMin != 0 || client.DailyQuota != 0 {
		t.Fatalf("key %+v", client)
	}
	// the key reaches alice's device and never the operator's
	if r := e.do("POST", "/v1/models/alice-model/run", secret, jpegBytes(t)); r.status != 200 {
		t.Fatalf("own node: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/models/home-model/run", secret, jpegBytes(t)); r.status == 200 {
		t.Fatal("an account key reached the operator's node")
	}
	// the overview lists alice's device, not the operator's
	_, body = alice.get("/account")
	if !strings.Contains(body, `<div class="name">tv `) || strings.Contains(body, "home-tv") || !strings.Contains(body, "alice-model") {
		t.Fatalf("devices: %s", body)
	}
	// limit: 2 client keys
	alice.form("/account/keys", tok, url.Values{"name": {"phone"}})
	if res, body := alice.form("/account/keys", tok, url.Values{"name": {"third"}}); res.StatusCode != http.StatusBadRequest || !strings.Contains(body, "key limit") {
		t.Fatalf("third key: %d", res.StatusCode)
	}
	if res, _ := alice.form("/account/keys", tok, url.Values{"name": {"bad name!"}}); res.StatusCode != http.StatusBadRequest {
		t.Fatal("bad key name accepted")
	}
	// another account cannot revoke alice's key, nor see it
	bob := e.acctBrowser()
	bob.register(newAuthenticator(), "bob", "")
	btok := bob.csrf("/account")
	if res, _ := bob.form("/account/keys/"+itoa64(client.ID)+"/revoke", btok, url.Values{}); res.StatusCode != http.StatusNotFound {
		t.Fatalf("bob revoked alice's key: %d", res.StatusCode)
	}
	if _, body := bob.get("/account"); strings.Contains(body, `<div class="name">laptop `) || strings.Contains(body, "alice-model") || strings.Contains(body, `<div class="name">tv `) {
		t.Fatal("bob sees alice's keys or devices")
	}
	// alice revokes; the key stops working at once
	if res, _ := alice.form("/account/keys/"+itoa64(client.ID)+"/revoke", tok, url.Values{}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke: %d", res.StatusCode)
	}
	if r := e.do("POST", "/v1/models/alice-model/run", secret, jpegBytes(t)); r.status != http.StatusUnauthorized {
		t.Fatalf("revoked key: %d", r.status)
	}
	// account keys cannot be created for the marketplace or by forging an owner
	if _, _, err := e.st.CreateOwnerKey("p", store.NewKey{Name: "x", Owner: store.HomeOwner}, 10); err == nil {
		t.Fatal("an account key was created for the operator")
	}
}

func TestAccountApprovesItsOwnDevice(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.MaxNodes = 1
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	start := func() deviceStart {
		r := e.do("POST", "/v1/nodes/pair/device", "", []byte(`{"name":"Attic Pi","device":{"manufacturer":"Raspberry Pi","model":"5","soc":"BCM2712"}}`))
		var d deviceStart
		_ = json.Unmarshal(r.body, &d)
		if r.status != 200 || d.VerificationUrl != testOrigin+"/account/devices" {
			t.Fatalf("device start: %d %s", r.status, r.body)
		}
		return d
	}
	d := start()
	tok := alice.csrf("/account/devices")
	if res, body := alice.form("/account/devices", tok, url.Values{"code": {"AAAA-BBBB"}}); res.StatusCode != http.StatusNotFound || !strings.Contains(body, "No device is waiting") {
		t.Fatalf("wrong code: %d", res.StatusCode)
	}
	res, body := alice.form("/account/devices", tok, url.Values{"code": {strings.ToLower(d.UserCode)}})
	if res.StatusCode != 200 || !strings.Contains(body, "BCM2712") || !strings.Contains(body, "Is this your device?") {
		t.Fatalf("lookup: %d %s", res.StatusCode, body)
	}
	if !strings.Contains(body, codeLabel(d.UserCode)) {
		t.Fatalf("the pending request does not show its code: %s", body)
	}
	res, body = alice.form("/account/devices", tok, url.Values{"code": {d.UserCode}, "decision": {"approve"}})
	if res.StatusCode != 200 || !strings.Contains(body, "Approved: Attic-Pi") || !strings.Contains(body, codeLabel(d.UserCode)) ||
		!strings.Contains(body, "collects its key") || strings.Contains(body, "finishes pairing") {
		t.Fatalf("approve: %d %s", res.StatusCode, body)
	}
	r := poll(e, d)
	var got struct{ NodeToken, Name string }
	_ = json.Unmarshal(r.body, &got)
	if r.status != 200 || got.Name != "alice.Attic-Pi" || got.NodeToken == "" {
		t.Fatalf("redeem: %d %s", r.status, r.body)
	}
	users, _ := e.st.Users()
	if o, _ := e.st.NodeOwner(got.Name); o != users[0].Owner {
		t.Fatalf("node owner %d, want alice's %d", o, users[0].Owner)
	}
	// the devices page lists the device with a remove form that returns here
	if _, page := alice.get("/account/devices"); !strings.Contains(page, "Attic-Pi") || !strings.Contains(page, `name="back" value="devices"`) || !strings.Contains(page, "/revoke") {
		t.Fatalf("devices page: %s", page)
	}
	// the device limit (1) is reached: a second device cannot be approved
	d2 := start()
	if res, body := alice.form("/account/devices", tok, url.Values{"code": {d2.UserCode}, "decision": {"approve"}}); res.StatusCode != http.StatusConflict || !strings.Contains(body, "device limit") {
		t.Fatalf("over limit: %d", res.StatusCode)
	}
	// the limit is lowered after an approval: the poll answers device_limit (not access_denied: nobody denied it)
	l, _ := e.st.AccountLimits(users[0].Owner)
	l.MaxNodes = 0
	_ = e.st.SetAccountLimits(users[0].Owner, l)
	d3 := start()
	_ = e.st.ApproveDeviceAuthFor(lookupDeviceAuth(t, e, d3.UserCode), users[0].Owner, 5)
	if r := poll(e, d3); r.status != http.StatusForbidden || !strings.Contains(string(r.body), `"code":"device_limit"`) || !strings.Contains(string(r.body), "remove a device") {
		t.Fatalf("poll over the limit: %d %s", r.status, r.body)
	}
	l.MaxNodes = 1
	_ = e.st.SetAccountLimits(users[0].Owner, l)
	// another account cannot approve a request alice already decided, and alice's code lookups are rate limited
	bob := e.acctBrowser()
	bob.register(newAuthenticator(), "bob", "")
	btok := bob.csrf("/account/devices")
	if res, _ := bob.form("/account/devices", btok, url.Values{"code": {d.UserCode}, "decision": {"approve"}}); res.StatusCode != http.StatusNotFound {
		t.Fatalf("bob re-approved a consumed request: %d", res.StatusCode)
	}
	for i := 0; i < 10; i++ {
		bob.form("/account/devices", btok, url.Values{"code": {"ZZZZ-ZZZZ"}})
	}
	if res, _ := bob.form("/account/devices", btok, url.Values{"code": {d2.UserCode}}); res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("lookup rate limit: %d", res.StatusCode)
	}
	// alice removes her device: the key is revoked
	k, _ := e.st.OwnerKeys(users[0].Owner, false)
	if res, _ := alice.form("/account/keys/"+itoa64(k[0].ID)+"/revoke", tok, url.Values{"back": {"devices"}}); res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/account/devices?notice=device-removed" {
		t.Fatalf("remove device: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if left, _ := e.st.OwnerKeys(users[0].Owner, false); len(left) != 0 {
		t.Fatal("device key not revoked")
	}
}

// codeLabel is a device code as the pages show it (XXXX-XXXX).
func codeLabel(c string) string {
	c = store.NormCode(c)
	return c[:4] + "-" + c[4:]
}

func TestAccountPagesBrand(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		e := accountEnv(t, func(c *config.Config) {
			c.Accounts.Registration = store.RegistrationOpen
			c.BrandName = "Example Cloud <b>"
			c.Name = "cell-7f3a"
			c.Hosted = hosted
		})
		anon := e.acctBrowser()
		_, reg := anon.get("/account/register")
		if !strings.Contains(reg, "Create your Example Cloud &lt;b&gt; account") {
			t.Fatalf("hosted=%v register heading: %s", hosted, reg)
		}
		alice := e.acctBrowser()
		alice.register(newAuthenticator(), "alice", "")
		_, home := alice.get("/account")
		for _, page := range []string{reg, home} {
			for _, bad := range []string{"AI Gateway", "aigateway"} {
				if strings.Contains(page, bad) {
					t.Fatalf("hosted=%v: page still says %q", hosted, bad)
				}
			}
		}
		if hosted {
			if strings.Contains(reg, "cell-7f3a") || strings.Contains(home, "cell-7f3a") {
				t.Fatal("hosted pages show the cell name")
			}
			if strings.Contains(home, " core") {
				t.Fatal("hosted footer shows the core build")
			}
			// the guide's first request works in hosted mode (no payload) and uses the public base, not the request host
			if !strings.Contains(home, testOrigin+"/v1/models") || !strings.Contains(home, "sealed end to end") {
				t.Fatalf("hosted guide: want a /v1/models request on %s and the sealed note: %s", testOrigin, home)
			}
			if strings.Contains(home, "/v1/sealing/keys") {
				t.Fatal("hosted guide still points at /v1/sealing/keys")
			}
		} else if !strings.Contains(home, "Example Cloud &lt;b&gt; <span class=\"muted\">cell-7f3a</span>") || !strings.Contains(home, "Example Cloud &lt;b&gt; core") {
			t.Fatalf("self-hosted header or footer: %s", home)
		}
	}
	// the default brand
	e := accountEnv(t, func(c *config.Config) { c.BrandName = "" })
	if _, reg := e.acctBrowser().get("/account/register"); !strings.Contains(reg, "Create your Kinherd account") {
		t.Fatalf("default brand: %s", reg)
	}
}

func TestAccountGuideKeyFormAndUsage(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.MaxNodes = 2
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	users, _ := e.st.Users()
	owner := users[0].Owner
	_, body := alice.get("/account")
	for _, want := range []string{"Get started", "Add your first device", "Create a key", "Try a request", "<b>0</b> of 2 devices used",
		"Only on my home network", "YOUR_KEY", testOrigin} {
		if !strings.Contains(body, want) {
			t.Fatalf("empty account lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, `class="done"`) {
		t.Fatal("a step is done on an empty account")
	}
	e.ownerNode(owner, "alice.tv", []string{"alice-model", "other-model"})
	tok := alice.csrf("/account")
	_, body = alice.get("/account")
	if !strings.Contains(body, `<li class="done">`) || !strings.Contains(body, `value="alice-model"`) {
		t.Fatalf("device step or model chips missing: %s", body)
	}
	// chips: two picked models become the key's scopes; none picked means every model
	alice.form("/account/keys", tok, url.Values{"name": {"narrow"}, "scopes": {"alice-model", "other-model"}, "local": {"1"}})
	alice.form("/account/keys", tok, url.Values{"name": {"wide"}, "scopes": {""}})
	keys, _ := e.st.OwnerKeys(owner, false)
	got := map[string]store.Key{}
	for _, k := range keys {
		got[k.Name] = k
	}
	if n := got["alice.narrow"]; strings.Join(n.Scopes, ",") != "alice-model,other-model" || !n.Local {
		t.Fatalf("narrow key %+v", n)
	}
	if w := got["alice.wide"]; strings.Join(w.Scopes, ",") != "*" || w.Local {
		t.Fatalf("wide key %+v", w)
	}
	// the devices page lists the device with its status and a confirm-first remove form
	_, page := alice.get("/account/devices")
	for _, want := range []string{"Last seen", "Remove tv?", `name="csrf"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("devices page lacks %q: %s", want, page)
		}
	}
}

func TestAccountDeviceSameNameWarning(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	start := func() deviceStart {
		r := e.do("POST", "/v1/nodes/pair/device", "", []byte(`{"name":"Attic Pi","device":{"manufacturer":"Raspberry Pi","model":"5"}}`))
		var d deviceStart
		_ = json.Unmarshal(r.body, &d)
		return d
	}
	d1 := start()
	tok := alice.csrf("/account/devices")
	if _, body := alice.form("/account/devices", tok, url.Values{"code": {d1.UserCode}}); strings.Contains(body, "Another waiting request") {
		t.Fatal("warned with a single request")
	}
	d2 := start()
	res, body := alice.form("/account/devices", tok, url.Values{"code": {d2.UserCode}})
	if res.StatusCode != 200 || !strings.Contains(body, "Another waiting request uses the name Attic-Pi") {
		t.Fatalf("no same-name warning: %d %s", res.StatusCode, body[strings.Index(body, "<main"):])
	}
}

func TestAdminAccountControls(t *testing.T) {
	e := accountEnv(t, nil)
	admin := login(t, e)
	_, page, _ := admin.get("/admin/accounts")
	tok := csrfOf(t, page)
	if !strings.Contains(page, `value="invite" selected`) {
		t.Fatal("default policy is not invite")
	}
	// an invite link, shown once, that registers an account
	_, page, _ = admin.post("/admin/accounts/invites", url.Values{"csrf": {tok}, "note": {"for alice"}, "days": {"2"}, "uses": {"1"}})
	link := regexp.MustCompile(`https://hub\.test/account/register\?invite=([0-9a-f]{32})`).FindStringSubmatch(page)
	if link == nil {
		t.Fatalf("no invite link: %s", page)
	}
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", link[1])
	atok := alice.csrf("/account")
	_, body := alice.form("/account/keys", atok, url.Values{"name": {"laptop"}})
	secret := secretRE.FindString(body)
	users, _ := e.st.Users()
	u := users[0]
	e.ownerNode(u.Owner, "alice.pi", []string{"alice-model"})
	if r := e.do("POST", "/v1/models/alice-model/run", secret, jpegBytes(t)); r.status != 200 {
		t.Fatalf("before disable: %d", r.status)
	}
	// limits
	if st, _, _ := admin.post("/admin/accounts/"+itoa64(u.ID)+"/limits", url.Values{"csrf": {tok}, "maxKeys": {"1"}, "maxNodes": {"3"}, "ratePerMin": {"5"}, "dailyQuota": {"50"},
		"monthlyMiB": {"0"}, "maxInFlight": {"0"}}); st != 303 {
		t.Fatalf("limits: %d", st)
	}
	if l, _ := e.st.AccountLimits(u.Owner); l.MaxKeys != 1 || l.RatePerMin != 5 {
		t.Fatalf("limits %+v", l)
	}
	if res, _ := alice.form("/account/keys", atok, url.Values{"name": {"second"}}); res.StatusCode != http.StatusBadRequest {
		t.Fatal("key limit not applied")
	}
	// disable: signed out, keys refused, node sessions closed within revalidation
	if st, _, _ := admin.post("/admin/accounts/"+itoa64(u.ID)+"/disable", url.Values{"csrf": {tok}}); st != 303 {
		t.Fatalf("disable: %d", st)
	}
	if res, _ := alice.get("/account"); res.StatusCode != http.StatusSeeOther {
		t.Fatal("disabled account still signed in")
	}
	if r := e.do("POST", "/v1/models/alice-model/run", secret, jpegBytes(t)); r.status != http.StatusUnauthorized {
		t.Fatalf("disabled account's key: %d", r.status)
	}
	// enable restores the keys
	admin.post("/admin/accounts/"+itoa64(u.ID)+"/enable", url.Values{"csrf": {tok}})
	if k, _ := e.st.OwnerKeys(u.Owner, false); !k[0].Enabled {
		t.Fatal("keys not re-enabled")
	}
	// policy closed
	admin.post("/admin/accounts/policy", url.Values{"csrf": {tok}, "registration": {"closed"}, "maxAccounts": {"100"}})
	if e.st.RegistrationPolicy("") != store.RegistrationClosed {
		t.Fatal("policy not stored")
	}
	// CSRF on admin account controls
	if st, _, _ := admin.post("/admin/accounts/policy", url.Values{"registration": {"open"}, "maxAccounts": {"100"}}); st != http.StatusForbidden {
		t.Fatalf("admin post without csrf: %d", st)
	}
	ev, _ := e.st.AccountEvents(0, 50)
	var admins int
	for _, x := range ev {
		if x.Actor == "admin" {
			admins++
		}
	}
	if admins < 5 {
		t.Fatalf("admin events %d", admins)
	}
	// an account session is not an admin session
	if st, _, _ := e.acctBrowserAsAdmin(alice); st != http.StatusSeeOther {
		t.Fatal("account cookie opened the admin dashboard")
	}
}

// acctBrowserAsAdmin requests /admin with the account browser's cookies.
func (e *env) acctBrowserAsAdmin(b *acctBrowser) (int, string, http.Header) {
	res, body := b.get("/admin")
	return res.StatusCode, body, res.Header
}

// Security review findings (docs/ACCOUNTS.md): regression tests.

func TestAccountLimitsAreAccountWide(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.DailyQuota = 3
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	users, _ := e.st.Users()
	e.ownerNode(users[0].Owner, "alice.pi", []string{"alice-model"})
	tok := alice.csrf("/account")
	_, body := alice.form("/account/keys", tok, url.Values{"name": {"one"}})
	k1 := secretRE.FindString(body)
	for i := 0; i < 3; i++ {
		if r := e.do("POST", "/v1/models/alice-model/run", k1, jpegBytes(t)); r.status != 200 {
			t.Fatalf("run %d: %d %s", i, r.status, r.body)
		}
	}
	// revoke and create a new key: the account's daily quota is not reset
	keys, _ := e.st.OwnerKeys(users[0].Owner, false)
	for _, k := range keys {
		if k.Kind == store.KindClient {
			alice.form("/account/keys/"+itoa64(k.ID)+"/revoke", tok, url.Values{})
		}
	}
	_, body = alice.form("/account/keys", tok, url.Values{"name": {"two"}})
	k2 := secretRE.FindString(body)
	if r := e.do("POST", "/v1/models/alice-model/run", k2, jpegBytes(t)); r.status != http.StatusTooManyRequests {
		t.Fatalf("fresh key after revoke: %d %s", r.status, r.body)
	}
}

func TestAccountDeviceLimitCountsExpiredApprovals(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) {
		c.Accounts.Registration = store.RegistrationOpen
		c.Accounts.Defaults.MaxNodes = 1
	})
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	start := func() deviceStart {
		r := e.do("POST", "/v1/nodes/pair/device", "", []byte(`{"name":"pi","device":{"manufacturer":"Raspberry Pi","model":"5"}}`))
		var d deviceStart
		_ = json.Unmarshal(r.body, &d)
		if strings.Contains(string(r.body), "adminUrl") {
			t.Fatal("the device flow points to the operator")
		}
		return d
	}
	tok := alice.csrf("/account/devices")
	d1 := start()
	alice.form("/account/devices", tok, url.Values{"code": {d1.UserCode}, "decision": {"approve"}})
	reqs, _ := e.st.DB().Query(`SELECT id FROM device_auth`)
	var ids []int64
	for reqs.Next() {
		var id int64
		_ = reqs.Scan(&id)
		ids = append(ids, id)
	}
	reqs.Close()
	e.st.ExpireDeviceAuth(ids[0], time.Now().Add(-time.Minute)) // approved, not redeemed, now expired
	d2 := start()
	if res, _ := alice.form("/account/devices", tok, url.Values{"code": {d2.UserCode}, "decision": {"approve"}}); res.StatusCode != http.StatusConflict {
		t.Fatalf("second approval while the first is still redeemable: %d", res.StatusCode)
	}
	if r := poll(e, d1); r.status != 200 {
		t.Fatalf("redeem the expired approval: %d %s", r.status, r.body)
	}
}

func TestDisabledAccountCannotPairAndLosesItsDevices(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	admin := login(t, e)
	_, page, _ := admin.get("/admin/accounts")
	atok := csrfOf(t, page)
	alice := e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	users, _ := e.st.Users()
	u := users[0]
	e.ownerNode(u.Owner, "alice.pi", []string{"alice-model"})
	// the operator turned one key off on its own before
	_, _, _ = e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "alice.old", Owner: u.Owner})
	keys, _ := e.st.OwnerKeys(u.Owner, false)
	var old int64
	for _, k := range keys {
		if k.Name == "alice.old" {
			old = k.ID
		}
	}
	_, _ = e.st.DB().Exec(`UPDATE keys SET enabled=0 WHERE id=?`, old)
	// a device request approved before the account is disabled
	r := e.do("POST", "/v1/nodes/pair/device", "", []byte(`{"name":"cam","device":{"manufacturer":"x","model":"y"}}`))
	var d deviceStart
	_ = json.Unmarshal(r.body, &d)
	tok := alice.csrf("/account/devices")
	alice.form("/account/devices", tok, url.Values{"code": {d.UserCode}, "decision": {"approve"}})
	admin.post("/admin/accounts/"+itoa64(u.ID)+"/disable", url.Values{"csrf": {atok}})
	waitFor(t, "alice.pi offline", func() bool {
		for _, n := range e.srv.Nodes().Snapshot() {
			if n.Name == "alice.pi" && n.Online {
				return false
			}
		}
		return true
	})
	if r := poll(e, d); r.status == 200 {
		t.Fatal("a disabled account's approval paired a device")
	}
	admin.post("/admin/accounts/"+itoa64(u.ID)+"/enable", url.Values{"csrf": {atok}})
	k, _ := e.st.KeyByID(old)
	if k.Enabled {
		t.Fatal("enabling the account turned on a key the operator had disabled")
	}
}

func TestSensitiveActionsNeedAFreshPasskey(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b := e.acctBrowser()
	a := newAuthenticator()
	b.register(a, "erin", "")
	_, _ = e.st.DB().Exec(`UPDATE account_sessions SET reauth_at=?`, time.Now().Add(-time.Hour).UnixMilli())
	tok := b.csrf("/account/security")
	if res, body := b.form("/account/recovery/regenerate", tok, url.Values{}); res.StatusCode == 200 && strings.Contains(body, "New recovery codes") {
		t.Fatal("recovery codes regenerated with a stale session")
	}
	if st, out := b.api("/account/api/passkeys/begin", tok, nil); st != http.StatusForbidden || out["reauth"] != true {
		t.Fatalf("add passkey with a stale session: %d %v", st, out)
	}
	pks, _ := e.st.Passkeys(1)
	b.form("/account/passkeys/"+itoa64(pks[0].ID)+"/remove", tok, url.Values{})
	if left, _ := e.st.Passkeys(1); len(left) != 1 {
		t.Fatal("passkey removed with a stale session")
	}
	// confirm with the passkey, then it works
	st, opts := b.api("/account/api/reauth/begin", tok, nil)
	if st != 200 {
		t.Fatalf("reauth begin: %d", st)
	}
	if st, out := b.api("/account/api/reauth/finish", tok, a.get(t, opts, testOrigin)); st != 200 {
		t.Fatalf("reauth finish: %d %v", st, out)
	}
	if res, body := b.form("/account/recovery/regenerate", tok, url.Values{}); res.StatusCode != 200 || !strings.Contains(body, "New recovery codes") {
		t.Fatalf("regenerate after confirming: %d", res.StatusCode)
	}
	// another account's passkey cannot confirm
	other := newAuthenticator()
	e.acctBrowser().register(other, "frank", "")
	_, _ = e.st.DB().Exec(`UPDATE account_sessions SET reauth_at=0`)
	_, opts = b.api("/account/api/reauth/begin", tok, nil)
	if st, _ := b.api("/account/api/reauth/finish", tok, other.get(t, opts, testOrigin)); st == 200 {
		t.Fatal("another account's passkey confirmed erin")
	}
}

func TestOperatorTrafficStaysOffAccountDevices(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	e.acctBrowser().register(newAuthenticator(), "alice", "")
	users, _ := e.st.Users()
	e.ownerNode(users[0].Owner, "alice.pi", []string{"alice-model"})
	if r := e.do("POST", "/v1/models/alice-model/run", adminKey, jpegBytes(t)); r.status == 200 {
		t.Fatal("the admin key ran on an account's device")
	}
}

func TestHandleRules(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b := e.acctBrowser()
	tok := b.csrf("/account/register")
	for _, h := range []string{"bob.x", "admin", "support"} {
		if st, _ := b.api("/account/api/register/begin", tok, map[string]string{"handle": h}); st == 200 {
			t.Fatalf("handle %q accepted", h)
		}
	}
}

func TestRegistrationPolicyRecheckedAtFinish(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b := e.acctBrowser()
	tok := b.csrf("/account/register")
	_, opts := b.api("/account/api/register/begin", tok, map[string]string{"handle": "gina"})
	_ = e.st.SetRegistrationPolicy(store.RegistrationClosed)
	if st, _ := b.api("/account/api/register/finish", tok, newAuthenticator().create(t, opts, testOrigin)); st != http.StatusForbidden {
		t.Fatalf("finish after closing: %d", st)
	}
	if u, _ := e.st.Users(); len(u) != 0 {
		t.Fatal("account created after registration closed")
	}
}

func TestTrustedGroupsShareDevices(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	alice, bob, carol := e.acctBrowser(), e.acctBrowser(), e.acctBrowser()
	alice.register(newAuthenticator(), "alice", "")
	bob.register(newAuthenticator(), "bob", "")
	carol.register(newAuthenticator(), "carol", "")
	owner := map[string]int64{}
	users, _ := e.st.Users()
	for _, u := range users {
		owner[u.Handle] = u.Owner
	}
	e.ownerNode(owner["bob"], "bob.pi", []string{"m1"})
	key := func(b *acctBrowser, name string, shared bool) string {
		tok := b.csrf("/account")
		v := url.Values{"name": {name}}
		if shared {
			v.Set("shared", "1")
		}
		_, body := b.form("/account/keys", tok, v)
		return secretRE.FindString(body)
	}
	aliceShared, alicePlain, carolShared := key(alice, "s", true), key(alice, "p", false), key(carol, "s", true)
	run := func(k string) resp { return e.do("POST", "/v1/models/m1/run", k, jpegBytes(t)) }
	if r := run(aliceShared); r.status == 200 {
		t.Fatal("ran on bob's device before any sharing")
	}
	// bob creates a group, invites alice, shares the pi for m1
	btok := bob.csrf("/account/groups")
	bob.form("/account/groups/create", btok, url.Values{"name": {"Family"}})
	gs, _ := e.st.GroupsOf(owner["bob"])
	gid := itoa64(gs[0].ID)
	bob.form("/account/groups/invite", btok, url.Values{"group": {gid}, "handle": {"alice"}})
	keys, _ := e.st.OwnerKeys(owner["bob"], false)
	bob.form("/account/groups/share", btok, url.Values{"group": {gid}, "key": {itoa64(keys[0].ID)}, "models": {"m*"}})
	if r := run(aliceShared); r.status == 200 {
		t.Fatal("an invited (not yet joined) member used the shared device")
	}
	atok := alice.csrf("/account/groups")
	if _, body := alice.get("/account/groups"); !strings.Contains(body, "Invitation: Family") {
		t.Fatal("alice does not see the invitation")
	}
	alice.form("/account/groups/join", atok, url.Values{"group": {gid}})
	r := run(aliceShared)
	if r.status != 200 || !strings.Contains(string(r.body), "bob.pi") {
		t.Fatalf("shared device: %d %s", r.status, r.body)
	}
	if r := run(alicePlain); r.status == 200 {
		t.Fatal("a key without the shared option used bob's device")
	}
	if r := run(carolShared); r.status == 200 {
		t.Fatal("a non-member used bob's device")
	}
	// alice's own device comes first
	e.ownerNode(owner["alice"], "alice.tv", []string{"m1"})
	for i := 0; i < 3; i++ {
		if r := run(aliceShared); r.status != 200 || !strings.Contains(string(r.body), "alice.tv") {
			t.Fatalf("own device not preferred: %d %s", r.status, r.body)
		}
	}
	// alice cannot share bob's device, nor manage bob's group
	if _, body := alice.form("/account/groups/share", atok, url.Values{"group": {gid}, "key": {itoa64(keys[0].ID)}}); !strings.Contains(body, "no such group") {
		t.Fatal("a member managed the owner's group")
	}
	// bob removes alice: access ends at once
	bob.form("/account/groups/remove", btok, url.Values{"group": {gid}, "member": {itoa64(owner["alice"])}})
	if sh, err := e.st.SharesFor(owner["alice"]); err != nil || sh.Model(keys[0].ID, "m1") {
		t.Fatal("removed member still shares")
	}
	// the operator's admin key never uses group devices
	if r := e.do("POST", "/v1/models/m1/run", adminKey, jpegBytes(t)); r.status == 200 && strings.Contains(string(r.body), "bob.pi") {
		t.Fatal("admin ran on a group device")
	}
}

func TestRelyingPartyID(t *testing.T) {
	for _, c := range []struct{ publicBase, rpID, want, err string }{
		{"https://ai.example.com", "", "ai.example.com", ""},
		{"https://ai.example.com", "example.com", "example.com", ""},
		{"https://ai.example.com", "other.com", "", "parent domain"},
		{"https://10.0.0.2", "", "", "IP address"},
	} {
		wa, msg := newRelyingParty("hub", c.publicBase, c.rpID, nil)
		if c.err != "" {
			if wa != nil || !strings.Contains(msg, c.err) {
				t.Errorf("%s %q: %v %q", c.publicBase, c.rpID, wa, msg)
			}
			continue
		}
		if wa == nil || wa.Config.RPID != c.want || wa.Config.RPOrigins[0] != c.publicBase {
			t.Errorf("%s %q: %q", c.publicBase, c.rpID, msg)
		}
	}
	// a hub with a parent-domain RP ID offers it in the registration options
	e := accountEnv(t, func(c *config.Config) { c.PublicBase = "https://ai.example.com"; c.Accounts.RPID = "example.com" })
	if e.srv.acct.wa == nil || e.srv.acct.wa.Config.RPID != "example.com" {
		t.Fatal("rpID not wired")
	}
}

// createdInvites returns the invite id in the data of each account.created event, by owner.
func createdInvites(t *testing.T, st *store.Store) map[int64]int64 {
	t.Helper()
	out := map[int64]int64{}
	for _, ev := range outbox(t, st) {
		if ev.Type != EventAccountCreated {
			continue
		}
		var m struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(ev.Body, &m); err != nil {
			t.Fatal(err)
		}
		if _, ok := m.Data["code"]; ok {
			t.Fatalf("account.created carries a code: %s", ev.Body)
		}
		inv, _ := m.Data["invite"].(float64)
		out[ev.Owner] = int64(inv)
	}
	return out
}

func TestAccountPinnedInvite(t *testing.T) {
	e := accountEnv(t, nil)
	_, first, _ := e.st.CreateInvite("", time.Hour, 1)
	e.acctBrowser().register(newAuthenticator(), "alice", first)
	// the admin API validates the pinned handle
	for h, want := range map[string]int{"Bad.Name": 400, "admin": 400, "alice": 409} {
		if r := e.do("POST", "/v1/admin/accounts/invites", adminKey, []byte(`{"handle":"`+h+`"}`)); r.status != want {
			t.Errorf("pinned to %s: %d %s", h, r.status, r.body)
		}
	}
	r := e.do("POST", "/v1/admin/accounts/invites", adminKey, []byte(`{"handle":"Bob","note":"signup"}`))
	if r.status != 201 {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	m := r.json(t)
	code := m["code"].(string)
	inv := m["invite"].(map[string]any)
	if inv["handle"] != "bob" {
		t.Fatalf("invite %v", inv)
	}
	invID := int64(inv["id"].(float64))
	// the form shows the pinned handle read-only
	b := e.acctBrowser()
	if _, body := b.get("/account/register?invite=" + code); !strings.Contains(body, `value="bob" readonly`) {
		t.Fatalf("form: %s", body)
	}
	// another handle is refused at begin, and the invite is not consumed
	tok := b.csrf("/account/register?invite=" + code)
	if st, out := b.api("/account/api/register/begin", tok, map[string]string{"handle": "mallory", "invite": code}); st != http.StatusForbidden {
		t.Fatalf("another handle: %d %v", st, out)
	}
	if !e.st.InviteValid(code) {
		t.Fatal("a refused handle consumed the invite")
	}
	// the pinned handle registers, once
	b.register(newAuthenticator(), "bob", code)
	var owner int64
	_ = e.st.DB().QueryRow(`SELECT owner_id FROM users WHERE handle='bob'`).Scan(&owner)
	if got := createdInvites(t, e.st)[owner]; got != invID {
		t.Fatalf("account.created invite %d, want %d", got, invID)
	}
	b2 := e.acctBrowser()
	tok = b2.csrf("/account/register?invite=" + code)
	if st, _ := b2.api("/account/api/register/begin", tok, map[string]string{"handle": "bob", "invite": code}); st != http.StatusForbidden {
		t.Fatalf("second use: %d", st)
	}
	list := e.do("GET", "/v1/admin/accounts/invites", adminKey, nil).json(t)["invites"].([]any)
	if first := list[0].(map[string]any); first["handle"] != "bob" || first["state"] != "used" {
		t.Fatalf("listed %v", first)
	}
}

// An unpinned invite registers any handle, as before, and the event carries its id; open registration carries none.
func TestAccountCreatedEventInvite(t *testing.T) {
	e := accountEnv(t, nil)
	inv, code, _ := e.st.CreateInvite("", time.Hour, 1)
	b := e.acctBrowser()
	if _, body := b.get("/account/register?invite=" + code); strings.Contains(body, "readonly") {
		t.Fatal("an unpinned invite shows a fixed handle")
	}
	b.register(newAuthenticator(), "carol", code)
	if err := e.st.SetRegistrationPolicy(store.RegistrationOpen); err != nil {
		t.Fatal(err)
	}
	e.acctBrowser().register(newAuthenticator(), "dave", "")
	owners := map[string]int64{}
	for _, h := range []string{"carol", "dave"} {
		var o int64
		_ = e.st.DB().QueryRow(`SELECT owner_id FROM users WHERE handle=?`, h).Scan(&o)
		owners[h] = o
	}
	got := createdInvites(t, e.st)
	if got[owners["carol"]] != inv.ID || got[owners["dave"]] != 0 {
		t.Fatalf("invites in events %v (owners %v, invite %d)", got, owners, inv.ID)
	}
}

// lookupDeviceAuth is the id of the open device request with userCode.
func lookupDeviceAuth(t *testing.T, e *env, userCode string) int64 {
	t.Helper()
	d, err := e.st.DeviceAuthByUserCode(e.srv.cfg.KeyPepper, userCode)
	if err != nil {
		t.Fatal(err)
	}
	return d.ID
}

// Wrong recovery codes for a handle from other addresses do not lock its owner out of recovery for the day: the
// daily limit counts per handle and address (a recovery code has 80 bits; the per-address limit stays).
func TestAccountRecoveryDailyLimitPerAddress(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	codes := e.acctBrowser().register(newAuthenticator(), "frank", "")
	try := func(b *acctBrowser, ip, code string) int {
		tok := b.csrf("/account/signin")
		v := url.Values{"handle": {"frank"}, "code": {code}, "csrf": {tok}}
		res, _ := b.do(http.MethodPost, "/account/recover", "application/x-www-form-urlencoded", strings.NewReader(v.Encode()),
			map[string]string{"X-Forwarded-For": ip})
		return res.StatusCode
	}
	for _, ip := range []string{"198.51.100.1", "198.51.100.2"} {
		mallory := e.acctBrowser()
		for i := 0; i < 5; i++ {
			if st := try(mallory, ip, "AAAA-BBBB-CCCC-DDDD"); st != http.StatusUnauthorized {
				t.Fatalf("wrong code %d from %s: %d", i, ip, st)
			}
		}
		if st := try(mallory, ip, "AAAA-BBBB-CCCC-DDDD"); st != http.StatusTooManyRequests {
			t.Fatalf("6th attempt from %s: %d", ip, st)
		}
	}
	// Many addresses of one holder (200 IPv6 /64s of one /56, 5 wrong codes each) must not use up a limit the
	// owner shares with them.
	mallory := e.acctBrowser()
	for i := 0; i < 200; i++ {
		ip := fmt.Sprintf("2001:db8:0:%x::1", i)
		for j := 0; j < 5; j++ {
			if st := try(mallory, ip, "AAAA-BBBB-CCCC-DDDD"); st != http.StatusUnauthorized {
				t.Fatalf("wrong code %d from %s: %d", j, ip, st)
			}
		}
	}
	if st := try(e.acctBrowser(), "203.0.113.7", codes[0]); st != http.StatusSeeOther {
		t.Fatalf("the owner's recovery after wrong codes from many addresses: %d", st)
	}
}
