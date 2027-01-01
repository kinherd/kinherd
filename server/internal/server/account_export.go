// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"kinherd.dev/hub/server/internal/store"
)

// The account's own export and the passkey enrolment of an imported account (docs/ACCOUNTS.md, "Export and
// import").
//
// Export needs a fresh proof of the person: a signed-in session confirmed with a passkey in the last 10 minutes,
// or the export ceremony (POST /account/api/export/begin + finish), a passkey assertion that also works for a
// disabled account, which cannot sign in. The ceremony leaves a single-use download grant (5 minutes, in memory,
// bound to the account) in a cookie for GET /account/export; it never creates a session. A deleted account has no
// passkeys and no sign-in left, so it cannot export.
//
// Enrolment: the operator's import returns a one-time code; /account/enrol?code= registers the account's first
// passkey on this hub (the store marks the code used in the same transaction that adds the passkey), creates its
// recovery codes and signs it in.

const (
	exportCookie = "aigw_export"
	exportTTL    = 5 * time.Minute
)

type exportGrant struct {
	uid int64
	exp time.Time
}

// grantExport remembers a download grant for uid and sets its cookie.
func (a *accounts) grantExport(w http.ResponseWriter, r *http.Request, uid int64) {
	tok := store.RandomToken(32)
	a.mu.Lock()
	for k, g := range a.exports {
		if time.Now().After(g.exp) {
			delete(a.exports, k)
		}
	}
	if len(a.exports) > 1000 {
		a.exports = map[string]exportGrant{}
	}
	a.exports[store.TokenHash(tok)] = exportGrant{uid: uid, exp: time.Now().Add(exportTTL)}
	a.mu.Unlock()
	http.SetCookie(w, a.cookie(r, exportCookie, tok, int(exportTTL.Seconds())))
}

// takeExport returns the account of the request's download grant and forgets it (each works once).
func (a *accounts) takeExport(w http.ResponseWriter, r *http.Request) (int64, bool) {
	c, err := r.Cookie(exportCookie)
	if err != nil {
		return 0, false
	}
	http.SetCookie(w, a.cookie(r, exportCookie, "", -1))
	h := store.TokenHash(c.Value)
	a.mu.Lock()
	defer a.mu.Unlock()
	g, ok := a.exports[h]
	delete(a.exports, h)
	if !ok || time.Now().After(g.exp) {
		return 0, false
	}
	return g.uid, true
}

func (a *accounts) exportBegin(w http.ResponseWriter, r *http.Request) {
	opts, data, err := a.wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not start the confirmation")
		return
	}
	a.newCeremony(w, r, &ceremony{kind: "export", data: *data})
	jsonOK(w, opts)
}

// exportFinish checks the passkey of an active or a disabled account and grants one download.
func (a *accounts) exportFinish(w http.ResponseWriter, r *http.Request) {
	cer := a.takeCeremony(w, r, "export")
	if cer == nil {
		jsonError(w, http.StatusBadRequest, "the confirmation expired; try again")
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
		if err != nil || (u.Status != store.UserActive && u.Status != store.UserDisabled) {
			return nil, errors.New("unknown account")
		}
		found, err = a.loadUser(u)
		return found, err
	}
	cred, err := a.wa.ValidateDiscoverableLogin(handler, cer.data, parsed)
	if err != nil {
		a.event(0, "export-refused", r, protocolDetail(err))
		jsonError(w, http.StatusUnauthorized, "this passkey is not registered on this hub")
		return
	}
	if cred.Authenticator.CloneWarning {
		a.refuseCopied(w, r, found.u, "export-refused")
		return
	}
	raw, _ := json.Marshal(cred)
	_ = a.s.st.PasskeyUsed(found.u.ID, cred.ID, raw)
	a.grantExport(w, r, found.u.ID)
	jsonOK(w, map[string]string{"redirect": "/account/export"})
}

// exportDownload is GET /account/export: a download grant, or a signed-in session confirmed in the last 10 minutes.
func (a *accounts) exportDownload(w http.ResponseWriter, r *http.Request, signedIn bool, sess store.AccountSession, u store.User, token string) {
	uid, ok := a.takeExport(w, r)
	if !ok && signedIn && fresh(sess) {
		uid, ok = u.ID, true
	}
	if !ok {
		if signedIn {
			a.securityWith(w, r, sess, u, token, "Confirm it is you with your passkey first, then download your data again.")
			return
		}
		http.Redirect(w, r, "/account/signin", http.StatusSeeOther)
		return
	}
	acct, err := a.s.st.User(uid)
	if err != nil { // deleted since the grant
		http.Error(w, "no such account", http.StatusNotFound)
		return
	}
	f, err := a.s.accountExport(acct.Owner, true)
	if err != nil {
		http.Error(w, "the export failed", http.StatusInternalServerError)
		return
	}
	a.event(acct.Owner, "exported", r, acct.Status)
	writeExport(w, f)
}

// --- enrolment of an imported account ---

func (a *accounts) enrolPage(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	data := map[string]any{"Title": "Add your passkey", "CSRF": a.preCSRF(w, r), "Code": code}
	if a.limitedPage(w, r, store.AccountSession{}, store.User{}, "acct-enrol|"+ipBucket(info(r).ip), 20, 10*time.Minute) {
		return
	}
	if u, err := a.s.st.EnrolmentUser(code); err == nil {
		data["Handle"] = u.Handle
	} else {
		data["Bad"] = true
	}
	a.render(w, r, "enrol", data, http.StatusOK)
}

func (a *accounts) enrolBegin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Code string }
	if err := readJSON(r, &in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	u, err := a.s.st.EnrolmentUser(in.Code)
	if err != nil {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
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
	a.newCeremony(w, r, &ceremony{kind: "enrol", data: *data, uid: u.ID, code: in.Code})
	jsonOK(w, opts)
}

func (a *accounts) enrolFinish(w http.ResponseWriter, r *http.Request) {
	cer := a.takeCeremony(w, r, "enrol")
	if cer == nil {
		jsonError(w, http.StatusBadRequest, "the registration expired; start again")
		return
	}
	u, err := a.s.st.User(cer.uid)
	if err != nil {
		jsonError(w, http.StatusForbidden, store.ErrEnrolmentInvalid.Error())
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
		a.event(u.Owner, "enrolment-failed", r, protocolDetail(err))
		jsonError(w, http.StatusBadRequest, "the passkey could not be verified")
		return
	}
	raw, _ := json.Marshal(cred)
	codes, err := a.s.st.CompleteEnrolment(cer.code, u.ID, store.Passkey{CredentialID: cred.ID, Data: raw, Name: credentialName(r)})
	if errors.Is(err, store.ErrEnrolmentInvalid) {
		jsonError(w, http.StatusForbidden, err.Error())
		return
	}
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	a.event(u.Owner, "passkey-enrolled", r, credentialName(r))
	tok := a.startSession(w, r, u)
	a.mu.Lock()
	a.flash[store.TokenHash(tok)] = flashCodes{codes, time.Now().Add(10 * time.Minute)}
	a.mu.Unlock()
	jsonOK(w, map[string]string{"redirect": "/account/welcome"})
}
