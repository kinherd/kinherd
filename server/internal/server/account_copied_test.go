// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

// A passkey whose sign counter does not go up may have been copied. Sign-in, confirmation and export refuse it alike:
// 401 with a reason, one log line, one entry in the account's own activity, and nothing is granted.
func TestCopiedPasskeyIsRefused(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	b, a := e.acctBrowser(), newAuthenticator()
	a.counter = 10
	b.register(a, "alice", "")
	u, err := e.st.UserByOwner(2)
	if err != nil {
		t.Fatal(err)
	}
	visitor := e.acctBrowser()
	for _, c := range []struct {
		name, page, path, event string
		b                       *acctBrowser
	}{
		{"sign-in", "/account/signin", "signin", "sign-in-refused", visitor},
		{"confirmation", "/account/security", "reauth", "reauth-failed", b},
		{"export", "/account/signin", "export", "export-refused", visitor},
	} {
		for _, back := range []uint32{6, 0} { // get adds 1: behind the stored counter, and the same as it
			tok := c.b.csrf(c.page)
			st, opts := c.b.api("/account/api/"+c.path+"/begin", tok, nil)
			if st != 200 {
				t.Fatalf("%s begin: %d %v", c.name, st, opts)
			}
			a.counter = storedCounter(t, e, u) - 1 - back
			before, _ := e.st.AccountEvents(u.Owner, 100)
			var log bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
			st, out := c.b.api("/account/api/"+c.path+"/finish", tok, a.get(t, opts, testOrigin))
			slog.SetDefault(old)
			if msg, _ := out["error"].(string); st != 401 || !strings.Contains(msg, "old sign counter") {
				t.Errorf("%s, %d behind: %d %v", c.name, back, st, out)
			}
			if n := strings.Count(log.String(), "sign counter"); n != 1 || strings.Contains(log.String(), "panic") {
				t.Errorf("%s: %d log lines about it, want 1:\n%s", c.name, n, log.String())
			}
			ev, _ := e.st.AccountEvents(u.Owner, 100)
			if len(ev) != len(before)+1 || ev[0].Event != c.event || !strings.Contains(ev[0].Detail, "sign counter") {
				t.Errorf("%s: %d new entries, the last is %+v", c.name, len(ev)-len(before), ev[0])
			}
		}
	}
	if visitor.cookies[accountCookie] != "" || visitor.cookies[exportCookie] != "" {
		t.Error("a refused passkey got a session or a download")
	}
	// the real passkey, which is ahead, still works
	a.counter = storedCounter(t, e, u)
	if st, out := visitor.signin(a); st != 200 {
		t.Errorf("the next counter: %d %v", st, out)
	}
}

// Passkeys that do not count always say 0, as synced ones do. That is no copy.
func TestPasskeyWithoutACounterSignsIn(t *testing.T) {
	e := accountEnv(t, func(c *config.Config) { c.Accounts.Registration = store.RegistrationOpen })
	a := newAuthenticator()
	e.acctBrowser().register(a, "alice", "")
	for range 2 {
		a.counter-- // get adds 1
		if st, out := e.acctBrowser().signin(a); st != 200 {
			t.Errorf("sign-in: %d %v", st, out)
		}
	}
}

func storedCounter(t *testing.T, e *env, u store.User) uint32 {
	t.Helper()
	w, err := e.srv.acct.loadUser(u)
	if err != nil || len(w.creds) != 1 {
		t.Fatalf("passkeys: %v %v", w, err)
	}
	return w.creds[0].Authenticator.SignCount
}
