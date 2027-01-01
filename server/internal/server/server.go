// SPDX-License-Identifier: Apache-2.0

// Package server is the hub's HTTP layer: the phone-hub-compatible native API (/v1), the OpenAI-compatible API
// (/openai/v1), the node endpoints, the admin JSON API, the /admin dashboard and the probes. Every request is
// authenticated (except /livez, /readyz, /healthz, the dashboard login and the read-only/waitlist /public/v1
// endpoints for the product website), rate limited, logged and audited.
package server

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/clientip"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/jsonobj"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/packages"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/releases"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/seed"
)

// Build identifies the binary.
type Build struct {
	Version, Commit string
}

// Server is the assembled hub.
type Server struct {
	aliases nodeAliases // alias.go: the secret of the opaque names other accounts know nodes by
	cfg     config.Config
	build   Build
	st      *store.Store
	auth    *auth.Authenticator
	nodes   *nodes.Manager
	ips     *clientip.Resolver
	metrics *Metrics
	dash    *dashboard
	acct    *accounts // self-service accounts (account.go)
	started time.Time

	ctx      context.Context // hub lifetime (WebSocket sessions)
	cancel   context.CancelFunc
	bg       sync.WaitGroup // background loops; Stop waits for them so the store can be closed safely
	draining atomic.Bool

	upstream map[string]*http.Client // provider name → client
	pubLimit *windowLimiter          // per-IP limits of /public/v1 and /v1/nodes/pair
	regCache registryCache           // the built public benchmark registry (registry_public.go)

	keys        *signing.Keyring             // trusted publisher keys (recipes, package manifests)
	built       atomic.Bool                  // New has finished (stores and seed recipes are in place); set once in New
	cfgKeys     map[string]ed25519.PublicKey // configured publisher keys; s.keys is the effective set (revoked.go)
	trust       trustStatus
	trustMu     sync.Mutex      // one refreshTrust at a time
	revs        revocationState // signed revocation lists (revocations.go)
	pkgs        *packages.Store // nil when the package directory cannot be used
	rels        *releases.Store // node installs and updates (releases.go); nil when unusable
	recipeCache recipeCache
	recipeRetry time.Duration // the first wait before unreadable recipes are read again for a node (recipes.go)
	certOnce    sync.Once
	certSum     string
	tickets     ticketIssuer                     // direct-connection ticket keys
	mcache      marketCache                      // marketplace lookups
	alerts      *alerter                         // budget alerts (alerts.go)
	events      *eventer                         // the event outbox and its signed webhook (events.go)
	ledger      creditLedger                     // the credits ledger (credits_iface.go); the store unless a test sets a fake
	ledgerMu    sync.RWMutex                     // guards ledger: background loops read it while a test swaps it
	sameNetHook func(clientIP, node string) bool // tests: replaces the same-network rule (credits_market.go)
	prices      priceBook                        // pushed price tables (credits_prices.go)

	// sealed requests per key (sealed.go)
	sealedLimit sealedLimiter

	site *site // the static website for non-API paths (site.go); nil when web.siteDir is empty

	proxyHint proxyHint // the trusted-proxy setting looks wrong (proxyhint.go)
}

