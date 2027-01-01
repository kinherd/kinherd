// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func newAccount(t *testing.T, s *Store, handle, invite string) (User, []string) {
	t.Helper()
	u, codes, err := s.CreateAccount(NewAccount{Handle: handle, WebAuthnID: []byte("wid-" + handle),
		Passkey: Passkey{CredentialID: []byte("cred-" + handle), Data: []byte("{}"), Name: "laptop"}, InviteCode: invite,
		Limits: Limits{MaxKeys: 3, MaxNodes: 2, RatePerMin: 60, DailyQuota: 1000}})
	if err != nil {
		t.Fatal(err)
	}
	return u, codes
}

func TestRegistrationPolicyDefaults(t *testing.T) {
	s := open(t)
	if p := s.RegistrationPolicy(""); p != RegistrationInvite {
		t.Fatalf("default policy %q", p)
	}
	if p := s.RegistrationPolicy(RegistrationOpen); p != RegistrationOpen {
		t.Fatalf("config default %q", p)
	}
	if err := s.SetRegistrationPolicy("public"); err == nil {
		t.Fatal("bad policy accepted")
	}
	if err := s.SetRegistrationPolicy(RegistrationClosed); err != nil {
		t.Fatal(err)
	}
	if p := s.RegistrationPolicy(RegistrationOpen); p != RegistrationClosed {
		t.Fatalf("stored policy should win over the config: %q", p)
	}
}

func TestCreateAccountMakesAnOwnerWithLimitsAndCodes(t *testing.T) {
	s := open(t)
	u, codes := newAccount(t, s, "Alice", "")
	if u.Handle != "alice" || u.Owner <= HomeOwner || u.Status != UserActive || u.Passkeys != 1 {
		t.Fatalf("user %+v", u)
	}
	if len(codes) != RecoveryCodes || len(codes[0]) != 19 {
		t.Fatalf("codes %v", codes)
	}
	if l, ok := s.AccountLimits(u.Owner); !ok || l.MaxKeys != 3 {
		t.Fatalf("limits %+v %v", l, ok)
	}
	if _, ok := s.AccountLimits(HomeOwner); ok {
		t.Fatal("the operator has no account limits")
	}
	if o, err := s.Owner(u.Owner); err != nil || o.Name != "alice" {
		t.Fatalf("owner %+v %v", o, err)
	}
	if _, _, err := s.CreateAccount(NewAccount{Handle: "alice", WebAuthnID: []byte("x"), Passkey: Passkey{CredentialID: []byte("y"), Data: []byte("{}")}}); !errors.Is(err, ErrHandleTaken) {
		t.Fatalf("duplicate handle: %v", err)
	}
	if _, _, err := s.CreateAccount(NewAccount{Handle: "home", WebAuthnID: []byte("x"), Passkey: Passkey{CredentialID: []byte("y"), Data: []byte("{}")}}); !errors.Is(err, ErrHandleTaken) {
		t.Fatalf("an existing owner's name must not be taken over: %v", err)
	}
	for _, bad := range []string{"ab", "-ab", "a b", strings.Repeat("a", 33), "ålice"} {
		if _, err := NormalizeHandle(bad); err == nil {
			t.Errorf("handle %q accepted", bad)
		}
	}
	if _, _, err := s.CreateAccount(NewAccount{Handle: "nokey", WebAuthnID: []byte("z")}); err == nil {
		t.Fatal("an account without a passkey was created")
	}
}

func TestAccountCap(t *testing.T) {
	s := open(t)
	newAccount(t, s, "one", "")
	_, _, err := s.CreateAccount(NewAccount{Handle: "two", WebAuthnID: []byte("w2"), MaxAccounts: 1,
		Passkey: Passkey{CredentialID: []byte("c2"), Data: []byte("{}")}})
	if !errors.Is(err, ErrTooManyAccounts) {
		t.Fatalf("cap: %v", err)
	}
}

