// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/benchreg"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/probe"
	"kinherd.dev/hub/server/internal/store"
)

// The public benchmark registry, "what can my device run?" (docs/DEVICE_PROBE.md "Public benchmark registry"):
// k-anonymous device class × model × backend aggregates of every paired node's benchmark results, as
// server-rendered HTML without JavaScript and as JSON.
//
//	GET /public/registry                    pick your device (?q= filters device classes)
//	GET /public/registry/devices/{slug}     a device class: which models run, p50/p95 per backend, works/tweaks/fails
//	GET /public/registry/models/{id}        a model: which device classes run it
//	GET /public/market                      what is on offer for credits, as GET /public/v1/market has it (credits mode only)
//	GET /public/v1/registry/index           the same as JSON (classes, models, cells)
//	GET /public/v1/registry/devices/{slug}
//	GET /public/v1/registry/models/{id}

//go:embed web/public/*.html web/public/registry.css
var publicFS embed.FS

var publicPages = func() map[string]*template.Template {
	funcs := template.FuncMap{
		"ms":      fmtMS,
		"pathesc": url.PathEscape,
		"join":    strings.Join,
		"asset":   func(name string) string { return assetURL("/public/registry/", name) },
		"deref": func(p *int) int {
			if p == nil {
				return 0
			}
			return *p
		},
	}
	layout := template.Must(template.New("layout.html").Funcs(funcs).ParseFS(publicFS, "web/public/layout.html"))
	out := map[string]*template.Template{}
	for _, n := range []string{"index", "device", "model", "market"} {
		out[n] = template.Must(template.Must(layout.Clone()).ParseFS(publicFS, "web/public/"+n+".html"))
	}
	return out
}()

// publicCSP: no scripts, no frames, styles only from the registry's own stylesheet, forms only to itself.
const publicCSP = "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// keyOwner is the owner of a node key (HomeOwner for key id 0, nodes built in tests); false when the key is gone.
func (s *Server) keyOwner(keyID int64) (int64, bool) {
	if keyID == 0 {
		return store.HomeOwner, true
	}
	k, err := s.st.KeyByID(keyID)
	if err != nil || k.Owner <= 0 {
		return 0, false
	}
	return k.Owner, true
}

// probedDevice is the registry device of a node with a stored probe: manufacturer, model and SoC from the probe's
// fingerprint (what a node says about itself in hello or in a submission does not decide its device class); OS,
// RAM and accelerators are kept from fallback. False when the node has no usable probe.
func (s *Server) probedDevice(node string, fallback store.Device) (store.Device, bool) {
	sp, err := s.st.ProbeOf(node)
	if err != nil {
		return store.Device{}, false
	}
	p, err := probe.Parse(sp.Probe)
	if err != nil {
		return store.Device{}, false
	}
	f := factsOf(p)
	d := fallback
	d.Name, d.Notes = "", ""
	d.Manufacturer, d.Model, d.SoC = f.Manufacturer, f.Model, p.Device.SoC
	if d.OS == "" {
		d.OS = strings.TrimSpace(p.OS.Family + " " + p.OS.Arch)
	}
	if d.RAMMB == 0 {
		d.RAMMB = f.RAMMB
	}
	return d, true
}

// registryCache memoizes the built registry for registryTTL, with one build at a time. Submissions do not touch
// it (a node key must not be able to keep it empty): new results appear when the TTL runs out. While an expired
// registry is being rebuilt, readers get the previous one at once. Moderation invalidates it: then readers wait
// for the rebuild, so a hidden result or an excluded node is gone from the next answer.
type registryCache struct {
	mu       sync.Mutex
	reg      *benchreg.Registry
	at       time.Time
	built    int64         // gen the cached registry was built at
	building chan struct{} // closed when the running build ends; nil when none runs
	gen      atomic.Int64  // bumped by invalidate
	n        atomic.Int64  // builds (tests)
}

const registryTTL = 60 * time.Second

// invalidate drops the cached registry (moderation, trust changes).
func (c *registryCache) invalidate() { c.gen.Add(1) }

func (c *registryCache) get(build func() (benchreg.Registry, error)) (benchreg.Registry, error) {
	for {
		c.mu.Lock()
		gen := c.gen.Load()
		current := c.reg != nil && c.built == gen
		if current && time.Since(c.at) < registryTTL {
			reg := *c.reg
			c.mu.Unlock()
			return reg, nil
		}
		if wait := c.building; wait != nil {
			if current { // expired, not invalidated: serve the previous build meanwhile
				reg := *c.reg
				c.mu.Unlock()
				return reg, nil
			}
			c.mu.Unlock()
			<-wait
			continue
		}
		done := make(chan struct{})
		c.building = done
		c.mu.Unlock()

		reg, err := build()
		c.mu.Lock()
		c.building = nil
		if err == nil {
			c.n.Add(1)
			c.reg, c.at, c.built = &reg, time.Now(), gen
		}
		close(done)
		c.mu.Unlock()
		return reg, err
	}
}

