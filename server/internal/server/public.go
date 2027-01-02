// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/mail"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/store"
)

// windowLimiter is a sliding-window counter per key (client IP for the public endpoints).
type windowLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func newWindowLimiter() *windowLimiter { return &windowLimiter{hits: map[string][]time.Time{}} }

// allow records a hit for key unless it already made limit hits within window; it returns the seconds to wait.
func (l *windowLimiter) allow(key string, limit int, window time.Duration) (bool, int) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hits) > 50000 { // bound memory under a flood of distinct IPs without forgetting everyone's limits
		l.evictLocked(now)
	}
	q := l.hits[key]
	cut := 0
	for cut < len(q) && now.Sub(q[cut]) >= window {
		cut++
	}
	q = q[cut:]
	if len(q) >= limit {
		l.hits[key] = q
		return false, int((window-now.Sub(q[0]))/time.Second) + 1
	}
	l.hits[key] = append(q, now)
	return true, 0
}

// evictLocked drops keys idle for a day (longer than any window in use), then, if still too many, the keys whose
// last hit is oldest, down to 40000. A flood of new addresses thus sheds other flood entries first.
func (l *windowLimiter) evictLocked(now time.Time) {
	for k, q := range l.hits {
		if len(q) == 0 || now.Sub(q[len(q)-1]) > 24*time.Hour {
			delete(l.hits, k)
		}
	}
	if len(l.hits) <= 40000 {
		return
	}
	type kv struct {
		k    string
		last time.Time
	}
	all := make([]kv, 0, len(l.hits))
	for k, q := range l.hits {
		all = append(all, kv{k, q[len(q)-1]})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].last.Before(all[j].last) })
	for _, e := range all[:len(all)-40000] {
		delete(l.hits, e.k)
	}
}

// ipBucket is the rate-limit identity of a client address: the address itself for IPv4, its /64 for IPv6 (one
// host usually holds a whole /64).
func ipBucket(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil || a.Is4() || a.Is4In6() {
		return ip
	}
	p, err := a.Prefix(64)
	if err != nil {
		return ip
	}
	return p.String()
}

// publicResult is a registry result without private data (no submitter key names, ids, node addresses).
type publicResult struct {
	Model    string       `json:"model"`
	Version  string       `json:"version"`
	Device   publicDevice `json:"device"`
	Backend  string       `json:"backend"`
	Status   string       `json:"status"`
	P50MS    *float64     `json:"p50ms"`
	P95MS    *float64     `json:"p95ms"`
	Accuracy string       `json:"accuracy,omitempty"`
	Tweaks   string       `json:"tweaks,omitempty"`
	Notes    string       `json:"notes,omitempty"`
	Source   string       `json:"source"` // auto (measured by a node) | manual (curated)
	Date     string       `json:"date"`
}

type publicDevice struct {
	Name         string   `json:"name"`
	Manufacturer string   `json:"manufacturer"`
	Model        string   `json:"model"`
	SoC          string   `json:"soc"`
	OS           string   `json:"os"`
	RAMMB        int      `json:"ramMB"`
	Accelerators []string `json:"accelerators"`
	Notes        string   `json:"notes,omitempty"`
}

func pubDevice(d store.Device) publicDevice {
	return publicDevice{Name: d.Name, Manufacturer: d.Manufacturer, Model: d.Model, SoC: d.SoC, OS: d.OS, RAMMB: d.RAMMB, Accelerators: d.Accelerators, Notes: d.Notes}
}

// cors allows only the configured website origins. It reports false for a disallowed preflight (already answered).
func (s *Server) cors(w http.ResponseWriter, r *http.Request, methods string) bool {
	o := r.Header.Get("Origin")
	allowed := false
	for _, a := range s.cfg.Public.Origins {
		if o != "" && strings.EqualFold(o, a) {
			allowed = true
		}
	}
	w.Header().Add("Vary", "Origin")
	if allowed {
		w.Header().Set("Access-Control-Allow-Origin", o)
		w.Header().Set("Access-Control-Allow-Methods", methods+", OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Max-Age", "600")
	}
	if r.Method == http.MethodOptions {
		if !allowed {
			apierr.Write(w, apierr.Forbidden, "origin not allowed")
			return false
		}
		w.WriteHeader(http.StatusNoContent)
		return false
	}
	return true
}

