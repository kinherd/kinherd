// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"strings"

	"kinherd.dev/hub/server/internal/apierr"
)

// adminCredits serves /v1/admin/credits[/…] (docs/CREDITS.md, "Admin API"); path is what follows /credits.
// /prices is the market's (credits_prices.go).
func (s *Server) adminCredits(w http.ResponseWriter, r *http.Request, path string) {
	switch {
	case path == "/prices":
		s.adminCreditPrices(w, r)
	case !s.creditsMode():
		s.marketDisabled(w)
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(strings.TrimSpace(r.URL.Path), 80))
	}
}
