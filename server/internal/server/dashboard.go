// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

//go:embed web/templates/*.html web/static/* web/account/*.html
var webFS embed.FS

const (
	sessionCookie = "aigw_session"
	loginCookie   = "aigw_login"
)

// multipartKey carries the multipart reader of a dashboard upload (positioned after its csrf part).
type multipartKey struct{}

func multipartOf(r *http.Request) *multipart.Reader {
	mr, _ := r.Context().Value(multipartKey{}).(*multipart.Reader)
	return mr
}

type session struct {
	csrf string
	exp  time.Time
}

// dashboard is the server-rendered /admin UI. Login with the admin key creates a random session id (memory only)
// in a Secure (cookies.go), HttpOnly, SameSite=Strict cookie scoped to /admin; every form carries the session's
// CSRF token, and changes with a foreign Origin are refused (changes.go).
type dashboard struct {
	s     *Server
	pages map[string]*template.Template

	mu       sync.Mutex
	sessions map[string]*session
	fails    map[string][]time.Time // login failures per ipBucket
}

func newDashboard(s *Server) *dashboard {
	d := &dashboard{s: s, pages: map[string]*template.Template{}, sessions: map[string]*session{}, fails: map[string][]time.Time{}}
	funcs := template.FuncMap{
		"asset": func(name string) string { return assetURL("/admin/static/", name) },
		"ago":   ago,
		"ms":    fmtMS,
		"join":  strings.Join,
		"bytes": fmtBytes,
		"mib":   mib,
		"dict":  tmplDict,
		"lower": strings.ToLower,
		"date":  func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") + " UTC" },
		"dateptr": func(t *time.Time) string {
			if t == nil {
				return "never"
			}
			return ago(*t)
		},
		"add": func(a, b int) int { return a + b },
		// keyfp is a node's device key as the node prints it (groups of four), for comparing by eye.
		"keyfp": func(k *sealing.JobKey) string {
			if k == nil {
				return ""
			}
			return sealing.Short(k.Fingerprint())
		},
		"latency": func(m map[string]float64, id string) string {
			v, ok := m[id]
			if !ok {
				return "–"
			}
			return fmtMS(&v)
		},
	}
	layout := template.Must(template.New("layout.html").Funcs(funcs).ParseFS(webFS, "web/templates/layout.html"))
	names, _ := fs.Glob(webFS, "web/templates/*.html")
	for _, n := range names {
		base := strings.TrimSuffix(strings.TrimPrefix(n, "web/templates/"), ".html")
		if base == "layout" {
			continue
		}
		d.pages[base] = template.Must(template.Must(layout.Clone()).ParseFS(webFS, n))
	}
	return d
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < 0:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%d s ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return t.UTC().Format("2006-01-02")
}

func fmtMS(p *float64) string {
	if p == nil {
		return "–"
	}
	v := *p
	switch {
	case v >= 1000:
		return fmt.Sprintf("%.2f s", v/1000)
	case v >= 10:
		return fmt.Sprintf("%.0f ms", v)
	}
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64) + " ms"
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func randomToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (d *dashboard) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Frame-Options", "DENY")
		if !d.s.adminFrom(info(r).ip) { // admin.allowFrom: the dashboard does not exist from elsewhere
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/admin/static/") {
			serveAsset(w, r, strings.TrimPrefix(r.URL.Path, "/admin/static/"))
			return
		}
		h.Set("Cache-Control", "no-store")
		if changes(r) && !sentFrom(r, false, r.Host, urlHost(d.s.cfg.PublicBase)) {
			http.Error(w, "cross-origin form post refused", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/admin/login" {
			d.login(w, r)
			return
		}
		sess := d.session(r)
		if sess == nil {
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}
		info(r).principal = &auth.Principal{Name: "admin", Kind: auth.KindAdmin}
		if changes(r) {
			if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct == "multipart/form-data" {
				// Uploads are streamed, never buffered: the csrf field must be the form's first part.
				mr, err := r.MultipartReader()
				var tok []byte
				if err == nil {
					var part *multipart.Part
					if part, err = mr.NextPart(); err == nil && part.FormName() == "csrf" {
						tok, _ = io.ReadAll(io.LimitReader(part, 128))
					}
				}
				if err != nil || !tokenOK(string(tok), sess.csrf) {
					http.Error(w, "invalid or missing CSRF token; reload the page", http.StatusForbidden)
					return
				}
				r = r.WithContext(context.WithValue(r.Context(), multipartKey{}, mr))
			} else if err := r.ParseForm(); err != nil || !tokenOK(sentToken(r), sess.csrf) {
				http.Error(w, "invalid or missing CSRF token; reload the page", http.StatusForbidden)
				return
			}
		}
		d.route(w, r, sess)
	})
}