// public serves /public/v1/*: no key, CORS for the website origins, per-IP rate limits.
//
//	GET  /public/v1/registry[?model=&device=&status=&backend=]   latest result per model/device/backend
//	GET  /public/v1/registry/devices
//	GET  /public/v1/registry/models
//	GET  /public/v1/registry/recipes   latest version of each recipe with "verified on N devices"
//	GET  /public/v1/registry/probes    anonymous device-class aggregate of node probes (k-anonymous, docs/DEVICE_PROBE.md)
//	POST /public/v1/estimate           "check my device": a probe → what it can run (nothing stored)
//	GET  /public/v1/market             models on the credits market: price ranges, device classes
//	POST /public/v1/waitlist  {"email","name"?,"company"?,"useCase"?,"consent":true,"website":""(honeypot)}
func (s *Server) public(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	ip := info(r).ip
	if path == "/public/registry" || strings.HasPrefix(path, "/public/registry/") || path == "/public/market" { // HTML, registry_public.go
		s.publicRegistryHTML(w, r, path)
		return
	}
	if path == "/public/v1/waitlist" {
		if !s.cors(w, r, "POST") {
			return
		}
		if r.Method != http.MethodPost {
			notAllowed(w, "POST", false)
			return
		}
		if !s.cfg.Public.WaitlistEnabled {
			apierr.Write(w, apierr.Gone, "the waitlist is closed") // nothing is stored; existing entries stay
			return
		}
		if ok, wait := s.pubLimit.allow("wl:"+ipBucket(ip), s.cfg.Public.WaitlistPerHour, time.Hour); !ok {
			apierr.RetryAfter(w, wait)
			apierr.Write(w, apierr.RateLimited, "too many sign-ups from this address; try again later")
			return
		}
		s.waitlist(w, r, ip)
		return
	}
	if path == "/public/v1/estimate" { // the website's "check my device" (probes.go; rate limited there)
		if !s.cors(w, r, "POST") {
			return
		}
		s.estimateAPI(w, r)
		return
	}
	if !strings.HasPrefix(path, "/public/v1/registry") && path != "/public/v1/market" {
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		return
	}
	if !s.cors(w, r, "GET") {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		notAllowed(w, "GET", false)
		return
	}
	if ok, wait := s.pubLimit.allow("reg:"+ipBucket(ip), s.cfg.Public.RegistryPerMinute, time.Minute); !ok {
		apierr.RetryAfter(w, wait)
		apierr.Write(w, apierr.RateLimited, "rate limit exceeded")
		return
	}
	var v any
	if pv, ok := s.publicRegistryJSON(w, path); ok {
		if pv == nil {
			return // error written
		}
		b, _ := json.Marshal(pv)
		writeCached(w, r, b, "application/json")
		return
	}
	switch path {
	case "/public/v1/registry":
		// Individual results are public only for the operator's own submissions (curated, seed, own nodes); other
		// owners' results appear only in the k-anonymous aggregates (/public/v1/registry/index).
		q := r.URL.Query()
		res, err := s.st.Results(store.Filter{Model: trunc(q.Get("model"), 64), Device: trunc(q.Get("device"), 64), Status: q.Get("status"),
			Backend: trunc(q.Get("backend"), 64), Latest: true, Limit: 2000, Owners: []int64{store.HomeOwner}})
		if err != nil {
			apierr.Write(w, apierr.BadRequest, err.Error())
			return
		}
		out := make([]publicResult, len(res))
		for i, x := range res {
			out[i] = publicResult{Model: x.Model, Version: x.Version, Device: pubDevice(x.Device), Backend: x.Backend, Status: x.Status,
				P50MS: x.P50MS, P95MS: x.P95MS, Accuracy: x.Accuracy, Tweaks: x.Tweaks, Notes: x.Notes, Source: x.Source, Date: x.Date.Format("2006-01-02")}
		}
		v = map[string]any{"results": out, "count": len(out)}
	case "/public/v1/registry/devices":
		ds, err := s.publicDevices()
		if err != nil {
			apierr.Write(w, apierr.Internal, "registry query failed")
			return
		}
		v = map[string]any{"devices": ds}
	case "/public/v1/market":
		if s.marketDisabled(w) {
			return
		}
		v = s.publicMarket()
		w.Header().Set("Cache-Control", "no-cache") // as /public/market
	case "/public/v1/registry/recipes":
		v = s.publicRecipes()
	case "/public/v1/registry/probes":
		v = s.probeAggregate()
	case "/public/v1/registry/models":
		ms, err := s.st.PublicModels() // the seed's catalogue and the operator's model versions only
		if err != nil {
			apierr.Write(w, apierr.Internal, "registry query failed")
			return
		}
		v = map[string]any{"models": ms}
	default:
		apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
		return
	}
	b, _ := json.Marshal(v)
	writeCached(w, r, b, "application/json")
}

type waitlistReq struct {
	Email   string `json:"email"`
	Name    string `json:"name"`
	Company string `json:"company"`
	UseCase string `json:"useCase"`
	Consent bool   `json:"consent"`
	Website string `json:"website"` // honeypot: real visitors never fill it
}

