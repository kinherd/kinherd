// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"

	"kinherd.dev/hub/server/internal/store"
)

// The account's credits pages (docs/CREDITS.md, "Account pages"): /account/credits and its forms. Every query
// takes the owner from the session.
func (a *accounts) credits(w http.ResponseWriter, r *http.Request, path string, sess store.AccountSession, u store.User) {
	http.NotFound(w, r)
}
