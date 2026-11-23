// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"

	"kinherd.dev/hub/server/internal/auth"
)

// creditsAPI serves GET /v1/credits, /v1/credits/history and /v1/credits/daily (docs/CREDITS.md, "Owner API"):
// the caller's owner's balance, entries and daily spend and earnings.
func (s *Server) creditsAPI(w http.ResponseWriter, r *http.Request, p *auth.Principal, path string) {
	s.marketDisabled(w)
}
