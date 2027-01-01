// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// fetcher downloads images (Frigate snapshots, {"url": …} requests) from an allow-list of hosts only,
// so a message on the broker cannot make the bridge reach arbitrary hosts (SSRF).
type fetcher struct {
	allow   map[string]bool // lower-case host or host:port
	max     int64
	timeout time.Duration
	http    *http.Client

	// On Frigate's host (any port) only these paths may be fetched: its internal API port serves every
	// camera's media and its configuration without authentication.
	frigateHost   string     // lower-case host name of frigate.url, "" when Frigate is off
	frigatePrefix []string   // path segments of frigate.url (a reverse proxy prefix); patterns apply below it
	frigatePaths  [][]string // path patterns split into segments; "*" is one id segment
	frigateList   string     // the patterns, for the error message
}

// defaultFrigatePaths is what the bridge itself fetches from Frigate (frigate.go snapshotURL); clips and the
// event or config JSON are not images. frigate.allowedPaths adds more.
var defaultFrigatePaths = []string{"/api/events/*/snapshot.jpg"}

// frigateQuery is the query the Frigate image endpoints take: each key once, a number as its value.
var (
	frigateQueryRe   = regexp.MustCompile(`^[a-z]+=[0-9]{1,5}(&[a-z]+=[0-9]{1,5})*$`)
	frigateQueryKeys = map[string]bool{"bbox": true, "crop": true, "timestamp": true, "h": true, "quality": true}
	pathSegmentRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

func newFetcher(allowHosts []string, max int64, timeout time.Duration, frigateURL string, frigatePaths []string) *fetcher {
	f := &fetcher{allow: map[string]bool{}, max: max, timeout: timeout}
	for _, h := range allowHosts {
		f.allow[strings.ToLower(h)] = true
	}
	if frigateURL != "" {
		if u, err := url.Parse(frigateURL); err == nil {
			f.frigateHost = hostName(u)
			f.allow[strings.ToLower(u.Host)] = true
			if p := strings.Trim(u.Path, "/"); p != "" {
				f.frigatePrefix = strings.Split(p, "/")
			}
		}
		ps := append(append([]string(nil), defaultFrigatePaths...), frigatePaths...)
		prefix := ""
		if len(f.frigatePrefix) > 0 {
			prefix = "/" + strings.Join(f.frigatePrefix, "/")
		}
		var list []string
		for _, p := range ps {
			f.frigatePaths = append(f.frigatePaths, strings.Split(strings.TrimPrefix(p, "/"), "/"))
			list = append(list, prefix+p)
		}
		f.frigateList = strings.Join(list, ", ")
	}
	f.http = &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		if f.check(r.URL) != nil {
			return errors.New("redirect to a host or path that is not allowed")
		}
		return nil
	}}
	return f
}

func hostName(u *url.URL) string { return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".") }

// check returns why u may not be fetched, or nil.
func (f *fetcher) check(u *url.URL) *apiError {
	if u.Scheme != "http" && u.Scheme != "https" || u.User != nil || u.Opaque != "" ||
		!f.allow[strings.ToLower(u.Host)] && !f.allow[strings.ToLower(u.Hostname())] {
		return errorf(403, "url_not_allowed", "image URLs must be http(s) on an allowed host (fetch.allowHosts)")
	}
	if f.frigateHost != "" && hostName(u) == f.frigateHost && !f.frigatePathOK(u) {
		return errorf(403, "url_not_allowed", "on the Frigate host only these paths may be fetched: %s (frigate.allowedPaths adds more)", f.frigateList)
	}
	return nil
}