func (d *dashboard) cookie(r *http.Request, name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/admin", MaxAge: maxAge, HttpOnly: true, Secure: d.s.secureCookies(r),
		SameSite: http.SameSiteStrictMode}
}

func (d *dashboard) session(r *http.Request) *session {
	c, err := r.Cookie(sessionCookie)
	if err != nil || len(c.Value) != 64 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.sessions[c.Value]
	if s == nil || time.Now().After(s.exp) {
		delete(d.sessions, c.Value)
		return nil
	}
	return s
}

const loginWindow = 15 * time.Minute // how long a failed login counts

func (d *dashboard) loginAllowed(ip string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	var recent []time.Time
	for _, t := range d.fails[ip] {
		if time.Since(t) < loginWindow {
			recent = append(recent, t)
		}
	}
	d.fails[ip] = recent
	return len(recent) < 10
}

// forgetFails drops the addresses whose last failed login no longer counts.
func (d *dashboard) forgetFails(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for ip, f := range d.fails {
		if len(f) == 0 || now.Sub(f[len(f)-1]) >= loginWindow {
			delete(d.fails, ip)
		}
	}
}

func (d *dashboard) loginFailed(ip string) {
	d.mu.Lock()
	d.fails[ip] = append(d.fails[ip], time.Now())
	d.mu.Unlock()
}

func (d *dashboard) login(w http.ResponseWriter, r *http.Request) {
	ip, status := info(r).ip, http.StatusOK
	from := ipBucket(ip)
	data := map[string]any{"Title": "Sign in", "NoAdmin": !d.s.auth.HasAdmin()}
	tok := ""
	if c, err := r.Cookie(loginCookie); err == nil && len(c.Value) == 64 {
		tok = c.Value
	}
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		switch {
		case !tokenOK(r.PostFormValue("csrf"), tok):
			data["Error"] = "The sign-in form expired; try again."
		case !d.loginAllowed(from):
			data["Error"], status = "Too many failed attempts; wait 15 minutes.", http.StatusTooManyRequests
		case !d.s.auth.IsAdminKey(strings.TrimSpace(r.PostFormValue("key"))):
			d.loginFailed(from)
			slog.Warn("dashboard login failed", "ip", d.s.storedIP(ip))
			data["Error"], status = "Wrong admin key.", http.StatusUnauthorized
		default:
			id := randomToken()
			hours := d.s.cfg.Admin.SessionHours
			d.mu.Lock()
			for k, s := range d.sessions {
				if time.Now().After(s.exp) {
					delete(d.sessions, k)
				}
			}
			d.sessions[id] = &session{csrf: randomToken(), exp: time.Now().Add(time.Duration(hours) * time.Hour)}
			d.mu.Unlock()
			http.SetCookie(w, d.cookie(r, sessionCookie, id, hours*3600))
			http.SetCookie(w, d.cookie(r, loginCookie, "", -1))
			info(r).principal = &auth.Principal{Name: "admin", Kind: auth.KindAdmin}
			slog.Info("dashboard login", "ip", d.s.storedIP(ip))
			http.Redirect(w, r, "/admin", http.StatusSeeOther)
			return
		}
	} else if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// The form's token stays the same until a sign-in, for every open sign-in page, and lasts as long as the browser:
	// a page that waited, or was opened in a second tab, still takes the key.
	if tok == "" {
		tok = randomToken()
		http.SetCookie(w, d.cookie(r, loginCookie, tok, 0))
	}
	data["CSRF"] = tok
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	d.render(w, "login", data)
}