func (s *Server) registryK() int {
	if k := s.cfg.Public.RegistryMinOwners; k > 0 {
		return k
	}
	return benchreg.DefaultK
}

// publicRegistry aggregates every visible result (not hidden, no excluded node), one per node and combination;
// memoized (registryCache).
func (s *Server) publicRegistry() (benchreg.Registry, error) {
	return s.regCache.get(func() (benchreg.Registry, error) {
		res, err := s.st.Results(store.Filter{Latest: true, PerNode: true, Limit: 100000})
		if err != nil {
			return benchreg.Registry{}, err
		}
		return benchreg.Build(res, s.registryK()), nil
	})
}

// The JSON shapes: only aggregate fields (benchreg.Cell), the class, and the threshold.
type pubClass struct {
	benchreg.Class
	Models int `json:"models"`
	Works  int `json:"works"` // cells whose verdict is works / tweaks / fails
	Tweaks int `json:"tweaks"`
	Fails  int `json:"fails"`
}

type pubModel struct {
	ID      string `json:"id"`
	Classes int    `json:"devices"`
}

type pubCell struct {
	benchreg.Cell
	Device benchreg.Class `json:"device"`
}

func pubCells(cs []benchreg.Cell) []pubCell {
	out := make([]pubCell, len(cs))
	for i, c := range cs {
		out[i] = pubCell{Cell: c, Device: c.Class}
	}
	return out
}

func summarize(reg benchreg.Registry) ([]pubClass, []pubModel) {
	classes := []pubClass{}
	for _, c := range reg.Classes {
		pc := pubClass{Class: c}
		models := map[string]bool{}
		for _, cell := range reg.CellsOfClass(c.Slug) {
			models[cell.Model] = true
			switch cell.Verdict {
			case "works":
				pc.Works++
			case "tweaks":
				pc.Tweaks++
			default:
				pc.Fails++
			}
		}
		pc.Models = len(models)
		classes = append(classes, pc)
	}
	models := []pubModel{}
	for _, m := range reg.Models() {
		seen := map[string]bool{}
		for _, c := range reg.CellsOfModel(m) {
			seen[c.ClassKey] = true
		}
		models = append(models, pubModel{ID: m, Classes: len(seen)})
	}
	return classes, models
}

func filterClasses(cs []pubClass, q string) []pubClass {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return cs
	}
	out := []pubClass{}
	for _, c := range cs {
		if strings.Contains(strings.ToLower(c.Name+" "+c.SoC), q) {
			out = append(out, c)
		}
	}
	return out
}

// publicRegistryJSON answers /public/v1/registry/index, /devices/{slug} and /models/{id}; ok is false for other
// paths. A missing class or model is 404 (a withheld cell looks like an unknown one).
func (s *Server) publicRegistryJSON(w http.ResponseWriter, path string) (any, bool) {
	var slug, model string
	switch {
	case path == "/public/v1/registry/index":
	case strings.HasPrefix(path, "/public/v1/registry/devices/"):
		slug = strings.TrimPrefix(path, "/public/v1/registry/devices/")
	case strings.HasPrefix(path, "/public/v1/registry/models/"):
		model = strings.TrimPrefix(path, "/public/v1/registry/models/")
	default:
		return nil, false
	}
	reg, err := s.publicRegistry()
	if err != nil {
		apierr.Write(w, apierr.Internal, "registry query failed")
		return nil, true
	}
	switch {
	case slug != "":
		c, ok := reg.Class(slug)
		if !ok {
			apierr.Write(w, apierr.NotFound, "no public results for this device class")
			return nil, true
		}
		return map[string]any{"device": c, "cells": pubCells(reg.CellsOfClass(slug)), "minOwners": reg.K}, true
	case model != "":
		cells := reg.CellsOfModel(model)
		if len(cells) == 0 {
			apierr.Write(w, apierr.NotFound, "no public results for this model")
			return nil, true
		}
		return map[string]any{"model": model, "cells": pubCells(cells), "minOwners": reg.K}, true
	}
	classes, models := summarize(reg)
	return map[string]any{"devices": classes, "models": models, "cells": pubCells(reg.Cells), "minOwners": reg.K}, true
}

// writeCached sends b with the public caching headers: Cache-Control, unless the caller set its own, a content ETag, 304 on
// If-None-Match.
func writeCached(w http.ResponseWriter, r *http.Request, b []byte, contentType string) {
	sum := sha256.Sum256(b)
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "public, max-age=300")
	}
	w.Header().Set("ETag", etag)
	if inm := r.Header.Get("If-None-Match"); inm != "" && strings.Contains(inm, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(b)
}

// testModel is what the test node (cmd/fakenode) serves; the market page leaves it out.
const testModel = "stub-embed"

// publicOffer is a model on the market page.
type publicOffer struct {
	Model, Task string
	Devices     int
	Sizes       []offerSize
}

type offerSize struct {
	Name            string
	From, Suggested credits.Micro
}

