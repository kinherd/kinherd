// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/nodes"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/seed"
)

// recipeCache holds the parsed recipes from the store; it is reloaded after every change.
type recipeCache struct {
	mu   sync.Mutex
	list []*recipe.Recipe
	ok   bool
}

// seedKeyring holds every embedded seed key (seed.SeedKeys: the DEV key and a release key added next to it).
func seedKeyring() *signing.Keyring {
	kr := signing.NewKeyring()
	for _, b := range seed.SeedKeys() {
		k, err := signing.ParsePublic(b)
		if err != nil {
			slog.Error("embedded seed publisher key is invalid", "err", err)
			continue
		}
		kr.Add(k)
	}
	return kr
}

// seedRecipes stores the embedded seed recipes (verified against the seed keys) that were never seeded before;
// a seeded recipe an admin deletes stays deleted.
func (s *Server) seedRecipes() {
	kr := seedKeyring()
	files, _ := fs.Glob(seed.Recipes, "recipes/*.yaml")
	for _, f := range files {
		b, err := fs.ReadFile(seed.Recipes, f)
		if err != nil {
			continue
		}
		r, err := recipe.Parse(b)
		if err == nil {
			_, err = kr.Verify(r.Doc)
		}
		if err != nil {
			slog.Error("seed recipe rejected", "file", f, "err", err)
			continue
		}
		added, err := s.st.SeedRecipe(store.StoredRecipe{ID: r.ID, Version: r.Version, Title: r.Title, Doc: string(r.Canonical()), KeyID: r.KeyID()})
		if err != nil {
			slog.Error("seeding recipe failed", "id", r.ID, "err", err)
		} else if added {
			slog.Info("recipe seeded", "id", r.ID, "version", r.Version)
		}
	}
}

// recipes returns every stored recipe, parsed (cached). An error is not "none": a node takes a list as all there is.
func (s *Server) recipes() ([]*recipe.Recipe, error) {
	c := &s.recipeCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ok {
		return c.list, nil
	}
	rows, err := s.st.Recipes()
	if err != nil {
		slog.Warn("loading recipes failed", "err", err)
		return nil, err
	}
	var list []*recipe.Recipe
	for _, row := range rows {
		doc, err := signing.Decode([]byte(row.Doc))
		m, _ := doc.(map[string]any)
		if err != nil || m == nil {
			continue
		}
		r, err := recipe.FromDoc(m)
		if err != nil {
			slog.Warn("stored recipe no longer validates", "id", row.ID, "version", row.Version, "err", err)
			continue
		}
		list = append(list, r)
	}
	c.list, c.ok = list, true
	return list, nil
}

func (s *Server) recipesChanged() {
	s.recipeCache.mu.Lock()
	s.recipeCache.ok = false
	s.recipeCache.mu.Unlock()
}

func fingerprint(d protocol.Device) recipe.Device {
	return recipe.Device{Manufacturer: d.Manufacturer, Model: d.Model, SoC: d.SoC, OS: d.OS, OSVersion: d.OSVersion, SDKInt: d.SDKInt,
		ABI: d.ABI, RAMMB: d.RAMMB, DiskReadMBps: d.DiskReadMBps}
}

type matchJSON struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	Title   string `json:"title"`
	Score   int    `json:"score"`
	Adapter string `json:"adapter"`
	Flavor  string `json:"flavor,omitempty"`
	KeyID   string `json:"keyId"`
}

// match ranks the recipes for d: the signed documents (best first) and a summary of each.
func (s *Server) match(d recipe.Device) ([]json.RawMessage, []matchJSON, error) {
	offered, err := s.offeredRecipes() // only recipes a trusted key signed (revoked.go)
	if err != nil {
		return nil, nil, err
	}
	ranked := recipe.Rank(offered, d)
	docs := make([]json.RawMessage, 0, len(ranked))
	sum := make([]matchJSON, 0, len(ranked))
	for _, x := range ranked {
		docs = append(docs, json.RawMessage(x.Recipe.Canonical()))
		sum = append(sum, matchJSON{ID: x.Recipe.ID, Version: x.Recipe.Version, Title: x.Recipe.Title, Score: x.Score, Adapter: x.Recipe.Node.Adapter,
			Flavor: x.Recipe.Node.Flavor, KeyID: x.Recipe.KeyID()})
	}
	return docs, sum, nil
}

// pushRecipes sends {"type":"recipes"} with the node's matching recipes. When they cannot be read it sends nothing, so the
// node keeps what it has, and tries again while the connection lasts: a node starts no recipe before it got a list on it.
func (s *Server) pushRecipes(n *nodes.Node) {
	if s.sendRecipes(n) || n.RecipesOwed {
		return
	}
	n.RecipesOwed = true
	go func() {
		for wait := s.recipeRetry; ; wait = min(2*wait, 5*time.Minute) {
			select {
			case <-time.After(wait):
			case <-n.Done():
				return
			case <-s.ctx.Done():
				return
			}
			sent := false
			push(n, func(n *nodes.Node) {
				sent = s.sendRecipes(n)
				n.RecipesOwed = !sent
			})
			if sent {
				return
			}
		}
	}()
}