func (d *dashboard) render(w http.ResponseWriter, page string, data map[string]any) {
	t := d.pages[page]
	if t == nil {
		http.Error(w, "no such page", http.StatusNotFound)
		return
	}
	data["Page"] = page
	data["Hub"] = d.s.cfg.Name
	data["Brand"] = d.s.brand()
	data["Commit"] = d.s.build.Commit
	data["Version"] = d.s.build.Version
	data["MarketOn"] = d.s.cfg.Market.Enabled
	data["DevKeyID"] = d.s.devKeyID() // empty unless trust.devKey: the dashboard labels the DEV key wherever it lists keys
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout.html", data); err != nil {
		slog.Error("dashboard render", "page", page, "err", err)
	}
}

// unreadable answers a page whose data the database did not give: 503 and a page that says so, never an empty list,
// which reads as "there is nothing".
func (d *dashboard) unreadable(w http.ResponseWriter, data map[string]any, err error) {
	slog.Error("dashboard: data not read", "err", err)
	data["Title"] = "Not available right now"
	w.WriteHeader(http.StatusServiceUnavailable)
	d.render(w, "problem", data)
}

func (d *dashboard) route(w http.ResponseWriter, r *http.Request, sess *session) {
	data := map[string]any{"CSRF": sess.csrf}
	path := strings.TrimSuffix(r.URL.Path, "/")
	get := r.Method == http.MethodGet
	switch {
	case path == "/admin" && get:
		d.overview(w, r, data)
	case path == "/admin/nodes" && get:
		d.nodesPage(w, data)
	case strings.HasPrefix(path, "/admin/nodes/") && get:
		d.nodePage(w, strings.TrimPrefix(path, "/admin/nodes/"), data)
	case strings.HasPrefix(path, "/admin/approvals/") && r.Method == http.MethodPost:
		rest := strings.TrimPrefix(path, "/admin/approvals/")
		idStr, action, _ := strings.Cut(rest, "/")
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err == nil && action == "approve" {
			err = d.s.approveNode(id)
		} else if err == nil && action == "reject" {
			err = d.s.rejectNode(id)
		} else if err == nil {
			err = errors.New("unknown action")
		}
		if err != nil {
			http.Error(w, "nothing pending with that id", http.StatusNotFound)
			return
		}
		http.Redirect(w, r, "/admin/nodes", http.StatusSeeOther)
	case path == "/admin/pair" && (get || r.Method == http.MethodPost):
		d.pairPage(w, r, data)
	case strings.HasPrefix(path, "/admin/pair/") && r.Method == http.MethodPost:
		d.pairDecide(w, r, strings.TrimPrefix(path, "/admin/pair/"), data)
	case path == "/admin/models" && get:
		d.models(w, data)
	case path == "/admin/keys" && (get || r.Method == http.MethodPost):
		d.keys(w, r, data)
	case strings.HasPrefix(path, "/admin/keys/") && strings.HasSuffix(path, "/revoke") && r.Method == http.MethodPost:
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/admin/keys/"), "/revoke"), 10, 64)
		if err == nil {
			err = d.s.revoke(id)
		}
		if err != nil {
			http.Error(w, "no such active key", http.StatusNotFound)
			return
		}
		if r.PostFormValue("back") == "nodes" { // Remove on Nodes (an offline device)
			http.Redirect(w, r, "/admin/nodes", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/admin/keys", http.StatusSeeOther)
	case path == "/admin/usage" && get:
		d.usage(w, r, data)
	case path == "/admin/audit" && get:
		d.audit(w, r, data)
	case path == "/admin/registry" && get:
		d.registry(w, r, data)
	case strings.HasPrefix(path, "/admin/registry/") && r.Method == http.MethodPost:
		d.moderate(w, r, strings.TrimPrefix(path, "/admin/registry/"))
	case path == "/admin/waitlist" && get:
		list, err := d.s.st.Waitlist(1000)
		if err != nil {
			d.unreadable(w, data, err)
			return
		}
		data["Title"], data["Waitlist"] = "Waitlist", list
		d.render(w, "waitlist", data)
	case path == "/admin/waitlist.csv" && get:
		d.waitlistCSV(w)
	case path == "/admin/devices/add" && (get || r.Method == http.MethodPost):
		d.addDevice(w, r, data)
	case strings.HasPrefix(path, "/admin/pairings/") && strings.HasSuffix(path, "/cancel") && r.Method == http.MethodPost:
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/admin/pairings/"), "/cancel"), 10, 64)
		if err == nil {
			err = d.s.st.CancelPairing(id)
		}
		if err != nil {
			http.Error(w, "no such live pairing code", http.StatusNotFound)
			return
		}
		http.Redirect(w, r, "/admin/devices/add", http.StatusSeeOther)
	case path == "/admin/recipes" && (get || r.Method == http.MethodPost):
		d.recipesPage(w, r, data)
	case strings.HasPrefix(path, "/admin/recipes/") && strings.HasSuffix(path, "/delete") && r.Method == http.MethodPost:
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/admin/recipes/"), "/delete")
		if n, err := d.s.deleteRecipe(id, 0); err != nil || n == 0 {
			http.Error(w, "no such recipe", http.StatusNotFound)
			return
		}
		http.Redirect(w, r, "/admin/recipes", http.StatusSeeOther)
	case strings.HasPrefix(path, "/admin/recipes/") && get:
		d.recipePage(w, strings.TrimPrefix(path, "/admin/recipes/"), data)
	case path == "/admin/packages" && (get || r.Method == http.MethodPost):
		d.packagesPage(w, r, data)
	case strings.HasPrefix(path, "/admin/packages/") && strings.HasSuffix(path, "/delete") && r.Method == http.MethodPost:
		id, version, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(path, "/admin/packages/"), "/delete"), "/")
		if d.s.pkgs == nil || d.s.pkgs.Delete(id, version) != nil {
			http.Error(w, "no such package", http.StatusNotFound)
			return
		}
		d.s.invalidateMarketCache()
		http.Redirect(w, r, "/admin/packages", http.StatusSeeOther)
	case path == "/admin/accounts" || strings.HasPrefix(path, "/admin/accounts/"):
		d.accounts(w, r, path, data)
	case path == "/admin/logout" && r.Method == http.MethodPost:
		if c, err := r.Cookie(sessionCookie); err == nil {
			d.mu.Lock()
			delete(d.sessions, c.Value)
			d.mu.Unlock()
		}
		http.SetCookie(w, d.cookie(r, sessionCookie, "", -1))
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
	default:
		if !d.marketRoute(w, r, path, data) {
			http.Error(w, "not found", http.StatusNotFound)
		}
	}
}

