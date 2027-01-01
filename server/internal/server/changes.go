// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"net/url"
	"strings"
)

// The check of requests that may change something under /account and /admin. Both handlers make it before any route
// sees the request, and it goes by the method alone: a route added with PUT or DELETE is held to it like a form.

// changes reports whether r may change something: every method but GET and HEAD.
func changes(r *http.Request) bool { return r.Method != http.MethodGet && r.Method != http.MethodHead }

// sentFrom reports whether r was sent by a page on one of hosts: the one its Origin names, or else its Referer.
// Without either it passes, because the SameSite=Strict cookie and the CSRF token still apply, unless the Origin is
// needed.
func sentFrom(r *http.Request, needOrigin bool, hosts ...string) bool {
	o := r.Header.Get("Origin")
	if o == "" || o == "null" {
		if needOrigin {
			return false
		}
		if o = r.Header.Get("Referer"); o == "" {
			return true
		}
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	for _, h := range hosts {
		if h != "" && strings.EqualFold(u.Host, h) {
			return true
		}
	}
	return false
}

// sentToken is the CSRF token r carries: the X-CSRF-Token header, or the csrf field of a form.
func sentToken(r *http.Request) string {
	if t := r.Header.Get("X-CSRF-Token"); t != "" {
		return t
	}
	return r.PostFormValue("csrf")
}

// urlHost is the host (with its port) of a configured URL, "" when it has none.
func urlHost(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return u.Host
}