func publicOffers(rows []marketRow, t credits.PriceTable) []publicOffer {
	var out []publicOffer
	for _, m := range rows {
		small, priced := t.Price(m.Model, credits.SizeS)
		if m.Model == testModel || !priced {
			continue
		}
		from, suggested := t.PricesAt(m.MinPrice), t.PricesAt(small)
		o := publicOffer{Model: m.Model, Task: m.Task, Devices: m.Listings}
		for i, name := range []string{"Small", "Medium", "Large"} {
			c := credits.SizeClasses[i]
			o.Sizes = append(o.Sizes, offerSize{name, from[c], suggested[c]})
		}
		out = append(out, o)
	}
	return out
}

// marketPage is the data of /public/market, or an error when the page would be empty only because a read failed.
func (s *Server) marketPage() (map[string]any, error) {
	now := time.Now()
	t, priced := s.priceTable(now)
	offers := publicOffers(s.marketRows(), t)
	if len(offers) == 0 { // priceTable and marketRows do not report their errors
		if _, ok, err := s.prices.CurrentPriceTable(now); err != nil {
			return nil, err
		} else if ok != priced {
			return nil, errors.New("the prices could not be read at first")
		}
		if _, err := s.st.MarketListings(); err != nil {
			return nil, err
		}
	}
	data := map[string]any{"Title": "What is on offer", "Offers": offers, "Priced": priced, "Welcome": t.Welcome}
	if fee := s.feeBps(); fee > 0 {
		data["FeePercent"] = strconv.FormatFloat(float64(fee)/100, 'f', -1, 64)
	}
	if s.acct.available() {
		data["Account"], data["Policy"] = s.cfg.PublicBase+"/account", s.acct.policy()
	}
	return data, nil
}

// publicRegistryHTML serves /public/registry* and /public/market: GET only, the registry rate limit, a strict CSP.
func (s *Server) publicRegistryHTML(w http.ResponseWriter, r *http.Request, path string) {
	h := w.Header()
	h.Set("Content-Security-Policy", publicCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		notAllowed(w, "GET", false)
		return
	}
	if ok, wait := s.pubLimit.allow("reg:"+ipBucket(info(r).ip), s.cfg.Public.RegistryPerMinute, time.Minute); !ok {
		apierr.RetryAfter(w, wait)
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	if path == "/public/registry/registry.css" {
		serveAsset(w, r, "registry.css")
		return
	}
	if path == "/public/market" {
		if !s.creditsMode() {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		data, err := s.marketPage()
		if err != nil {
			http.Error(w, "market unavailable", http.StatusInternalServerError)
			return
		}
		h.Set("Cache-Control", "no-cache") // an offer that ended is gone at the next look
		renderPublic(w, r, "market", data)
		return
	}
	reg, err := s.publicRegistry()
	if err != nil {
		http.Error(w, "registry unavailable", http.StatusInternalServerError)
		return
	}
	data := map[string]any{"K": reg.K, "Market": s.creditsMode()}
	page := ""
	switch {
	case path == "/public/registry":
		q := trunc(r.URL.Query().Get("q"), 64)
		classes, models := summarize(reg)
		data["Title"], data["Q"], data["Classes"], data["Models"] = "What can my device run?", q, filterClasses(classes, q), models
		page = "index"
	case strings.HasPrefix(path, "/public/registry/devices/"):
		slug := strings.TrimPrefix(path, "/public/registry/devices/")
		c, ok := reg.Class(slug)
		if !ok {
			http.Error(w, "no public results for this device class", http.StatusNotFound)
			return
		}
		data["Title"], data["Device"], data["Cells"] = c.Name, c, reg.CellsOfClass(slug)
		page = "device"
	case strings.HasPrefix(path, "/public/registry/models/"):
		m := strings.TrimPrefix(path, "/public/registry/models/")
		cells := reg.CellsOfModel(m)
		if len(cells) == 0 {
			http.Error(w, "no public results for this model", http.StatusNotFound)
			return
		}
		data["Title"], data["Model"], data["Cells"] = m, m, cells
		page = "model"
	default:
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	renderPublic(w, r, page, data)
}

func renderPublic(w http.ResponseWriter, r *http.Request, page string, data map[string]any) {
	var buf bytes.Buffer
	if err := publicPages[page].ExecuteTemplate(&buf, "layout.html", data); err != nil {
		http.Error(w, "render failed", http.StatusInternalServerError)
		return
	}
	writeCached(w, r, buf.Bytes(), "text/html; charset=utf-8")
}

// publicDevices are the registry's seed and operator device rows (never a row only a node filed), one per device
// class, with class-level fields only.
func (s *Server) publicDevices() ([]benchreg.Class, error) {
	ds, err := s.st.Devices()
	if err != nil {
		return nil, err
	}
	out := []benchreg.Class{}
	seen := map[string]bool{}
	for _, d := range ds {
		if d.Provenance != store.ProvSeed && d.Provenance != store.ProvOperator {
			continue
		}
		c := benchreg.ClassOf(d)
		if !seen[c.Slug] {
			seen[c.Slug] = true
			out = append(out, c)
		}
	}
	return out, nil
}