// publicBase is the configured public URL, or one derived from the request.
func (d *dashboard) publicBase(r *http.Request) string {
	if d.s.cfg.PublicBase != "" {
		return d.s.cfg.PublicBase
	}
	scheme := "http"
	if info(r).https {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (d *dashboard) overview(w http.ResponseWriter, r *http.Request, data map[string]any) {
	now := time.Now()
	reqMin, errMin, err := d.s.st.CallCounts(now.Add(-time.Minute))
	req24, err24, err2 := d.s.st.CallCounts(now.Add(-24 * time.Hour))
	recent, err3 := d.s.st.RecentCalls(10)
	keys, err4 := d.s.st.ListKeys(false)
	answered, err5 := d.s.st.ModelAnswered()
	if err = errors.Join(err, err2, err3, err4, err5); err != nil {
		d.unreadable(w, data, err)
		return
	}
	snap := d.s.nodes.Snapshot()
	online, live := 0, map[int64]bool{}
	for _, n := range snap {
		live[n.KeyID] = true
		if n.Online {
			online++
		}
	}
	devices, clientKey := len(snap), false // every device this hub knows, connected or not
	for _, k := range keys {
		switch {
		case k.Kind == store.KindClient:
			clientKey = true
		case k.Kind == store.KindNode && !live[k.ID]:
			devices++
		}
	}
	models := len(d.s.nodes.Catalog())
	// The checklist goes by what is stored, so it does not come back when the devices sleep.
	data["Guide"] = devices == 0 || !clientKey || !answered
	data["StepDevice"], data["StepModel"], data["StepKey"], data["StepRequest"] = devices > 0, models > 0 || answered, clientKey, answered
	base := d.publicBase(r)
	data["Title"] = "Overview"
	data["NodesOnline"], data["NodesTotal"] = online, devices
	data["Models"] = models
	data["ReqMin"], data["ErrMin"], data["Req24"], data["Err24"] = reqMin, errMin, req24, err24
	data["Dropped"] = d.s.st.Dropped()
	data["Uptime"] = time.Since(d.s.started).Round(time.Second).String()
	data["NodeURL"] = wsURL(base)
	data["OpenAIURL"] = base + "/openai/v1"
	data["NativeURL"] = base + "/v1"
	data["TryCurl"] = tryCurl(base, d.s.cfg.Hosted)
	data["Nodes"] = snap
	data["Recent"] = recent
	data["Hosted"] = d.s.hostedFeatures() // hosted.go
	data["TrustedKeys"] = d.s.keys.IDs()
	data["TrustChainError"] = d.s.trustChainError()
	data["ProxyWarning"] = d.s.proxyWarning() // proxyhint.go
	d.render(w, "overview", data)
}

type modelRow struct {
	ID, Version, Task, State, Backend string
	Nodes                             []nodeLatency
	Works, Tweaks, Fails              int
}

type nodeLatency struct {
	Name, Latency, State, Backend string
}

func (d *dashboard) models(w http.ResponseWriter, data map[string]any) {
	snap := d.s.nodes.Snapshot()
	lat := map[string]map[string]float64{}
	for _, n := range snap {
		lat[n.Name] = n.LatencyMS
	}
	results, err := d.s.st.Results(store.Filter{Latest: true, Limit: 5000})
	if err != nil {
		d.unreadable(w, data, err)
		return
	}
	counts := map[string][3]int{}
	for _, res := range results {
		c := counts[res.Model]
		switch res.Status {
		case "works":
			c[0]++
		case "tweaks":
			c[1]++
		default:
			c[2]++
		}
		counts[res.Model] = c
	}
	var rows []modelRow
	for _, e := range d.s.nodes.Catalog() {
		row := modelRow{ID: e.Model.ID, Version: e.Model.Version, Task: e.Model.Task, State: e.Model.State, Backend: e.Model.Backend}
		for _, name := range e.Nodes {
			nl := nodeLatency{Name: name, Latency: "–"}
			if v, ok := lat[name][e.Model.ID]; ok {
				nl.Latency = fmtMS(&v)
			}
			for _, n := range snap {
				if n.Name == name {
					for _, m := range n.Models {
						if m.ID == e.Model.ID {
							nl.State, nl.Backend = m.State, m.Backend
						}
					}
				}
			}
			row.Nodes = append(row.Nodes, nl)
		}
		c := counts[e.Model.ID]
		row.Works, row.Tweaks, row.Fails = c[0], c[1], c[2]
		rows = append(rows, row)
	}
	data["Title"], data["Rows"] = "Models", rows
	d.render(w, "models", data)
}

func (d *dashboard) keys(w http.ResponseWriter, r *http.Request, data map[string]any) {
	if r.Method == http.MethodPost {
		var k store.Key
		var secret string
		var err error
		num := func(name, label string) (n int) { // blank is 0: the hub's default, no quota
			if err == nil && strings.TrimSpace(r.PostFormValue(name)) != "" {
				n, err = formInt(r, name, label, 0)
			}
			return n
		}
		rate, quota := num("rate", "Requests / min"), num("quota", "Daily quota")
		var scopes []string
		for _, sc := range strings.FieldsFunc(r.PostFormValue("scopes"), func(c rune) bool { return c == ',' || c == ' ' || c == '\n' }) {
			scopes = append(scopes, sc)
		}
		if err == nil {
			k, secret, err = d.s.st.CreateKey(d.s.cfg.KeyPepper, store.NewKey{Name: r.PostFormValue("name"), Kind: r.PostFormValue("kind"),
				Scopes: scopes, RatePerMin: rate, DailyQuota: quota, Local: r.PostFormValue("local") == "1"})
		}
		if err != nil {
			data["Error"] = err.Error()
			if !errors.Is(err, store.ErrNameTaken) {
				w.WriteHeader(http.StatusBadRequest)
			} else {
				w.WriteHeader(http.StatusConflict)
			}
		} else {
			d.s.nodePaired(k.ID)
			// Rendered directly (no redirect) so the secret exists only in this one response.
			data["NewKey"], data["Secret"] = k, secret
			data["NodeURL"] = strings.Replace(strings.Replace(d.publicBase(r), "https://", "wss://", 1), "http://", "ws://", 1) + "/v1/nodes/connect"
			data["OpenAIURL"] = d.publicBase(r) + "/openai/v1"
		}
	}
	keys, err := d.s.st.ListKeys(r.URL.Query().Get("all") == "1")
	var budgets map[int64]*keyBudgetView
	if err == nil {
		budgets, err = d.keyBudgets(keys) // dashboard_budget.go
	}
	account := map[int64]store.Limits{} // by key: the account's limits, for the client keys of accounts
	for _, k := range keys {
		if err != nil {
			break
		}
		if k.Owner > store.HomeOwner && k.Kind == store.KindClient {
			var l store.Limits
			var ok bool
			if l, ok, err = d.s.st.ReadAccountLimits(k.Owner); ok {
				account[k.ID] = l
			}
		}
	}
	if err != nil && data["Secret"] == nil { // a new key's secret is shown only here, whatever else fails
		d.unreadable(w, data, err)
		return
	} else if err != nil {
		data["Error"], keys = "The list of keys could not be read just now.", nil
	}
	data["Title"], data["Keys"], data["ShowAll"], data["Budgets"] = "Keys", keys, r.URL.Query().Get("all") == "1", budgets
	data["Account"] = account
	d.render(w, "keys", data)
}

const usagePageSize = 100

func (d *dashboard) usage(w http.ResponseWriter, r *http.Request, data map[string]any) {
	q := r.URL.Query()
	days, _ := strconv.Atoi(q.Get("days"))
	if days <= 0 || days > 366 {
		days = 7
	}
	page, _ := strconv.Atoi(q.Get("page"))
	page = min(max(page, 1), 1<<20)
	totals, err := d.s.st.UsageTotals(sinceDay(days))
	rows, total, err2 := d.s.st.UsagePage(sinceDay(days), usagePageSize, (page-1)*usagePageSize)
	if err = errors.Join(err, err2); err != nil {
		d.unreadable(w, data, err)
		return
	}
	data["Title"], data["Usage"], data["Totals"], data["Days"] = "Usage", rows, totals, days
	pager(data, page, total, usagePageSize)
	d.render(w, "usage", data)
}

// pager adds the page number, the number of pages and the neighbours of page.
func pager(data map[string]any, page, total, size int) {
	pages := max((total+size-1)/size, 1)
	data["PageNo"], data["Pages"] = page, pages
	if page > 1 {
		data["Prev"] = min(page-1, pages)
	}
	if page < pages {
		data["Next"] = page + 1
	}
}

const auditPageSize = 50

func (d *dashboard) audit(w http.ResponseWriter, r *http.Request, data map[string]any) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	key, model := trunc(q.Get("key"), 64), trunc(q.Get("model"), 64)
	entries, total, err := d.s.st.AuditPage(auditPageSize, (page-1)*auditPageSize, key, model)
	if err != nil {
		d.unreadable(w, data, err)
		return
	}
	filter := url.Values{}
	if key != "" {
		filter.Set("key", key)
	}
	if model != "" {
		filter.Set("model", model)
	}
	data["Title"], data["Entries"], data["Total"] = "Audit log", entries, total
	data["Key"], data["Model"], data["Filter"] = key, model, filter.Encode()
	pager(data, page, total, auditPageSize)
	d.render(w, "audit", data)
}

type matrixCell struct {
	Status, Title string
}

func (d *dashboard) registry(w http.ResponseWriter, r *http.Request, data map[string]any) {
	q := r.URL.Query()
	f := store.Filter{Model: trunc(q.Get("model"), 64), Device: trunc(q.Get("device"), 64), Status: q.Get("status"), Backend: trunc(q.Get("backend"), 64),
		Latest: q.Get("all") != "1", PerNode: true, Moderation: true, Limit: 2000}
	if _, ok := store.NormStatus(f.Status); !ok {
		f.Status = ""
	}
	results, err := d.s.st.Results(f)
	if err == nil {
		err = d.moderationData(data)
	}
	if err != nil {
		d.unreadable(w, data, err)
		return
	}
	// Matrix: model × device, best status over backends (works > tweaks > fails).
	rank := map[string]int{"works": 3, "tweaks": 2, "fails": 1}
	var models, devices []string
	seenM, seenD := map[string]bool{}, map[string]bool{}
	cells := map[string]map[string]matrixCell{}
	for _, res := range results {
		if res.Hidden || res.NodeExcluded { // moderated: listed below, not in the matrix
			continue
		}
		if !seenM[res.Model] {
			seenM[res.Model] = true
			models = append(models, res.Model)
		}
		if !seenD[res.Device.Name] {
			seenD[res.Device.Name] = true
			devices = append(devices, res.Device.Name)
		}
		if cells[res.Model] == nil {
			cells[res.Model] = map[string]matrixCell{}
		}
		c := cells[res.Model][res.Device.Name]
		label := res.Status + " · " + res.Backend + " · " + fmtMS(res.P50MS)
		if rank[res.Status] > rank[c.Status] {
			c.Status = res.Status
		}
		if c.Title != "" {
			c.Title += "\n"
		}
		c.Title += label
		cells[res.Model][res.Device.Name] = c
	}
	sort.Strings(models)
	sort.Strings(devices)
	type mrow struct {
		Model string
		Cells []matrixCell
	}
	var matrix []mrow
	for _, m := range models {
		row := mrow{Model: m}
		for _, dv := range devices {
			row.Cells = append(row.Cells, cells[m][dv])
		}
		matrix = append(matrix, row)
	}
	data["Title"], data["Results"], data["F"], data["All"] = "Compatibility registry", results, f, q.Get("all") == "1"
	data["Devices"], data["Matrix"] = devices, matrix
	data["Back"] = r.URL.RequestURI() // a moderation form comes back to the same filter
	d.render(w, "registry", data)
}

// csvCell neutralises spreadsheet formula injection in user-supplied cells.
func csvCell(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}

func (d *dashboard) waitlistCSV(w http.ResponseWriter) {
	list, err := d.s.st.Waitlist(0)
	if err != nil {
		http.Error(w, "query failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="waitlist-`+time.Now().UTC().Format("2006-01-02")+`.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"created_at", "email", "name", "company", "use_case"})
	for _, e := range list {
		_ = cw.Write([]string{e.CreatedAt.Format(time.RFC3339), csvCell(e.Email), csvCell(e.Name), csvCell(e.Company), csvCell(e.UseCase)})
	}
	cw.Flush()
}