// sendRecipes sends n its recipes; false when they cannot be read.
func (s *Server) sendRecipes(n *nodes.Node) bool {
	if n.Pending() {
		return true // recipes only after an admin approved the node
	}
	docs, sum, err := s.match(fingerprint(n.Device))
	if err != nil {
		return false // logged by recipes
	}
	frame, _ := json.Marshal(protocol.Recipes{Type: protocol.TypeRecipes, Recipes: docs})
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	if err := n.Send(ctx, frame); err != nil {
		slog.Debug("recipes push failed", "node", n.Name, "err", err)
		return true
	}
	ids := make([]string, len(sum))
	for i, m := range sum {
		ids[i] = m.ID + "@" + strconv.Itoa(m.Version)
	}
	slog.Info("recipes pushed", "node", n.Name, "recipes", strings.Join(ids, ","))
	return true
}

// pushRecipesAll re-sends recipes to every WebSocket node (after an upload or delete); it returns how many.
func (s *Server) pushRecipesAll() int {
	ns := s.nodes.WSNodes()
	for _, n := range ns {
		go push(n, s.pushRecipes)
	}
	return len(ns)
}

// ingestRecipeStatus records a node's recipeStatus frame.
func (s *Server) ingestRecipeStatus(n *nodes.Node, st protocol.RecipeStatus) {
	if n.Pending() {
		return
	}
	if !recipeIDRe.MatchString(st.Recipe) || st.Version < 1 {
		slog.Warn("recipeStatus ignored: bad recipe id or version", "node", n.Name)
		return
	}
	var dev *store.Device
	if n.Device.Manufacturer != "" && n.Device.Model != "" {
		dev = &store.Device{Manufacturer: n.Device.Manufacturer, Model: n.Device.Model, SoC: n.Device.SoC, OS: n.Device.OS, RAMMB: n.Device.RAMMB,
			Accelerators: n.Device.Accelerators}
	}
	owner, ok := s.keyOwner(n.KeyID)
	if !ok {
		owner = -1 // unattributed: its device stays a node row
	}
	if err := s.st.AddRecipeStatus(store.RecipeStatus{Recipe: st.Recipe, Version: st.Version, Node: n.Name, Owner: owner, Device: dev,
		Status: st.Status, Notes: st.Notes}); err != nil {
		slog.Warn("recipeStatus rejected", "node", n.Name, "recipe", st.Recipe, "err", err)
		return
	}
	slog.Info("recipe status", "node", n.Name, "recipe", st.Recipe, "version", st.Version, "status", st.Status)
}

var recipeIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// addRecipe parses, verifies and stores an uploaded recipe; then every node gets its updated recipes.
func (s *Server) addRecipe(body []byte, replace bool) (*recipe.Recipe, int, error) {
	r, err := recipe.Parse(body)
	if err == nil {
		err = r.CheckNew()
	}
	if err != nil {
		return nil, 0, err
	}
	if _, err := s.keys.Verify(r.Doc); err != nil {
		return nil, 0, err
	}
	err = s.st.AddRecipe(store.StoredRecipe{ID: r.ID, Version: r.Version, Title: r.Title, Doc: string(r.Canonical()), KeyID: r.KeyID(),
		Source: "upload"}, replace)
	if err != nil {
		return nil, 0, err
	}
	s.recipesChanged()
	slog.Info("recipe stored", "id", r.ID, "version", r.Version, "keyId", r.KeyID())
	return r, s.pushRecipesAll(), nil
}

func (s *Server) deleteRecipe(id string, version int) (int64, error) {
	n, err := s.st.DeleteRecipe(id, version)
	if err == nil && n > 0 {
		s.recipesChanged()
		s.pushRecipesAll()
	}
	return n, err
}

// recipeSummary is a recipe in admin listings.
type recipeSummary struct {
	ID        string    `json:"id"`
	Version   int       `json:"version"`
	Title     string    `json:"title"`
	Adapter   string    `json:"adapter"`
	Flavor    string    `json:"flavor,omitempty"`
	KeyID     string    `json:"keyId"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"createdAt"`
	Applied   int       `json:"verifiedOn"`
	Failed    int       `json:"failedOn"`
	Match     any       `json:"match"`
	Versions  []int     `json:"versions"`
	Revoked   bool      `json:"revoked,omitempty"` // signed by a removed publisher key: not pushed to nodes
}

