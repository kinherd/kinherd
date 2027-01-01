// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"html"
	"net/http"
	"strings"
)

// wantsHTML: a browser page load (GET or HEAD asking for text/html), not an API client.
func wantsHTML(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// browserNotFound answers a browser outside the API and the pages: the root goes to the account pages on a hosted
// cell and to the dashboard on a self-hosted hub; anything else gets a small page with those links instead of the
// API's JSON error. API clients (no text/html in Accept) still get JSON.
func (s *Server) browserNotFound(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		to := "/admin"
		if s.cfg.Hosted {
			to = "/account"
		}
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	links := `<a href="/account">Sign in to your account</a>`
	if !s.cfg.Hosted {
		links = `<a href="/admin">Open the hub dashboard</a>`
		if s.cfg.Accounts.Enabled {
			links += ` or <a href="/account">sign in to your account</a>`
		}
	}
	brand := html.EscapeString(s.brand())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; base-uri 'none'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">`+
		`<title>Not found · %s</title><link rel="stylesheet" href="%s"></head><body>`+
		`<header class="top"><span class="brand">%s</span></header><main><section class="card narrow"><h1>Nothing here</h1>`+
		`<p>This address is not a page of %s.</p><p>%s.</p></section></main></body></html>`, brand, assetURL("/account/static/", "account.css"), brand, brand, links)
}