// frigatePathOK matches the parsed path segment by segment against the allowed patterns. Any percent-encoding
// in the path (encoded slashes or dots, double encoding), empty, "." and ".." segments and any query other
// than frigateQuery are refused, so what Frigate receives is exactly what was matched.
func (f *fetcher) frigatePathOK(u *url.URL) bool {
	if u.RawPath != "" || strings.ContainsAny(u.Path, "%\\") || !strings.HasPrefix(u.Path, "/") {
		return false
	}
	if q := u.RawQuery; q != "" {
		if !frigateQueryRe.MatchString(q) {
			return false
		}
		seen := map[string]bool{}
		for _, kv := range strings.Split(q, "&") {
			k, _, _ := strings.Cut(kv, "=")
			if !frigateQueryKeys[k] || seen[k] {
				return false
			}
			seen[k] = true
		}
	}
	segs := strings.Split(u.Path[1:], "/")
	for _, s := range segs {
		if s == "." || s == ".." || !pathSegmentRe.MatchString(s) {
			return false
		}
	}
	if len(segs) < len(f.frigatePrefix) || !slices.Equal(segs[:len(f.frigatePrefix)], f.frigatePrefix) {
		return false
	}
	segs = segs[len(f.frigatePrefix):]
	for _, p := range f.frigatePaths {
		if len(p) == len(segs) && segmentsMatch(p, segs) {
			return true
		}
	}
	return false
}

func segmentsMatch(pattern, segs []string) bool {
	for i, p := range pattern {
		if p == "*" {
			if !idRe.MatchString(segs[i]) {
				return false
			}
		} else if p != segs[i] {
			return false
		}
	}
	return true
}

// Get returns the body of an allowed URL, at most f.max bytes.
func (f *fetcher) Get(ctx context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errorf(403, "url_not_allowed", "image URLs must be http(s) on an allowed host (fetch.allowHosts)")
	}
	if ae := f.check(u); ae != nil {
		return nil, ae
	}
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errorf(400, "bad_request", "bad image URL")
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, errorf(502, "fetch_failed", "fetching the image: %s", scrubErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		code := "fetch_failed"
		if resp.StatusCode == http.StatusNotFound {
			code = "image_not_found"
		}
		return nil, errorf(502, code, "fetching the image: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > f.max {
		return nil, tooLarge(f.max)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, f.max+1))
	if err != nil {
		return nil, errorf(502, "fetch_failed", "reading the image: %v", err)
	}
	if int64(len(b)) > f.max {
		return nil, tooLarge(f.max)
	}
	if len(b) == 0 {
		return nil, errorf(502, "fetch_failed", "empty image")
	}
	return b, nil
}

func tooLarge(max int64) *apiError {
	return errorf(413, "payload_too_large", "image larger than %d KB (limits.maxPayloadKB)", max/1024)
}

// dedupe remembers ids for a while, so a redelivered request (QoS 1) or a Frigate event's later
// "update"/"end" messages run the model only once.
type dedupe struct {
	mu   sync.Mutex
	ttl  time.Duration
	max  int
	seen map[string]time.Time
	now  func() time.Time
}

func newDedupe(ttl time.Duration, max int) *dedupe {
	return &dedupe{ttl: ttl, max: max, seen: map[string]time.Time{}, now: time.Now}
}

// First reports whether key is new, and remembers it.
func (d *dedupe) First(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if t, ok := d.seen[key]; ok && now.Sub(t) < d.ttl {
		return false
	}
	if len(d.seen) >= d.max {
		for k, t := range d.seen {
			if now.Sub(t) >= d.ttl {
				delete(d.seen, k)
			}
		}
		for k := range d.seen { // still full: forget arbitrary entries
			if len(d.seen) < d.max {
				break
			}
			delete(d.seen, k)
		}
	}
	d.seen[key] = now
	return true
}

// Forget drops a key (a job that was refused before running may be retried with the same id).
func (d *dedupe) Forget(key string) {
	d.mu.Lock()
	delete(d.seen, key)
	d.mu.Unlock()
}

// limiter spaces hub calls to at most n per minute (n ≤ 0: unlimited); Wait blocks a worker, which in turn
// fills the queue, which turns new requests away with "busy": that is the bridge's backpressure.
type limiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

func newLimiter(perMinute int) *limiter {
	l := &limiter{}
	if perMinute > 0 {
		l.interval = time.Minute / time.Duration(perMinute)
	}
	return l
}

func (l *limiter) Wait(ctx context.Context) error {
	if l.interval == 0 {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	// Allow a burst of up to 5 calls after a quiet period.
	if floor := now.Add(-5 * l.interval); l.next.Before(floor) {
		l.next = floor
	}
	at := l.next
	l.next = l.next.Add(l.interval)
	l.mu.Unlock()
	if d := time.Until(at); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return nil
}