// recipeSummaries lists the latest version of each recipe with its device counts.
func (s *Server) recipeSummaries() []recipeSummary {
	rows, _ := s.st.Recipes()
	stats, _ := s.st.RecipeStats()
	parsed := map[string]*recipe.Recipe{}
	all, _ := s.recipes()
	for _, r := range all {
		parsed[r.ID+"@"+strconv.Itoa(r.Version)] = r
	}
	byID := map[string]*recipeSummary{}
	var order []string
	for _, row := range rows {
		sum := byID[row.ID]
		if sum == nil {
			sum = &recipeSummary{}
			byID[row.ID] = sum
			order = append(order, row.ID)
		}
		sum.Versions = append(sum.Versions, row.Version)
		if row.Version < sum.Version {
			continue
		}
		vs := sum.Versions
		*sum = recipeSummary{ID: row.ID, Version: row.Version, Title: row.Title, KeyID: row.KeyID, Source: row.Source, CreatedAt: row.CreatedAt, Versions: vs,
			Revoked: s.keyRevoked(row.KeyID) || s.recipeRevoked(row.ID, row.Version)}
		if r := parsed[row.ID+"@"+strconv.Itoa(row.Version)]; r != nil {
			sum.Adapter, sum.Flavor, sum.Match = r.Node.Adapter, r.Node.Flavor, r.Doc["match"]
		}
		if c := stats[row.ID]; c != nil {
			sum.Applied, sum.Failed = c.Applied, c.Failed
		}
	}
	out := make([]recipeSummary, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out
}

// deviceFromBody reads {"device":{…}} (or the device object itself) for the admin match endpoint.
func deviceFromBody(b []byte) (protocol.Device, error) {
	var wrapped struct {
		Device *protocol.Device `json:"device"`
	}
	if err := json.Unmarshal(b, &wrapped); err != nil {
		return protocol.Device{}, err
	}
	if wrapped.Device != nil {
		return *wrapped.Device, nil
	}
	var d protocol.Device
	err := json.Unmarshal(b, &d)
	return d, err
}

// deviceFromQuery builds a fingerprint from query parameters (GET /v1/recipes/match for a node that is not connected).
func deviceFromQuery(r *http.Request) protocol.Device {
	q := r.URL.Query()
	ram, _ := strconv.Atoi(q.Get("ramMB"))
	sdk, _ := strconv.Atoi(q.Get("sdkInt"))
	var abi protocol.StringList
	for _, a := range strings.Split(q.Get("abi"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			abi = append(abi, a)
		}
	}
	return protocol.Device{Manufacturer: q.Get("manufacturer"), Model: q.Get("model"), SoC: q.Get("soc"), OS: q.Get("os"), OSVersion: q.Get("osVersion"),
		SDKInt: sdk, ABI: abi, RAMMB: ram}
}

// recipesMatch serves GET /v1/recipes/match (node keys: the connected node's own device, or query parameters)
// and POST /v1/admin/recipes/match {"device":{…}}.
func (s *Server) recipesMatch(w http.ResponseWriter, d protocol.Device) {
	docs, sum, err := s.match(fingerprint(d))
	if err != nil {
		apierr.Write(w, apierr.Internal, "reading the recipes failed")
		return
	}
	writeJSON(w, 200, map[string]any{"device": d, "recipes": docs, "matches": sum})
}

func (s *Server) nodeRecipesMatch(w http.ResponseWriter, r *http.Request, nodeName string) {
	d, ok := s.nodes.Device(nodeName)
	if q := deviceFromQuery(r); q.Manufacturer != "" || q.Model != "" || !ok {
		d = q
	}
	s.recipesMatch(w, d)
}

// adminRecipes serves /v1/admin/recipes[/…].
func (s *Server) adminRecipes(w http.ResponseWriter, r *http.Request, rest string) {
	switch {
	case rest == "":
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, 200, map[string]any{"recipes": s.recipeSummaries(), "trustedKeys": s.keys.IDs()})
		case http.MethodPost:
			body, ok := readBody(w, r, recipe.MaxBytes, apierr.Write)
			if !ok {
				return
			}
			rec, pushed, err := s.addRecipe(body, r.URL.Query().Get("replace") == "1")
			switch {
			case errors.Is(err, store.ErrRecipeExists):
				apierr.Write(w, apierr.Conflict, err.Error())
			case errors.Is(err, signing.ErrUnsigned), errors.Is(err, signing.ErrUnknownKey), errors.Is(err, signing.ErrBadSig):
				apierr.Write(w, apierr.Forbidden, "recipe signature: "+err.Error())
			case err != nil:
				apierr.Write(w, apierr.BadRequest, err.Error())
			default:
				writeJSON(w, 201, map[string]any{"recipe": map[string]any{"id": rec.ID, "version": rec.Version, "title": rec.Title, "keyId": rec.KeyID()},
					"pushedTo": pushed})
			}
		default:
			notAllowed(w, "GET, POST", false)
		}
	case rest == "/match":
		if r.Method != http.MethodPost {
			notAllowed(w, "POST", false)
			return
		}
		body, ok := readBody(w, r, 64<<10, apierr.Write)
		if !ok {
			return
		}
		d, err := deviceFromBody(body)
		if err != nil {
			apierr.Write(w, apierr.BadRequest, "body: {\"device\":{manufacturer,model,soc,os,osVersion,sdkInt,abi,ramMB}}")
			return
		}
		s.recipesMatch(w, d)
	default:
		id, ver, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
		version := 0
		if ver != "" {
			var err error
			if version, err = strconv.Atoi(ver); err != nil || version < 1 {
				apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
				return
			}
		}
		if !recipeIDRe.MatchString(id) {
			apierr.Write(w, apierr.NotFound, "unknown endpoint "+trunc(r.URL.Path, 80))
			return
		}
		switch r.Method {
		case http.MethodGet:
			rows, _ := s.st.RecipeVersions(id)
			var docs []json.RawMessage
			for _, row := range rows {
				if version == 0 || row.Version == version {
					docs = append(docs, json.RawMessage(row.Doc))
				}
			}
			if len(docs) == 0 {
				apierr.Write(w, apierr.NotFound, "no recipe "+id)
				return
			}
			st, _ := s.st.RecipeStatuses(id, 500)
			writeJSON(w, 200, map[string]any{"id": id, "versions": docs, "status": st})
		case http.MethodDelete:
			n, err := s.deleteRecipe(id, version)
			if err != nil {
				apierr.Write(w, apierr.Internal, "delete failed")
				return
			}
			if n == 0 {
				apierr.Write(w, apierr.NotFound, "no recipe "+id)
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "deleted": n})
		default:
			notAllowed(w, "GET, DELETE", false)
		}
	}
}

