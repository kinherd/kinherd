// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// secureCookies reports whether the cookies of r's answer are Secure: always, except for a page this machine opened
// over plain http, because Safari keeps no Secure cookie for http://localhost, or when admin.cookieSecure is off. A hub
// whose public address is https has no such exception: a proxy may ask for localhost and add no header at all.
func (s *Server) secureCookies(r *http.Request) bool {
	return s.cfg.Admin.CookieSecure && (strings.HasPrefix(s.cfg.PublicBase, "https://") || !plainLocal(r))
}

// plainLocal reports whether r came over plain http to a loopback name or address, without any sign of a proxy. A
// proxy on this machine may ask for "localhost" too, for a browser far away: then a proxy header gives it away, or
// the address of the page that sent the form.
func plainLocal(r *http.Request) bool {
	if r.TLS != nil || !loopbackHost(r.Host) {
		return false
	}
	for name := range r.Header {
		if proxyHeaders[name] || strings.HasPrefix(name, "X-Forwarded") || strings.HasPrefix(name, "X-Original-") || strings.HasPrefix(name, "Cf-") {
			return false
		}
	}
	for _, page := range []string{r.Header.Get("Origin"), r.Header.Get("Referer")} {
		if page == "" || page == "null" {
			continue
		}
		if u, err := url.Parse(page); err != nil || u.Scheme != "http" || !loopbackHost(u.Host) {
			return false
		}
	}
	return true
}

// proxyHeaders are what proxies add to a request besides X-Forwarded-*, X-Original-* and Cloudflare's Cf-*.
var proxyHeaders = map[string]bool{"Forwarded": true, "Via": true, "X-Real-Ip": true, "X-Client-Ip": true, "X-Cluster-Client-Ip": true,
	"True-Client-Ip": true, "Cdn-Loop": true, "Front-End-Https": true, "X-Scheme": true, "X-Url-Scheme": true}

// loopbackHost reports whether host, with or without a port, is localhost or a loopback address.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	return err == nil && a.Unmap().IsLoopback()
}