// New wires a server. The store must already be open and seeded.
func New(cfg config.Config, st *store.Store, build Build) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{cfg: cfg, build: build, st: st, started: time.Now(), ctx: ctx, cancel: cancel,
		auth:    auth.New(st, cfg.KeyPepper, cfg.AdminKey, cfg.DefaultRatePerMinute),
		ips:     clientip.New(cfg.TrustedPrefixes, cfg.CloudflareNetworks),
		metrics: NewMetrics(),
		nodes: nodes.NewManager(nodes.Config{HubName: cfg.Name, MaxInFlight: cfg.Nodes.MaxInFlight,
			Offline: time.Duration(cfg.Nodes.OfflineSec) * time.Second, MaxNodes: cfg.Nodes.MaxNodes, QueueWait: 10 * time.Second, LAN: lanEndpoints(cfg), LogIP: logIP(cfg)}),
		upstream: map[string]*http.Client{},
		pubLimit: newWindowLimiter(),

		recipeRetry: 30 * time.Second,
	}
	s.ledger, s.prices = st, st // credits_iface.go
	s.initProxyHint()
	ops := make([]auth.OperatorKey, 0, len(cfg.OperatorKeys))
	for _, k := range cfg.OperatorKeys {
		ops = append(ops, auth.OperatorKey{Name: k.Name, Key: k.Key, Scopes: k.Scopes})
	}
	s.auth.SetOperatorKeys(ops)
	s.nodes.OnBenchmark = s.ingestBenchmark
	s.nodes.OnRun = s.metrics.Forwarded
	s.nodes.Reserved = func(id string) bool { _, ok := cfg.OpenAI.Models[id]; return ok } // nodes cannot shadow cloud aliases
	s.nodes.OnWelcome = s.onWelcome
	s.nodes.Blocked = s.modelRevoked             // revocations.go: never routed to
	s.nodes.Revocations = s.revocationsPublished // welcome "revocations": nodes fail closed for other owners
	s.nodes.OnRecipeStatus = s.ingestRecipeStatus
	s.nodes.OnProbe = s.ingestProbe
	s.nodes.OnDirectUsage = s.ingestDirectUsage
	s.nodes.OnDeviceKey = s.ingestDeviceKey // export.go: the device key clients pin, kept for exports
	s.nodes.TicketKeys = s.ticketKeys
	s.nodes.SealAlias = s.nodeAlias // alias.go
	s.nodes.PerBuyerCache, s.nodes.PerBuyerTimeout = cfg.Market.PerBuyerCache, time.Duration(cfg.Market.PerBuyerTimeoutMS)*time.Millisecond
	s.nodes.OnSeen = func(id int64, t time.Time) {
		if err := s.st.KeySeen(id, t); err != nil {
			slog.Warn("node last seen not saved", "key", id, "err", err)
		}
	}
	if err := s.loadTicketKeys(); err != nil {
		slog.Error("ticket keys unavailable; direct connections answer relay only", "err", err)
	}
	configured := signing.NewKeyring(cfg.PublisherKeys...)
	if k, err := signing.ParsePublic(seed.DevPublisherKey); err == nil && cfg.Trust.DevKey {
		slog.Warn("trusting the DEV publisher key (trust.devKey / AIGW_TRUST_DEV_KEY=true): development only", "keyId", configured.Add(k))
	}
	s.cfgKeys = configured.Keys()
	s.keys = signing.NewKeyring() // the effective set: configured keys and the trust chain
	s.refreshTrust()
	s.refreshRevocations() // also when the trust chain could not be read (revocations.go)
	dir := cfg.Packages.Dir
	if dir == "" {
		dir = filepath.Join(cfg.DataDir, "packages")
	}
	var err error
	if s.pkgs, err = packages.New(dir, s.keys, int64(cfg.Packages.MaxUploadMB)<<20); err != nil {
		slog.Error("package store unavailable", "dir", dir, "err", err)
	}
	rdir := cfg.Releases.Dir
	if rdir == "" {
		rdir = filepath.Join(cfg.DataDir, "releases")
	}
	if s.rels, err = releases.New(rdir, s.keys, int64(cfg.Releases.MaxFileMB)<<20, int64(cfg.Releases.MaxTotalMB)<<20); err != nil {
		slog.Error("release store unavailable", "dir", rdir, "err", err)
		s.rels = nil
	}
	s.seedRecipes()
	s.built.Store(true)
	s.closeRevokedProvision() // provision.go: requests revoked while the hub was down
	for _, p := range cfg.OpenAI.Providers {
		s.upstream[p.Name] = upstreamClient(p)
	}
	s.dash = newDashboard(s)
	s.acct = newAccounts(s)
	s.site = newSite(cfg.Web.SiteDir)
	// before the first background loop: the loops use them
	s.alerts = newAlerter(s)
	st.BudgetHook = s.alerts.enqueue
	s.events = newEventer(s)
	s.goBG(func() {
		s.nodes.StartRevalidation(ctx, time.Duration(cfg.Nodes.RevalidateSec)*time.Second, s.keyActive)
	})
	s.goBG(func() { s.pruneTickets(ctx) })
	s.goBG(func() { s.pruneLoop(ctx) })
	s.goBG(func() { s.expireHolds(ctx) })
	s.goBG(func() { s.alerts.run(ctx) })  // budget alerts (alerts.go)
	s.goBG(func() { s.events.run(ctx) })  // events and webhooks (events.go)
	s.goBG(func() { s.creditsLoop(ctx) }) // pending earnings (credits_ledger.go)
	return s
}