// publicRecipe is a recipe on the public registry: no node names, keys or addresses.
type publicRecipe struct {
	ID          string         `json:"id"`
	Version     int            `json:"version"`
	Title       string         `json:"title"`
	Match       any            `json:"match"`
	Node        map[string]any `json:"node"`
	Models      []publicModel  `json:"models"`
	KnownIssues []string       `json:"knownIssues"`
	Author      string         `json:"author,omitempty"`
	KeyID       string         `json:"keyId"`
	VerifiedOn  int            `json:"verifiedOn"`
	FailedOn    int            `json:"failedOn"`
	Devices     []publicDevice `json:"verifiedDevices"`
	Updated     string         `json:"updated"`
}

type publicModel struct {
	ID           string   `json:"id"`
	Version      string   `json:"version"`
	Accelerators []string `json:"accelerators,omitempty"`
}

func (s *Server) publicRecipes() map[string]any {
	stats, _ := s.st.RecipeStats()
	created := map[string]time.Time{}
	if rows, err := s.st.Recipes(); err == nil {
		for _, row := range rows {
			created[row.ID+"@"+strconv.Itoa(row.Version)] = row.CreatedAt
		}
	}
	latest := map[string]*recipe.Recipe{}
	var order []string
	offered, _ := s.offeredRecipes() // not what an untrusted key signed
	for _, r := range offered {
		if cur := latest[r.ID]; cur == nil {
			order = append(order, r.ID)
			latest[r.ID] = r
		} else if r.Version > cur.Version {
			latest[r.ID] = r
		}
	}
	out := make([]publicRecipe, 0, len(order))
	for _, id := range order {
		r := latest[id]
		p := publicRecipe{ID: r.ID, Version: r.Version, Title: r.Title, Match: r.Doc["match"], Node: map[string]any{"adapter": r.Node.Adapter},
			KnownIssues: r.KnownIssues, Author: r.Author, KeyID: r.KeyID(), Devices: []publicDevice{},
			Updated: created[r.ID+"@"+strconv.Itoa(r.Version)].Format("2006-01-02")}
		if r.Node.Flavor != "" {
			p.Node["flavor"] = r.Node.Flavor
		}
		if p.KnownIssues == nil {
			p.KnownIssues = []string{}
		}
		for _, m := range r.Models {
			p.Models = append(p.Models, publicModel{ID: m.ID, Version: string(m.Version), Accelerators: m.Accelerators})
		}
		if c := stats[r.ID]; c != nil {
			p.VerifiedOn, p.FailedOn = c.Applied, c.Failed
			for _, d := range c.Devices { // the counts cover every node; the listed devices only seed and operator rows
				if d.Provenance == store.ProvSeed || d.Provenance == store.ProvOperator {
					p.Devices = append(p.Devices, pubDevice(d))
				}
			}
		}
		out = append(out, p)
	}
	return map[string]any{"recipes": out, "count": len(out)}
}
