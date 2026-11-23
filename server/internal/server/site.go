// SPDX-License-Identifier: Apache-2.0

package server

// The hub can serve the static product website (website/dist) itself, so the site lives under the hub's own
// hostname without a second service (web.siteDir / AIGW_SITE_DIR). Hub routes always win: the site only gets
// requests that no route of Handler() claims, and never paths of the APIs (/v1/, /openai/, /health, /metrics), which
// keep their JSON 404s. With web.siteDir empty, or the directory missing or without an index.html, the hub answers
// exactly as without it.
//
// What it serves, the way the website's nginx did (website/ops/nginx):
//   - GET and HEAD only; no directory listings; dotfiles are 404 except under /.well-known/.
//   - Files are opened through an os.Root, so neither ".." nor a symlink can reach outside the directory.
//   - /x/ → x/index.html; /x → x, then x.html, then x/index.html (Astro build.format "directory").
//   - Anything else: the site's 404.html with status 404.
//   - Precompressed <file>.br / <file>.gz when present and accepted (gzip_static), with Vary: Accept-Encoding.
//   - Cache-Control: immutable for /_astro/ (content-hashed), a week for /ort/ /models/ /pagefind/ /fonts/, a day for
//     /og/, revalidate for everything else (HTML), no-store for the 404 page.
//   - The site's security headers. The Content-Security-Policy is the one scripts/postbuild.mjs computed for this build
//     (it lists the hashes of the inline scripts) from <siteDir>/.site-csp.txt; without it, a strict policy that
//     allows no inline scripts.
//
// The directory may be a symlink that a deploy swaps: it is resolved per request.
// Site requests are not written to the audit log (they would drown the API entries).

import (
	"bytes"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// siteCSPFile is written by website/scripts/postbuild.mjs into dist/; a dotfile, so it is never served.
const siteCSPFile = ".site-csp.txt"

// siteFallbackCSP is used when the build did not leave siteCSPFile: no inline scripts at all.
const siteFallbackCSP = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; " +
	"font-src 'self'; connect-src 'self'; worker-src 'self' blob:; manifest-src 'self'; media-src 'self'; object-src 'none'; " +
	"base-uri 'self'; form-action 'self'; frame-ancestors 'none'; upgrade-insecure-requests"

type site struct {
	dir string

	mu     sync.Mutex
	cspKey os.FileInfo // the CSP file the cached policy came from
	csp    string
}

func newSite(dir string) *site {
	if dir == "" {
		return nil
	}
	return &site{dir: dir}
}

// apiPath reports whether path belongs to the APIs s.api serves: those keep their JSON errors.
func apiPath(p string) bool {
	return p == "/v1" || p == "/openai" || p == "/anthropic" || p == "/health" || p == "/metrics" ||
		strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/openai/") || strings.HasPrefix(p, "/anthropic/")
}

// fallback serves the site for requests no hub route claimed, and the API (s.api) for the rest.
func (s *Server) fallback(w http.ResponseWriter, r *http.Request) {
	if s.site != nil && !apiPath(r.URL.Path) {
		// generous: a page load is a few dozen requests; this only stops one address from hammering the disk
		if ok, retry := s.pubLimit.allow("site:"+ipBucket(info(r).ip), 1200, time.Minute); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
	}
	if s.site != nil && !apiPath(r.URL.Path) && s.site.serve(w, r) {
		info(r).site = true
		return
	}
	if !apiPath(r.URL.Path) && wantsHTML(r) { // a browser: a page, not the API's JSON (notfound.go)
		s.browserNotFound(w, r)
		return
	}
	s.api(w, r)
}

var siteMIME = map[string]string{
	".html": "text/html; charset=utf-8", ".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8",
	".mjs": "text/javascript; charset=utf-8", ".json": "application/json", ".txt": "text/plain; charset=utf-8",
	".xml": "application/xml", ".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".webp": "image/webp", ".avif": "image/avif", ".gif": "image/gif", ".ico": "image/x-icon", ".woff2": "font/woff2",
	".woff": "font/woff", ".wasm": "application/wasm", ".webmanifest": "application/manifest+json", ".md": "text/markdown; charset=utf-8",
	".onnx": "application/octet-stream", ".pf_fragment": "application/octet-stream", ".pf_index": "application/octet-stream",
	".pf_meta": "application/octet-stream", ".pagefind": "application/octet-stream",
}

func siteContentType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if t, ok := siteMIME[ext]; ok {
		return t
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

func siteCacheControl(p string) string {
	switch {
	case strings.HasPrefix(p, "/_astro/"):
		return "public, max-age=31536000, immutable"
	case strings.HasPrefix(p, "/ort/"), strings.HasPrefix(p, "/models/"), strings.HasPrefix(p, "/pagefind/"), strings.HasPrefix(p, "/fonts/"):
		return "public, max-age=604800"
	case strings.HasPrefix(p, "/og/"):
		return "public, max-age=86400"
	}
	return "public, max-age=0, must-revalidate"
}

// sitePath turns a URL path into a path relative to the site root, or "" when it can never name a file there
// (traversal, dotfiles outside /.well-known/, NUL or backslashes).
func sitePath(p string) (string, bool) {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\") {
		return "", false
	}
	rel := strings.TrimPrefix(p, "/")
	if rel == "" {
		return "", true
	}
	for i, seg := range strings.Split(strings.TrimSuffix(rel, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." || (strings.HasPrefix(seg, ".") && !(i == 0 && seg == ".well-known")) {
			return "", false
		}
	}
	return rel, true
}

// serve answers r from the site and reports true, or reports false (nothing written) when the site is off: the
// directory is missing or has no index.html.
func (st *site) serve(w http.ResponseWriter, r *http.Request) bool {
	root, err := os.OpenRoot(st.dir)
	if err != nil {
		return false
	}
	defer root.Close()
	if fi, err := root.Stat("index.html"); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	h := w.Header()
	st.securityHeaders(h, root)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		h.Set("Cache-Control", "no-store")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return true
	}
	p := r.URL.Path
	if rel, ok := sitePath(p); ok {
		var cands []string
		switch {
		case rel == "":
			cands = []string{"index.html"}
		case strings.HasSuffix(rel, "/"):
			cands = []string{rel + "index.html"}
		default:
			cands = []string{rel, rel + ".html", rel + "/index.html"}
		}
		for _, c := range cands {
			if st.serveFile(w, r, root, c, http.StatusOK, siteCacheControl(p)) {
				return true
			}
		}
	}
	if !st.serveFile(w, r, root, "404.html", http.StatusNotFound, "no-store") {
		h.Set("Cache-Control", "no-store")
		http.Error(w, "404 page not found", http.StatusNotFound)
	}
	return true
}

