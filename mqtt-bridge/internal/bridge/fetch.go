// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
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
}

func newFetcher(allowHosts []string, max int64, timeout time.Duration) *fetcher {
	f := &fetcher{allow: map[string]bool{}, max: max, timeout: timeout}
	for _, h := range allowHosts {
		f.allow[strings.ToLower(h)] = true
	}
	f.http = &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		if !f.allowed(r.URL) {
			return errors.New("redirect to a host that is not allowed")
		}
		return nil
	}}
	return f
}

func (f *fetcher) allowed(u *url.URL) bool {
	if u.Scheme != "http" && u.Scheme != "https" || u.User != nil {
		return false
	}
	return f.allow[strings.ToLower(u.Host)] || f.allow[strings.ToLower(u.Hostname())]
}

// Get returns the body of an allowed URL, at most f.max bytes.
func (f *fetcher) Get(ctx context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || !f.allowed(u) {
		return nil, errorf(403, "url_not_allowed", "image URLs must be http(s) on an allowed host (fetch.allowHosts)")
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