func TestInvites(t *testing.T) {
	s := open(t)
	inv, code, err := s.CreateInvite("for bob", 24*time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 32 || !s.InviteValid(code) || s.InviteValid(strings.Repeat("0", 32)) {
		t.Fatal("invite validity")
	}
	newAccount(t, s, "bob", code)
	if s.InviteValid(code) {
		t.Fatal("a single-use invite stays valid after use")
	}
	if _, _, err := s.CreateAccount(NewAccount{Handle: "carol", WebAuthnID: []byte("wc"), InviteCode: code,
		Passkey: Passkey{CredentialID: []byte("cc"), Data: []byte("{}")}}); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("reused invite: %v", err)
	}
	if _, err := s.UserByOwner(HomeOwner); !errors.Is(err, ErrNoUser) {
		t.Fatal("the operator has no account")
	}
	// a failed registration must not consume the invite
	_, code2, _ := s.CreateInvite("", time.Hour, 1)
	if _, _, err := s.CreateAccount(NewAccount{Handle: "bob", WebAuthnID: []byte("wb2"), InviteCode: code2,
		Passkey: Passkey{CredentialID: []byte("cb2"), Data: []byte("{}")}}); !errors.Is(err, ErrHandleTaken) {
		t.Fatalf("taken: %v", err)
	}
	if !s.InviteValid(code2) {
		t.Fatal("a failed registration consumed the invite")
	}
	if err := s.RevokeInvite(inv.ID + 1); err != nil {
		t.Fatal(err)
	}
	if s.InviteValid(code2) {
		t.Fatal("revoked invite still valid")
	}
	if _, _, err := s.CreateInvite("", time.Hour, 0); err == nil {
		t.Fatal("zero uses accepted")
	}
	list, _ := s.Invites()
	if len(list) != 2 || list[0].RevokedAt == nil {
		t.Fatalf("invites %+v", list)
	}
}

func TestRecoveryCodes(t *testing.T) {
	s := open(t)
	u, codes := newAccount(t, s, "dana", "")
	newAccount(t, s, "eve", "")
	if _, err := s.UseRecoveryCode("eve", codes[0]); !errors.Is(err, ErrRecoveryInvalid) {
		t.Fatal("another account's code worked")
	}
	got, err := s.UseRecoveryCode("DANA", strings.ToLower(strings.ReplaceAll(codes[0], "-", " ")))
	if err != nil || got.ID != u.ID {
		t.Fatalf("recovery: %v", err)
	}
	if _, err := s.UseRecoveryCode("dana", codes[0]); !errors.Is(err, ErrRecoveryInvalid) {
		t.Fatal("a recovery code worked twice")
	}
	if n, _ := s.RecoveryCodesLeft(u.ID); n != RecoveryCodes-1 {
		t.Fatalf("left %d", n)
	}
	fresh, err := s.RegenerateRecoveryCodes(u.ID)
	if err != nil || len(fresh) != RecoveryCodes {
		t.Fatal(err)
	}
	if _, err := s.UseRecoveryCode("dana", codes[1]); !errors.Is(err, ErrRecoveryInvalid) {
		t.Fatal("an old code survived regeneration")
	}
	if err := s.SetUserStatus(u.ID, UserDisabled); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UseRecoveryCode("dana", fresh[0]); !errors.Is(err, ErrRecoveryInvalid) {
		t.Fatal("a disabled account signed in with a recovery code")
	}
}