// Nodes exposes the node manager (tests).
func (s *Server) Nodes() *nodes.Manager { return s.nodes }

// Auth exposes the authenticator (tests).
func (s *Server) Auth() *auth.Authenticator { return s.auth }

// stopWait bounds what Stop does after the grace period. A container is killed 30 s after SIGTERM and the grace is
// 25 s by default, so this leaves the store time to write what it still holds.
const stopWait = 3 * time.Second

// Stop ends the hub so that running requests finish and the store can be closed when it returns: /readyz fails and
// servers (this hub's listeners) take no more connections, running requests get up to grace, then the nodes are
// disconnected (requests that still wait for one fail), and last the background loops end. A request that waits for
// something else, such as a provider, and outlives the grace is logged and still running.
func (s *Server) Stop(grace time.Duration, servers ...*http.Server) {
	s.draining.Store(true)
	shutdown(grace, servers)
	end := time.Now().Add(stopWait)
	s.nodes.CloseAll(protocol.CloseHubStops, "hub shutting down")
	if !s.nodes.WaitSessions(2 * time.Second) {
		slog.Warn("a node did not answer the close")
	}
	shutdown(500*time.Millisecond, servers) // requests that ended with their node are still being answered and recorded
	s.cancel()
	done := make(chan struct{})
	go func() {
		s.nodes.WaitSessions(time.Until(end)) // cancel also ended the ones that did not answer
		s.bg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Until(end)):
		slog.Warn("background work did not end in time")
	}
}

// Drain is Stop for a hub whose listeners are not its own (tests).
func (s *Server) Drain() { s.Stop(0) }

// shutdown closes the listeners of servers and waits up to d for their running requests.
func shutdown(d time.Duration, servers []*http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Go(func() {
			if err := srv.Shutdown(ctx); err != nil {
				slog.Warn("requests still running", "waited", d.String(), "err", err)
			}
		})
	}
	wg.Wait()
}

