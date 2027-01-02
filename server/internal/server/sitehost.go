// SPDX-License-Identifier: Apache-2.0

package server

// Site-only hosts (web.siteOnlyHosts / AIGW_SITE_ONLY_HOSTS): a host name that should show the website and nothing
// else, such as a project site in front of the same hub. On those hosts the hub serves the static site and only the
// public endpoints the site itself calls; the API, node connections, /admin, /account, downloads and health answer
// the site's 404 page. It is defence in depth next to a proxy rule: it only ever narrows what a host can reach.

import (
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

// siteOnlyPublicPath reports whether path is one of the public endpoints the website calls.
func siteOnlyPublicPath(p string) bool {
	if p == "" || p[0] != '/' {
		return false
	}
	p = path.Clean(p) // "/public/v1/registry/../../admin" is /admin
	switch {
	case p == "/public/v1/waitlist", p == "/public/v1/estimate", p == "/public/v1/market":
		return true
	case p == "/public/v1/registry", strings.HasPrefix(p, "/public/v1/registry/"):
		return true
	case p == "/public/market", p == "/public/registry", strings.HasPrefix(p, "/public/registry/"):
		return true
	}
	return false
}

// requestHost is r.Host without a port and a trailing dot, in lower case.
func requestHost(r *http.Request) string {
	h := r.Host
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

// siteOnlyHost reports whether the request is addressed to one of the configured site-only hosts.
func (s *Server) siteOnlyHost(r *http.Request) bool {
	if len(s.cfg.Web.SiteOnlyHosts) == 0 {
		return false
	}
	h := requestHost(r)
	for _, x := range s.cfg.Web.SiteOnlyHosts {
		if h == x {
			return true
		}
	}
	return false
}

// siteOnly guards next: requests to a site-only host reach next only for the public endpoints the site calls;
// everything else gets the website (or its 404 page).
func (s *Server) siteOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.siteOnlyHost(r) || siteOnlyPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if ok, retry := s.pubLimit.allow("site:"+ipBucket(info(r).ip), 1200, time.Minute); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		if s.site != nil {
			var ok bool
			if apiPath(r.URL.Path) || reservedPath(r.URL.Path) {
				ok = s.site.notFound(w, r)
			} else {
				ok = s.site.serve(w, r)
			}
			if !ok {
				w.Header().Set("Cache-Control", "no-store")
				http.NotFound(w, r)
				return
			}
			info(r).site = true
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
	})
}

// reservedPath reports whether p belongs to a hub route outside the APIs (dashboard, accounts, health, downloads):
// on a site-only host these never reach the site directory either, so a file named like a route cannot shadow it.
func reservedPath(p string) bool {
	for _, x := range []string{"/admin", "/account", "/public", "/livez", "/readyz", "/healthz", "/downloads", "/install.sh", "/updates"} {
		if p == x || strings.HasPrefix(p, x+"/") {
			return true
		}
	}
	return false
}