func TestPasskeys(t *testing.T) {
	s := open(t)
	u, codes := newAccount(t, s, "frank", "")
	if err := s.AddPasskey(u.ID, Passkey{CredentialID: []byte("cred-frank"), Data: []byte("{}")}); err == nil {
		t.Fatal("duplicate credential accepted")
	}
	if err := s.AddPasskey(u.ID, Passkey{CredentialID: []byte("phone"), Data: []byte("{}"), Name: "phone"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.UserByWebAuthnID([]byte("wid-frank")); err != nil || got.ID != u.ID || got.Passkeys != 2 {
		t.Fatalf("by webauthn id: %+v %v", got, err)
	}
	pk, _ := s.Passkeys(u.ID)
	if err := s.PasskeyUsed(u.ID, pk[0].CredentialID, []byte(`{"n":2}`)); err != nil {
		t.Fatal(err)
	}
	pk, _ = s.Passkeys(u.ID)
	if string(pk[0].Data) != `{"n":2}` || pk[0].LastUsedAt == nil {
		t.Fatalf("used: %+v", pk[0])
	}
	other, _ := newAccount(t, s, "gina", "")
	if err := s.RemovePasskey(other.ID, pk[0].ID); err == nil {
		t.Fatal("removed another account's passkey")
	}
	if err := s.RemovePasskey(u.ID, pk[0].ID); err != nil {
		t.Fatal(err)
	}
	// last passkey: allowed while recovery codes remain, refused once none are left
	for _, c := range codes {
		if _, err := s.UseRecoveryCode("frank", c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RemovePasskey(u.ID, pk[1].ID); !errors.Is(err, ErrLastPasskey) {
		t.Fatalf("last passkey: %v", err)
	}
}

func TestSessions(t *testing.T) {
	s := open(t)
	u, _ := newAccount(t, s, "hana", "")
	tok, csrf, err := s.CreateSession(u.ID, "10.0.0.1", "test", time.Hour)
	if err != nil || len(tok) != 64 || len(csrf) != 64 {
		t.Fatal(err)
	}
	a, got, ok := s.Session(tok, time.Hour)
	if !ok || got.ID != u.ID || a.CSRF != csrf {
		t.Fatal("session lookup")
	}
	var stored string
	_ = s.DB().QueryRow(`SELECT hash FROM account_sessions`).Scan(&stored)
	if stored == tok || stored != TokenHash(tok) {
		t.Fatal("session tokens must be stored hashed")
	}
	wrong := tok[:63] + "0"
	if tok[63] == '0' {
		wrong = tok[:63] + "1"
	}
	if _, _, ok := s.Session(wrong, time.Hour); ok {
		t.Fatal("wrong token accepted")
	}
	// idle expiry
	_, _ = s.DB().Exec(`UPDATE account_sessions SET last_seen=?`, time.Now().Add(-2*time.Hour).UnixMilli())
	if _, _, ok := s.Session(tok, time.Hour); ok {
		t.Fatal("idle session accepted")
	}
	// absolute expiry
	tok2, _, _ := s.CreateSession(u.ID, "", "", time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	if _, _, ok := s.Session(tok2, time.Hour); ok {
		t.Fatal("expired session accepted")
	}
	// sign out others, then disabling kills the rest
	keep, _, _ := s.CreateSession(u.ID, "", "", time.Hour)
	other, _, _ := s.CreateSession(u.ID, "", "", time.Hour)
	if n, _ := s.DeleteSessions(u.ID, keep); n != 1 {
		t.Fatalf("deleted %d", n)
	}
	if _, _, ok := s.Session(other, time.Hour); ok {
		t.Fatal("signed-out session accepted")
	}
	if err := s.SetUserStatus(u.ID, UserDisabled); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.Session(keep, time.Hour); ok {
		t.Fatal("disabled account's session accepted")
	}
}

// A user who cannot be read for a moment is not signed out; one who is gone is.
func TestSessionSurvivesAReadError(t *testing.T) {
	s := open(t)
	u, _ := newAccount(t, s, "hana", "")
	tok, _, err := s.CreateSession(u.ID, "", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := s.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	signedIn := func() bool { _, _, ok := s.Session(tok, time.Hour); return ok }
	exec(`ALTER TABLE users RENAME COLUMN handle TO gone`)
	if signedIn() {
		t.Error("signed in without a user")
	}
	exec(`ALTER TABLE users RENAME COLUMN gone TO handle`)
	if !signedIn() {
		t.Error("signed out by a read error")
	}
	exec(`PRAGMA foreign_keys=OFF`)
	exec(`DELETE FROM users`)
	if signedIn() {
		t.Error("signed in after the user is gone")
	}
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM account_sessions`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d sessions of a user who is gone, %v", n, err)
	}
}

func TestAccountEvents(t *testing.T) {
	s := open(t)
	u, _ := newAccount(t, s, "ivan", "")
	_ = s.LogAccountEvent(u.Owner, "account", "sign-in", "10.0.0.2", "passkey laptop")
	_ = s.LogAccountEvent(0, "system", "sign-in-failed", "10.0.0.3", "unknown passkey")
	if ev, _ := s.AccountEvents(u.Owner, 10); len(ev) != 1 || ev[0].Event != "sign-in" {
		t.Fatalf("owner events %+v", ev)
	}
	if ev, _ := s.AccountEvents(0, 10); len(ev) != 2 {
		t.Fatalf("all events %+v", ev)
	}
}

func TestApprovedDeviceRequestExpiresAfterGrace(t *testing.T) {
	s := open(t)
	u, _ := newAccount(t, s, "zed", "")
	d, dc, _, err := s.CreateDeviceAuth("p", "pi", "{}", "1.2.3.4", time.Minute, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveDeviceAuthFor(d.ID, u.Owner, 1); err != nil {
		t.Fatal(err)
	}
	d2, _, _, _ := s.CreateDeviceAuth("p", "pi2", "{}", "1.2.3.4", time.Minute, 5)
	if err := s.ApproveDeviceAuthFor(d2.ID, u.Owner, 1); !errors.Is(err, ErrNodeLimit) {
		t.Fatalf("slot held by the approved request: %v", err)
	}
	s.ExpireDeviceAuth(d.ID, time.Now().Add(-ApprovedGrace-time.Minute))
	if _, res, _ := s.PollDeviceAuth("p", dc); res != PollExpired {
		t.Fatalf("redeemed after the grace period: %s", res)
	}
	if err := s.ApproveDeviceAuthFor(d2.ID, u.Owner, 1); err != nil {
		t.Fatalf("dead request still holds the slot: %v", err)
	}
}

func TestGroupInviteRules(t *testing.T) {
	s := open(t)
	owner, _ := newAccount(t, s, "gowner", "")
	target, _ := newAccount(t, s, "target", "")
	if _, err := s.CreateGroup(HomeOwner, "ops"); err == nil {
		t.Fatal("the operator (no account) created a group")
	}
	// the same answer for an unknown and for a self invite
	g, _ := s.CreateGroup(owner.Owner, "family")
	for _, h := range []string{"nobody", "gowner"} {
		if err := s.InviteToGroup(owner.Owner, g.ID, h); !errors.Is(err, ErrInviteNotSent) {
			t.Fatalf("invite %s: %v", h, err)
		}
	}
	// one inviter cannot fill someone's invitations: at most MaxOpenInvitesFromOne open ones from the same account
	for i := 0; i < MaxOpenInvitesFromOne; i++ {
		gi, _ := s.CreateGroup(owner.Owner, "g"+strings.Repeat("x", i))
		if err := s.InviteToGroup(owner.Owner, gi.ID, "target"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.InviteToGroup(owner.Owner, g.ID, "target"); !errors.Is(err, ErrInviteNotSent) {
		t.Fatalf("invite spam from one account not capped: %v", err)
	}
	// another account can still invite
	other, _ := newAccount(t, s, "friend", "")
	og, _ := s.CreateGroup(other.Owner, "friends")
	if err := s.InviteToGroup(other.Owner, og.ID, "target"); err != nil {
		t.Fatalf("another inviter blocked: %v", err)
	}
	_ = target
}

func TestPinnedInvites(t *testing.T) {
	s := open(t)
	newAccount(t, s, "alice", "")
	for _, h := range []string{"Bad.Name", "x", "admin", "alice"} {
		if _, _, err := s.CreatePinnedInvite("", time.Hour, 1, h); err == nil {
			t.Errorf("pinned to %q accepted", h)
		}
	}
	if _, _, err := s.CreatePinnedInvite("", time.Hour, 2, "bob"); err == nil {
		t.Error("a pinned invite with two uses accepted")
	}
	inv, code, err := s.CreatePinnedInvite("", time.Hour, 1, " Bob ")
	if err != nil || inv.Handle != "bob" {
		t.Fatalf("pinned: %+v %v", inv, err)
	}
	if h, ok := s.InviteHandle(code); !ok || h != "bob" {
		t.Fatalf("InviteHandle: %q %v", h, ok)
	}
	if _, _, err := s.CreateAccount(NewAccount{Handle: "carol", WebAuthnID: []byte("wc"), InviteCode: code,
		Passkey: Passkey{CredentialID: []byte("cc"), Data: []byte("{}")}}); !errors.Is(err, ErrInviteHandle) {
		t.Fatalf("another handle: %v", err)
	}
	if !s.InviteValid(code) {
		t.Fatal("a refused handle consumed the pinned invite")
	}
	u, _, err := s.CreateAccount(NewAccount{Handle: "BOB", WebAuthnID: []byte("wb"), InviteCode: code,
		Passkey: Passkey{CredentialID: []byte("cb"), Data: []byte("{}")}})
	if err != nil || u.Handle != "bob" || u.InviteID != inv.ID {
		t.Fatalf("pinned handle: %+v %v", u, err)
	}
	if s.InviteValid(code) {
		t.Fatal("a pinned invite stays valid after use")
	}
	list, _ := s.Invites()
	if len(list) != 1 || list[0].Handle != "bob" {
		t.Fatalf("invites %+v", list)
	}
	// unpinned: any handle, and the user carries the invite id
	inv2, code2, _ := s.CreateInvite("", time.Hour, 1)
	if h, ok := s.InviteHandle(code2); !ok || h != "" {
		t.Fatalf("unpinned InviteHandle: %q %v", h, ok)
	}
	u2, _, err := s.CreateAccount(NewAccount{Handle: "dave", WebAuthnID: []byte("wd"), InviteCode: code2,
		Passkey: Passkey{CredentialID: []byte("cd"), Data: []byte("{}")}})
	if err != nil || u2.InviteID != inv2.ID {
		t.Fatalf("unpinned: %+v %v", u2, err)
	}
}