// pruneLoop applies the retention at the start and every 6 hours.
func (s *Server) pruneLoop(ctx context.Context) {
	tick := time.NewTicker(6 * time.Hour)
	defer tick.Stop()
	for {
		s.pruneOld(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// pruneOld deletes audit rows, daily usage and account events older than the audit settings keep them, and what
// sign-ins leave behind after signinDays.
func (s *Server) pruneOld(now time.Time) {
	a := s.cfg.Audit
	report := func(what string, days int, n int64, err error) {
		if err != nil {
			slog.Error(what+" not pruned", "retentionDays", days, "err", err)
		} else if n > 0 {
			slog.Info(what+" pruned", "rows", n, "retentionDays", days)
		}
	}
	n, err := s.st.PruneAudit(a.RetentionDays)
	report("audit", a.RetentionDays, n, err)
	n, err = s.st.PruneUsage(a.UsageDays, now)
	report("daily usage", a.UsageDays, n, err)
	n, err = s.st.PruneAccountEvents(a.AccountEventsDays, now)
	report("account events", a.AccountEventsDays, n, err)
	n, err = s.st.PruneSignins(signinDays, accountIdle, now)
	report("old sign-ins and codes", signinDays, n, err)
	s.dash.forgetFails(now)
}

// goBG runs f as a background loop that Stop waits for.
func (s *Server) goBG(f func()) {
	s.bg.Add(1)
	go func() { defer s.bg.Done(); f() }()
}

// reqInfo collects what the audit entry needs while a request is handled.
type reqInfo struct {
	id        string
	ip        string
	https     bool
	principal *auth.Principal
	model     string
	node      string
	bytesIn   int64
	inference bool
	source    string         // audit source ("" relay, store.SourceTicket for a route call that issued tickets)
	tickets   int            // tickets a route call issued
	pref      string         // per-call routing preference override (X-Routing, /v1/route "preference")
	maxPrice  *credits.Micro // per-call price ceiling (X-Max-Price, /v1/route "maxPrice")
	lan       bool           // the client reached the hub over the LAN (clientip.Info.LAN; local.go)
	path      string         // how the request was served (protocol.Path*), "" when it ran nowhere
	missing   []string       // a local-only refusal: what was missing (X-AIGW-Path-Missing)
	timeout   time.Duration  // the run's timeout when not timeouts.requestSec (chat)
	// estimate, if set, is the usage to count when the node reported none or the run ended midway (chat.go);
	// obj is the node's answer (nil when the run failed).
	estimate func(obj *jsonobj.Object) *protocol.Usage
	begun    bool   // text of a streamed answer went to the caller
	sealedTo string // a sealed request: the only node that holds its job key (sealed.go)
	// shown maps another account's node this request may run on to the alias its answer names it by (alias.go).
	shown map[string]string
	// class is the size class of a sealed run, or of the one a key list is for ("" = small); sealedRun: the run itself,
	// which pays at most what its key was told (shown.go)
	class     credits.SizeClass
	sealedRun bool
	// tokenFloor: the least a successful run counts against token limits (sealed text runs: the hub cannot read them)
	tokenFloor int64
	failed     int  // the error status of a stream that had already begun with 200: what the audit and the metrics record
	site       bool // served by the static website (site.go): not audited
}

type ctxKey struct{}

// adminFrom reports whether the admin key and operator keys may be used from client address ip (admin.allowFrom).
func (s *Server) adminFrom(ip string) bool {
	allow := s.cfg.Admin.AllowPrefixes
	if len(allow) == 0 {
		return true
	}
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range allow {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func info(r *http.Request) *reqInfo {
	if ri, ok := r.Context().Value(ctxKey{}).(*reqInfo); ok {
		return ri
	}
	return &reqInfo{}
}

// Handler is the public listener's handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/livez", s.livez)
	mux.HandleFunc("/readyz", s.readyz)
	mux.HandleFunc("/healthz", s.healthz)
	mux.Handle("/admin", s.dash.handler())
	mux.Handle("/admin/", s.dash.handler())
	mux.Handle("/account", s.acct.handler())
	mux.Handle("/account/", s.acct.handler())
	mux.HandleFunc("/public/", s.public)
	s.releaseRoutes(mux, false)
	mux.HandleFunc("/", s.fallback) // the API, or the static website (web.siteDir, site.go) for non-API paths
	return s.wrap(s.siteOnly(mux))  // site-only hosts get the website and its public endpoints only (sitehost.go)
}

// LANHandler is the LAN listener's handler (lan.listen): only the health checks, the pairing endpoints and the
// paths a node key may use (the hub link, packages, recipes, …), so the LAN port is no second way into the
// dashboard or the client API. Pairing is served here because it is the one TLS endpoint whose certificate is
// the fingerprint a node found over mDNS and the user confirmed: pairing pinned to it binds that confirmation to
// the connection. Nothing proxies the LAN listener, so it ignores X-Forwarded-For / CF-Connecting-IP and takes the
// TCP peer as the client (no spoofed addresses in the per-IP limits and the audit log), and pairing through it
// has a global cap on top of the per-IP one.
func (s *Server) LANHandler() http.Handler {
	if s.cfg.Hosted { // no LAN listener in hosted mode (config refuses one); serve nothing should one be wired up
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apierr.Write(w, apierr.NotFound, "this hub runs in hosted mode and has no LAN listener")
		})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/livez", s.livez)
	mux.HandleFunc("/readyz", s.readyz)
	mux.HandleFunc("/healthz", s.healthz)
	s.releaseRoutes(mux, true) // installs and updates for nodes on the LAN (public, read-only)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimSuffix(r.URL.Path, "/")
		if lim, ok := lanPairingCaps[p]; ok {
			if ok, wait := s.pubLimit.allow("lan:"+p, lim, 10*time.Minute); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(wait))
				apierr.Write(w, apierr.RateLimited, "too many pairing attempts on the LAN listener; try again later")
				return
			}
		} else if !nodePath(r.URL.Path) {
			apierr.Write(w, apierr.NotFound, "the LAN listener serves only node endpoints")
			return
		}
		s.api(w, r)
	})
	return s.wrapWith(mux, lanIPs)
}