// waitlistThanks is the same answer for new, duplicate and honeypot sign-ups (no enumeration, no echo).
var waitlistThanks = map[string]any{"ok": true, "message": "Thanks, you are on the list."}

func (s *Server) waitlist(w http.ResponseWriter, r *http.Request, ip string) {
	body, ok := readBody(w, r, 8<<10, apierr.Write)
	if !ok {
		return
	}
	var req waitlistReq
	ct := r.Header.Get("Content-Type")
	form := strings.HasPrefix(ct, "application/x-www-form-urlencoded")
	if form { // a browser without JavaScript posted the website's form: answer with pages, not JSON
		w = &waitlistFormWriter{ResponseWriter: w, s: s, r: r}
	}
	if form {
		f, err := url.ParseQuery(string(body))
		if err != nil {
			apierr.Write(w, apierr.BadRequest, "malformed form")
			return
		}
		req = waitlistReq{Email: f.Get("email"), Name: f.Get("name"), Company: f.Get("company"), UseCase: f.Get("useCase"), Website: f.Get("website")}
		req.Consent = f.Get("consent") == "true" || f.Get("consent") == "on" || f.Get("consent") == "1"
	} else if err := json.Unmarshal(body, &req); err != nil {
		apierr.Write(w, apierr.BadRequest, "body must be a JSON object")
		return
	}
	if req.Website != "" {
		writeJSON(w, 202, waitlistThanks) // honeypot hit: look successful, store nothing
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 || !strings.Contains(email[strings.LastIndexByte(email, '@'):], ".") {
		apierr.Write(w, apierr.BadRequest, "email: a valid address is required")
		return
	}
	if !req.Consent {
		apierr.Write(w, apierr.BadRequest, "consent: must be true to join the waitlist")
		return
	}
	for _, f := range []struct {
		name, v string
		max     int
	}{{"name", req.Name, 100}, {"company", req.Company, 100}, {"useCase", req.UseCase, 1000}} {
		if utf8.RuneCountInString(f.v) > f.max || strings.ContainsAny(f.v, "\x00") {
			apierr.Write(w, apierr.BadRequest, f.name+": at most "+strconv.Itoa(f.max)+" characters")
			return
		}
	}
	if _, err := s.st.AddWaitlist(store.WaitlistEntry{Email: email, Name: strings.TrimSpace(req.Name), Company: strings.TrimSpace(req.Company),
		UseCase: strings.TrimSpace(req.UseCase), IP: s.storedIP(ip)}); err != nil {
		apierr.Write(w, apierr.Internal, "could not save the sign-up")
		return
	}
	writeJSON(w, 202, waitlistThanks)
}

// waitlistFormWriter turns the waitlist's JSON answers into what a browser without JavaScript can use: on success a
// 303 to the website's thank-you page (only for a configured website origin), otherwise a small HTML page.
type waitlistFormWriter struct {
	http.ResponseWriter
	s       *Server
	r       *http.Request
	status  int
	written bool
}

func (f *waitlistFormWriter) WriteHeader(code int) { f.status = code }

func (f *waitlistFormWriter) Write(b []byte) (int, error) {
	if f.written {
		return len(b), nil
	}
	f.written = true
	h := f.ResponseWriter.Header()
	h.Del("Content-Type")
	h.Del("Content-Length")
	ok := f.status == 0 || f.status/100 == 2
	if ok {
		if o := f.s.websiteOrigin(f.r); o != "" {
			h.Set("Location", o+"/waitlist/thanks/")
			f.ResponseWriter.WriteHeader(http.StatusSeeOther)
			return len(b), nil
		}
	}
	var msg string
	if ok {
		msg = "Thanks, you are on the list. We will email you when the beta opens."
	} else {
		var e struct {
			Error struct{ Message string } `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		msg = "That did not work: " + e.Error.Message + ". Go back and check the form."
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	if f.status == 0 {
		f.status = http.StatusOK
	}
	f.ResponseWriter.WriteHeader(f.status)
	_, err := io.WriteString(f.ResponseWriter, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Waitlist</title>`+
		`<body style="font:16px/1.5 system-ui,sans-serif;max-width:36rem;margin:15vh auto;padding:0 1rem"><p>`+html.EscapeString(msg)+`</p></body>`)
	return len(b), err
}

// websiteOrigin is the request's Origin (or Referer's origin) when it is one of the configured website origins.
func (s *Server) websiteOrigin(r *http.Request) string {
	o := r.Header.Get("Origin")
	if o == "" || o == "null" {
		if u, err := url.Parse(r.Header.Get("Referer")); err == nil && u.Host != "" {
			o = u.Scheme + "://" + u.Host
		}
	}
	for _, a := range s.cfg.Public.Origins {
		if o != "" && strings.EqualFold(o, a) {
			return strings.TrimRight(a, "/")
		}
	}
	return ""
}
