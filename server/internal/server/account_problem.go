// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/server/internal/store"
)

// What /account answers when it cannot do what was asked. The API (/account/api/) always answers
// {"error": "text"}; a page answers with a page in the account layout and a way on.

var errLimitsUnreadable = errors.New("the account's limits could not be read")

// signedOut is the API's answer without a session. Only its "signin" mark sends account.js to the sign-in page: a
// refused passkey is a 401 too, and its message belongs on the page.
func signedOut(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": "you are signed out; sign in first", "signin": true})
}

// problem shows one sentence and a way on.
func (a *accounts) problem(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, title, text, back, backText string, status int) {
	data := map[string]any{"Title": title, "Problem": text, "Back": back, "BackText": backText}
	if u.ID != 0 {
		data["User"], data["CSRF"] = u, sess.CSRF
	}
	a.render(w, r, "problem", data, status)
}

// unreadable answers a page whose data the database did not give: never an empty list, which reads as "you have
// nothing".
func (a *accounts) unreadable(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, err error) {
	slog.Error("account page: data not read", "path", r.URL.Path, "err", err)
	a.problem(w, r, sess, u, "Not available right now", "Your account could not be read just now. Try again in a moment.",
		formPage(strings.TrimSuffix(r.URL.Path, "/")), "Try again", http.StatusServiceUnavailable)
}

// limited counts one call of an API route against key and answers 429 when there were too many.
func (a *accounts) limited(w http.ResponseWriter, key string, limit int, window time.Duration) bool {
	ok, retry := a.lim.allow(key, limit, window)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		jsonError(w, http.StatusTooManyRequests, tooMany(retry))
	}
	return !ok
}

// limitedPage is limited for a page or a form.
func (a *accounts) limitedPage(w http.ResponseWriter, r *http.Request, sess store.AccountSession, u store.User, key string, limit int, window time.Duration) bool {
	ok, retry := a.lim.allow(key, limit, window)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		back := "/account/signin"
		if u.ID != 0 {
			back = formPage(strings.TrimSuffix(r.URL.Path, "/"))
		}
		a.problem(w, r, sess, u, "Too many attempts", tooMany(retry), back, "Go back", http.StatusTooManyRequests)
	}
	return !ok
}

// tooMany says when to try again, retry seconds from now.
func tooMany(retry int) string {
	n := max(1, (retry+59)/60)
	if n == 1 {
		return "Too many attempts. Try again in 1 minute."
	}
	return "Too many attempts. Try again in " + strconv.Itoa(n) + " minutes."
}