// lanPairingCaps are the pairing endpoints the LAN listener serves, with their global limit per 10 minutes
// (all clients together; each client also has the usual per-IP limit). The device-flow poll is generous: a
// waiting device polls every 5 s.
var lanPairingCaps = map[string]int{"/v1/nodes/pair": 30, "/v1/nodes/pair/device": 30, "/v1/nodes/pair/device/token": 1200}

// lanIPs resolves LAN listener clients: no trusted proxies, so the TCP peer address and r.TLS only.
var lanIPs = clientip.New(nil, nil)

// SetLANURLs replaces the advertised LAN endpoints (main.go, after detecting the hub's addresses) with urls and the
// pin lanEndpoints would use.
func (s *Server) SetLANURLs(urls []string) {
	c := s.cfg
	c.LAN.URLs = urls
	s.nodes.SetLAN(lanEndpoints(c))
}

// LANEndpoints are the LAN endpoints welcomes currently advertise.
func (s *Server) LANEndpoints() []protocol.LANEndpoint { return s.nodes.LAN() }

// lanEndpoints is what welcomes advertise: lan.urls with lan.certSha256 (main.go fills it from the LAN
// listener's certificate), else the main listener's own certificate pin.
func lanEndpoints(cfg config.Config) []protocol.LANEndpoint {
	pin := cfg.LAN.CertSha256
	if pin == "" && cfg.LAN.ListenerOff() && cfg.TLS.Cert != "" {
		pin = certFileSHA256(cfg.TLS.Cert)
	}
	var out []protocol.LANEndpoint
	for _, u := range cfg.LAN.URLs {
		out = append(out, protocol.LANEndpoint{URL: u, CertSha256: pin})
	}
	return out
}

// MetricsHandler serves /metrics without authentication, for the separate (never published) metrics listener.
func (s *Server) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) { s.writeMetrics(w) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		apierr.Write(w, apierr.NotFound, "only /metrics is served here")
	})
	return mux
}

var quietPaths = map[string]bool{"/livez": true, "/readyz": true, "/healthz": true}

// wrap adds request ids, client IP resolution, panic recovery, security headers, logging, metrics and auditing.
func (s *Server) wrap(next http.Handler) http.Handler { return s.wrapWith(next, s.ips) }

// wrapWith is wrap with a given client IP resolver.
func (s *Server) wrapWith(next http.Handler, ips *clientip.Resolver) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ci := ips.Resolve(r)
		if ips == s.ips {
			s.noteForwarded(r, ci)
		}
		// Hosted mode never treats a client as on the owner's LAN: the people it serves are not on the operator's
		// network, so a private address there only means a path around the public front.
		ri := &reqInfo{id: requestID(r.Header.Get("X-Request-ID")), ip: ci.IP, https: ci.HTTPS, lan: ci.LAN && !s.cfg.Hosted}
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, ri))
		sw := &statusWriter{ResponseWriter: w}
		h := w.Header()
		h.Set("X-Request-ID", ri.id)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if ci.HTTPS && strings.HasPrefix(s.cfg.PublicBase, "https://") {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				slog.Error("panic", "err", p, "path", r.URL.Path, "requestId", ri.id)
				if sw.status == 0 {
					apierr.Write(sw, apierr.Internal, "internal error")
				}
				ri.failed = apierr.Internal.Status // also when the answer had begun with 200
			}
			s.finish(r, sw, ri, start)
		}()
		next.ServeHTTP(sw, r)
	})
}

