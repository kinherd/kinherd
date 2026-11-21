// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Endpoint is one address of the hub's node endpoint: the public link, or a LAN endpoint the hub advertised in
// its welcome ({"url","certSha256"}).
type Endpoint struct {
	URL        string `json:"url"`
	CertSHA256 string `json:"certSha256,omitempty"`
}

// MaxLAN is how many advertised LAN endpoints a node keeps.
const MaxLAN = 4

// CleanLAN keeps the advertised LAN endpoints a node may dial: wss:// only (the token never goes out in clear),
// no user info or query, a certificate pin of 64 hex digits or none (then the system trust store and the host
// name apply), at most MaxLAN, duplicates dropped. Anything else is ignored, not an error: an old or odd hub
// must not break the public link.
func CleanLAN(in []Endpoint) []Endpoint {
	var out []Endpoint
	seen := map[string]bool{}
	for _, e := range in {
		u, err := url.Parse(strings.TrimSpace(e.URL))
		if err != nil || u.Scheme != "wss" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			continue
		}
		pin := strings.ToLower(strings.ReplaceAll(e.CertSHA256, ":", ""))
		if pin != "" && (len(pin) != 64 || strings.Trim(pin, "0123456789abcdef") != "") {
			continue
		}
		path := u.EscapedPath()
		if path == "" || path == "/" {
			path = "/v1/nodes/connect"
		}
		ep := Endpoint{URL: "wss://" + u.Host + path, CertSHA256: pin}
		if seen[ep.URL] || len(out) == MaxLAN {
			continue
		}
		seen[ep.URL] = true
		out = append(out, ep)
	}
	return out
}

// SameEndpoints reports whether two lists are equal (order matters: it is the dial order).
func SameEndpoints(a, b []Endpoint) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Candidates is the dial order: every LAN endpoint, then the public link.
func Candidates(public Endpoint, lan []Endpoint) []Endpoint {
	out := make([]Endpoint, 0, len(lan)+1)
	for _, e := range lan {
		if e.URL != public.URL {
			out = append(out, e)
		}
	}
	return append(out, public)
}

// healthURL is the endpoint's https://host[:port]/healthz.
func healthURL(ws string) string {
	u, err := url.Parse(ws)
	if err != nil {
		return ""
	}
	return "https://" + u.Host + "/healthz"
}

// Reachable checks a LAN endpoint without sending the token: a TLS handshake against its pin (or the system
// trust) and GET /healthz answering 200.
func Reachable(ctx context.Context, e Endpoint, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL(e.URL), nil)
	if err != nil {
		return false
	}
	res, err := HTTPClient(e.CertSHA256, timeout).Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == 200
}
