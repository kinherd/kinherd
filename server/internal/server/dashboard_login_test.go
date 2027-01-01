// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// loginPage opens the sign-in page and returns its token, with the cookies kept.
func (b *browser) loginPage() string {
	b.t.Helper()
	st, page, h := b.get("/admin/login")
	if st != 200 {
		b.t.Fatalf("sign-in page: %d", st)
	}
	b.keepCookies(h)
	return csrfOf(b.t, page)
}

// sign sends key with the token of a sign-in page and returns the status and the token of the page that answers.
func (b *browser) sign(tok, key string) (int, string) {
	b.t.Helper()
	st, page, h := b.post("/admin/login", url.Values{"csrf": {tok}, "key": {key}})
	b.keepCookies(h)
	if st == 303 {
		return st, ""
	}
	return st, csrfOf(b.t, page)
}

func TestDashboardRightKeyAfterAWrongOne(t *testing.T) {
	e := newEnv(t, nil)
	b := newBrowser(e)
	tok := b.loginPage()
	for range 3 {
		var st int
		if st, tok = b.sign(tok, "wrong-key"); st != 401 {
			t.Fatalf("wrong key: %d", st)
		}
	}
	if st, _ := b.sign(tok, adminKey); st != 303 {
		t.Errorf("the right key after wrong ones: %d, want 303", st)
	}
}

// Every dashboard tab lands on the sign-in page when the session ends; each of them takes the key.
func TestDashboardSignInAfterAnExpiredSession(t *testing.T) {
	e := newEnv(t, nil)
	b := newBrowser(e)
	if st, _ := b.sign(b.loginPage(), adminKey); st != 303 {
		t.Fatalf("sign-in: %d", st)
	}
	e.srv.dash.mu.Lock()
	for _, s := range e.srv.dash.sessions {
		s.exp = s.exp.AddDate(0, 0, -2)
	}
	e.srv.dash.mu.Unlock()
	if st, _, h := b.get("/admin/nodes"); st != 303 || h.Get("Location") != "/admin/login" {
		t.Fatalf("expired session: %d %s", st, h.Get("Location"))
	}
	first := b.loginPage()
	b.loginPage() // a second tab
	if st, _ := b.sign(first, adminKey); st != 303 {
		t.Errorf("the right key in the first tab: %d, want 303", st)
	}
	// the same browser after signing out
	if st, _ := b.sign(b.loginPage(), adminKey); st != 303 {
		t.Errorf("signing in again: %d, want 303", st)
	}
}

// The sign-in page's cookie has no end of its own: a page left open still takes the key.
func TestDashboardLoginCookieLastsWithThePage(t *testing.T) {
	_, _, h := newBrowser(newEnv(t, nil)).get("/admin/login")
	c := cookieOf(h, loginCookie)
	if c == nil || c.MaxAge != 0 || !c.Expires.IsZero() || !c.HttpOnly {
		t.Errorf("sign-in cookie %v", c)
	}
}

// Guessing: after ten wrong keys the address waits, also with the right key, and a new page does not help.
func TestDashboardGuessingStaysLimited(t *testing.T) {
	e := newEnv(t, nil)
	b := newBrowser(e)
	tok := b.loginPage()
	for i := range 10 {
		var st int
		if st, tok = b.sign(tok, "wrong-key"); st != 401 {
			t.Fatalf("wrong key %d: %d, want 401", i+1, st)
		}
	}
	if st, _ := b.sign(tok, adminKey); st != 429 {
		t.Errorf("after ten wrong keys: %d, want 429", st)
	}
	other := newBrowser(e)
	if st, _ := other.sign(other.loginPage(), adminKey); st != 429 {
		t.Errorf("another browser at the same address: %d, want 429", st)
	}
}

// The addresses of one IPv6 network (/64) share the ten wrong keys.
func TestDashboardGuessingFromAnIPv6Network(t *testing.T) {
	e := newEnv(t, nil)
	try := func(key, ip string) int {
		b := newBrowser(e)
		st, _, _ := b.post("/admin/login", url.Values{"csrf": {b.loginPage()}, "key": {key}}, "X-Forwarded-For", ip)
		return st
	}
	for i := range 10 {
		if st := try("wrong-key", fmt.Sprintf("2001:db8:0:1:%x::1", i)); st != 401 {
			t.Fatalf("wrong key %d: %d, want 401", i+1, st)
		}
	}
	for ip, want := range map[string]int{"2001:db8:0:1:ffff::1": 429, "2001:db8:0:2::1": 303, "203.0.113.7": 303} {
		if st := try(adminKey, ip); st != want {
			t.Errorf("the right key from %s: %d, want %d", ip, st, want)
		}
	}
}

func cookieOf(h http.Header, name string) *http.Cookie {
	for _, line := range h.Values("Set-Cookie") {
		if c, err := http.ParseSetCookie(line); err == nil && c.Name == name {
			return c
		}
	}
	return nil
}

// The clean-up forgets the addresses that no longer count, and only those.
func TestDashboardForgetsOldWrongKeys(t *testing.T) {
	e := newEnv(t, nil)
	b := newBrowser(e)
	tok := b.loginPage()
	for range 10 {
		_, tok = b.sign(tok, "wrong-key")
	}
	e.srv.pruneOld(time.Now().Add(14 * time.Minute))
	if st, _ := b.sign(tok, adminKey); st != 429 {
		t.Errorf("before the 15 minutes are over: %d, want 429", st)
	}
	e.srv.pruneOld(time.Now().Add(16 * time.Minute))
	e.srv.dash.mu.Lock()
	defer e.srv.dash.mu.Unlock()
	if n := len(e.srv.dash.fails); n != 0 {
		t.Errorf("%d addresses kept", n)
	}
}

// The hub's own clean-up reaches the sign-ins.
func TestPruneOldDeletesEndedSessions(t *testing.T) {
	e := accountEnv(t, nil)
	u, _, err := e.st.CreateAccount(store.NewAccount{Handle: "erin", WebAuthnID: []byte("w"), Passkey: store.Passkey{CredentialID: []byte("c"), Data: []byte("{}")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.CreateSession(u.ID, "", "", accountAbsolute); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ days, left int }{{30, 1}, {31, 0}} {
		e.srv.pruneOld(time.Now().AddDate(0, 0, c.days))
		var n int
		if err := e.st.DB().QueryRow(`SELECT COUNT(*) FROM account_sessions`).Scan(&n); err != nil || n != c.left {
			t.Errorf("after %d days: %d sessions, %v, want %d", c.days, n, err, c.left)
		}
	}
}

// The record of a pairing code goes 30 days after its end, as docs/PAIRING.md says; that of the newest one stays.
func TestOldPairingIsGone(t *testing.T) {
	e := newEnv(t, nil)
	var ids [2]int64
	for i := range ids {
		p, _, err := e.st.CreatePairing(e.cfg.KeyPepper, "tv", 15*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = p.ID
	}
	for _, c := range []struct{ days, first, newest int }{{30, 200, 200}, {31, 404, 200}} {
		e.srv.pruneOld(time.Now().AddDate(0, 0, c.days))
		for i, want := range []int{c.first, c.newest} {
			if r := e.do("GET", "/v1/admin/pairings/"+itoa64(ids[i]), adminKey, nil); r.status != want {
				t.Errorf("code %d after %d days: %d %s, want %d", i+1, c.days, r.status, r.body, want)
			}
		}
	}
}