func (s *Server) finish(r *http.Request, sw *statusWriter, ri *reqInfo, start time.Time) {
	if sw.status == 0 {
		sw.status = http.StatusOK
	}
	if ri.failed != 0 {
		sw.status = ri.failed
	}
	ms := time.Since(start).Milliseconds()
	path := r.URL.Path
	if quietPaths[path] || strings.HasPrefix(path, "/admin/static/") || ri.site {
		return
	}
	key, owner := "", int64(0)
	if ri.principal != nil {
		key, owner = ri.principal.Name, ri.principal.Owner
	}
	s.metrics.Request(ri.model, sw.status)
	if ri.inference && sw.status == 200 {
		s.metrics.Duration(ri.model, time.Since(start).Seconds())
	}
	if len(path) > 120 {
		path = path[:120] + "…"
	}
	if ri.principal != nil {
		s.auth.AddBytes(ri.principal, ri.bytesIn+sw.bytes) // the account's monthly relayed-bytes cap (auth/caps.go)
	}
	ip := s.storedIP(ri.ip) // hosted mode: /24 or /48 (hosted.go)
	s.st.Record(store.Entry{Time: start.UTC(), Key: key, IP: ip, Method: r.Method, Endpoint: path, Model: ri.model, Node: ri.node,
		Status: sw.status, MS: ms, BytesIn: ri.bytesIn, BytesOut: sw.bytes, RequestID: ri.id, Source: ri.source, Tickets: ri.tickets, Path: ri.path, Owner: owner})
	lvl := slog.LevelInfo
	if sw.status >= 500 {
		lvl = slog.LevelWarn
	}
	slog.Log(r.Context(), lvl, "request", "method", r.Method, "path", path, "status", sw.status, "ms", ms, "ip", ip,
		"key", key, "model", ri.model, "node", ri.node, "bytesIn", ri.bytesIn, "bytesOut", sw.bytes, "requestId", ri.id, "route", ri.path)
}

func requestID(given string) string {
	if n := len(given); n >= 8 && n <= 64 {
		ok := true
		for _, c := range given {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
				ok = false
				break
			}
		}
		if ok {
			return given
		}
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking not supported")
	}
	w.status = http.StatusSwitchingProtocols
	return hj.Hijack()
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		apierr.Write(w, apierr.Internal, "encoding failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func (s *Server) livez(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if s.draining.Load() {
		apierr.Write(w, apierr.Unavailable, "shutting down")
		return
	}
	if err := s.st.Ping(ctx); err != nil {
		apierr.Write(w, apierr.Unavailable, "database unavailable")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// healthz reports the build so deploy scripts can verify which commit is live.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"ok": !s.draining.Load(), "name": s.cfg.Name, "version": s.build.Version, "commit": s.build.Commit,
		"uptimeSec": int(time.Since(s.started).Seconds())})
}

// ingestBenchmark files a node's benchmark frame in the compatibility registry.
func (s *Server) ingestBenchmark(n *nodes.Node, b protocol.Benchmark) {
	if n.Pending() {
		slog.Info("benchmark ignored: node awaits approval", "node", n.Name)
		return
	}
	d := store.Device{Manufacturer: n.Device.Manufacturer, Model: n.Device.Model, SoC: n.Device.SoC, OS: n.Device.OS,
		RAMMB: n.Device.RAMMB, Accelerators: n.Device.Accelerators}
	if pd, ok := s.probedDevice(n.Name, d); ok { // the probe's fingerprint wins over self-reported hello facts
		d = pd
	}
	if d.Manufacturer == "" || d.Model == "" {
		slog.Warn("benchmark ignored: node sent no device manufacturer/model in hello", "node", n.Name)
		return
	}
	if len(b.Results) > 256 {
		b.Results = b.Results[:256]
	}
	owner, ok := s.keyOwner(n.KeyID) // any paired node, of any owner, feeds the registry (k-anonymous when public)
	if !ok {
		slog.Warn("benchmark ignored: node key not found", "node", n.Name)
		return
	}
	filed := 0
	for _, br := range b.Results {
		_, err := s.st.AddResult(store.Result{Model: br.Model, Version: br.Version, Device: d, Backend: br.Backend, Status: br.Status,
			P50MS: br.P50MS, P95MS: br.P95MS, Notes: br.Notes, Accuracy: br.Accuracy, Tweaks: br.Tweaks, Source: "auto", SubmittedBy: n.Name,
			Owner: owner, Via: store.ViaFrame, KeyID: n.KeyID})
		if err != nil {
			slog.Warn("benchmark result rejected", "node", n.Name, "model", br.Model, "err", err)
			continue
		}
		filed++
	}
	slog.Info("benchmark ingested", "node", n.Name, "results", filed)
}