// acceptsEncoding reports whether the Accept-Encoding header allows enc (q > 0).
func acceptsEncoding(header, enc string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), enc) {
			continue
		}
		for _, p := range strings.Split(params, ";") {
			if k, v, ok := strings.Cut(strings.TrimSpace(p), "="); ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				return err == nil && q > 0
			}
		}
		return true
	}
	return false
}

// openRegular opens name in root when it is a regular file (os.Root already refuses symlinks leading outside).
func openRegular(root *os.Root, name string) (*os.File, fs.FileInfo) {
	f, err := root.Open(name)
	if err != nil {
		return nil, nil
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil
	}
	return f, fi
}

// serveFile serves name (or its precompressed variant) with status; false when name is not a regular file.
func (st *site) serveFile(w http.ResponseWriter, r *http.Request, root *os.Root, name string, status int, cache string) bool {
	f, fi := openRegular(root, name)
	if f == nil {
		return false
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", siteContentType(name))
	h.Set("Cache-Control", cache)
	ae := r.Header.Get("Accept-Encoding")
	for _, v := range []struct{ ext, enc string }{{".br", "br"}, {".gz", "gzip"}} {
		cf, cfi := openRegular(root, name+v.ext)
		if cf == nil {
			continue
		}
		h.Set("Vary", "Accept-Encoding") // a compressed variant exists: the answer depends on the header
		if !acceptsEncoding(ae, v.enc) {
			cf.Close()
			continue
		}
		defer cf.Close()
		h.Set("Content-Encoding", v.enc)
		f, fi = cf, cfi
		break
	}
	if status != http.StatusOK {
		h.Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, f)
		}
		return true
	}
	http.ServeContent(w, r, "", fi.ModTime().Truncate(time.Second), f)
	return true
}

// securityHeaders sets the website's headers (as website/ops/nginx did), replacing the hub's API defaults.
func (st *site) securityHeaders(h http.Header, root *os.Root) {
	h.Set("Content-Security-Policy", st.policy(root))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	// Not no-referrer (the hub default): a form post must carry its Origin, which the waitlist checks for its 303.
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=(), interest-cohort=(), browsing-topics=()")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
}

// policy is the build's CSP (siteCSPFile), cached until a deploy replaces the file; the fallback when it is absent
// or not a plausible single-line policy.
func (st *site) policy(root *os.Root) string {
	f, fi := openRegular(root, siteCSPFile)
	if f == nil {
		return siteFallbackCSP
	}
	defer f.Close()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.cspKey != nil && os.SameFile(st.cspKey, fi) && st.cspKey.ModTime().Equal(fi.ModTime()) && st.cspKey.Size() == fi.Size() {
		return st.csp
	}
	csp := siteFallbackCSP
	if fi.Size() <= 32<<10 {
		var b bytes.Buffer
		if _, err := b.ReadFrom(f); err == nil {
			if v := strings.TrimSpace(b.String()); validCSP(v) {
				csp = v
			}
		}
	}
	st.cspKey, st.csp = fi, csp
	return csp
}

func validCSP(v string) bool {
	if v == "" || !strings.Contains(v, "default-src") {
		return false
	}
	for _, c := range v {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

// notFound answers the site's 404 page (with the site's headers), whatever file the path names; false when the site
// is off.
func (st *site) notFound(w http.ResponseWriter, r *http.Request) bool {
	root, err := os.OpenRoot(st.dir)
	if err != nil {
		return false
	}
	defer root.Close()
	if fi, err := root.Stat("index.html"); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	h := w.Header()
	st.securityHeaders(h, root)
	if !st.serveFile(w, r, root, "404.html", http.StatusNotFound, "no-store") {
		h.Set("Cache-Control", "no-store")
		http.Error(w, "404 page not found", http.StatusNotFound)
	}
	return true
}
