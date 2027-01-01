// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/runtime"
)

// recipeState is state/recipes.json: the last recipe handled and the model tweaks it set (re-applied at start).
type recipeState struct {
	ID       string                         `json:"id"`
	Version  int                            `json:"version"`
	Status   string                         `json:"status"`
	Notes    string                         `json:"notes,omitempty"`
	At       time.Time                      `json:"at"`
	SignedBy string                         `json:"signedBy,omitempty"` // the recipe's publisher key
	Models   map[string]runtime.LoadOptions `json:"models,omitempty"`
}

func (n *Node) recipePath() string { return filepath.Join(n.Paths.State, "recipes.json") }

func (n *Node) readRecipeState() recipeState {
	var st recipeState
	if b, err := os.ReadFile(n.recipePath()); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func (n *Node) loadRecipeTweaks() map[string]runtime.LoadOptions {
	st := n.readRecipeState()
	if st.Models == nil {
		return map[string]runtime.LoadOptions{}
	}
	return st.Models
}

// recipe is the part of a recipe document the Linux node applies (docs/RECIPES.md).
type recipe struct {
	Schema  int    `json:"schema"`
	ID      string `json:"id"`
	Version int    `json:"version"`
	Title   string `json:"title"`
	Node    struct {
		Adapter string         `json:"adapter"`
		Config  map[string]any `json:"config"`
	} `json:"node"`
	Models []struct {
		ID           string         `json:"id"`
		Version      modelVersion   `json:"version"`
		Accelerators []string       `json:"accelerators"`
		Tweaks       map[string]any `json:"tweaks"`
	} `json:"models"`
	Verify struct {
		Benchmark struct {
			Model  string            `json:"model"`
			Expect map[string]string `json:"expect"`
		} `json:"benchmark"`
	} `json:"verify"`
}

// modelVersion is a string, or a number (version: 1 in the recipe's YAML), as the hub reads it.
type modelVersion string

func (v *modelVersion) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, (*string)(v))
	}
	var num json.Number
	if err := json.Unmarshal(b, &num); err != nil {
		return err
	}
	*v = modelVersion(num)
	return nil
}

// adapts reports whether a recipe for this adapter is for this node.
func (n *Node) adapts(adapter string) bool {
	return adapter == "linux" || adapter == "mac" && n.goos == "darwin"
}

func (n *Node) autoApply() bool {
	return AutoApplyRecipes(n.Settings, n.Creds, n.Keys.Len())
}

// AutoApplyRecipes is whether signed recipes are applied without asking: config.json "autoApplyRecipes" when set,
// else on when the publisher keys were verified at pairing; never without a trusted publisher key.
func AutoApplyRecipes(s config.Settings, c *config.Credentials, keys int) bool {
	if keys == 0 {
		return false
	}
	if s.AutoApplyRecipes != nil {
		return *s.AutoApplyRecipes
	}
	return c != nil && c.KeysVerified
}

// onRecipes verifies the pushed recipes and takes the best one for this adapter; it is applied when the node
// may work (the guest policy says serving), since installing and benchmarking costs CPU, disk and network.
func (n *Node) onRecipes(data []byte, send func(any) error) {
	var f hub.Recipes
	if json.Unmarshal(data, &f) != nil {
		return
	}
	var chosen []byte
	var r recipe
	for _, raw := range f.Recipes {
		doc, kid, err := n.Keys.VerifyJSON(raw)
		if err != nil {
			n.Log.Warn("recipe ignored: signature", "err", err)
			continue
		}
		var rc recipe
		b, _ := json.Marshal(doc)
		err = json.Unmarshal(b, &rc)
		switch {
		case rc.ID == "":
			n.Log.Warn("recipe ignored: it has no id", "err", err)
			continue
		case rc.Schema > 1:
			n.noteRecipe(rc, "skipped", fmt.Sprintf("recipe schema %d needs a newer node", rc.Schema), send)
			continue
		case err != nil:
			n.noteRecipe(rc, "failed", "this node cannot read the recipe: "+err.Error(), send)
			continue
		case !n.adapts(rc.Node.Adapter):
			n.noteRecipe(rc, "", fmt.Sprintf("it is for the adapter %q", rc.Node.Adapter), nil)
			continue
		}
		if l := n.revList(); l.RecipeRevoked(rc.ID, int64(rc.Version)) { // revocation.go: never chosen
			notes := fmt.Sprintf("revoked by list serial %d", l.Serial)
			n.Log.Warn("recipe ignored: "+notes, "id", rc.ID, "version", rc.Version)
			if send != nil {
				_ = send(hub.RecipeStatus{Type: hub.TypeRecipeSt, Recipe: rc.ID, Version: rc.Version, Status: "revoked", Notes: notes})
			}
			continue
		}
		n.Log.Info("recipe received", "id", rc.ID, "version", rc.Version, "signedBy", kid)
		chosen, r = raw, rc
		break
	}
	if chosen == nil {
		return
	}
	prev := n.readRecipeState()
	if prev.ID == r.ID && prev.Version == r.Version && prev.Status == "applied" && n.recipeModelsPresent(r) {
		n.setRecipeMsg(fmt.Sprintf("%s v%d applied %s", r.ID, r.Version, prev.At.Format(time.RFC3339)))
		return
	}
	if !n.autoApply() {
		if prev.ID != r.ID || prev.Version != r.Version || prev.Status != "skipped" {
			notes := "automatic recipes are off: the publisher keys were not confirmed at pairing (set autoApplyRecipes in config.json)"
			_ = send(hub.RecipeStatus{Type: hub.TypeRecipeSt, Recipe: r.ID, Version: r.Version, Status: "skipped", Notes: notes})
			n.saveRecipeState(recipeState{ID: r.ID, Version: r.Version, Status: "skipped", Notes: notes, At: time.Now()})
		}
		n.setRecipeMsg(fmt.Sprintf("%s v%d skipped (automatic recipes off)", r.ID, r.Version))
		return
	}
	n.mu.Lock()
	n.pendingRc = chosen
	n.recipeSend = send
	n.mu.Unlock()
	n.setRecipeMsg(fmt.Sprintf("%s v%d waiting until the machine is idle", r.ID, r.Version))
	if n.serving.Load() {
		go n.applyPendingRecipe()
	}
}

func (r recipe) key() string { return fmt.Sprintf("%s v%d", r.ID, r.Version) }

// noteRecipe says once per run of the node why a recipe is not for it: in the log and, with a status, to the hub.
func (n *Node) noteRecipe(r recipe, status, notes string, send func(any) error) {
	n.mu.Lock()
	seen := n.noted[r.key()+status]
	n.mu.Unlock()
	if seen {
		return
	}
	n.Log.Warn("recipe ignored: "+notes, "id", r.ID, "version", r.Version)
	if send != nil && send(hub.RecipeStatus{Type: hub.TypeRecipeSt, Recipe: r.ID, Version: r.Version, Status: status, Notes: trunc(notes, 1900)}) != nil {
		return // said again after the next connect
	}
	n.mu.Lock()
	n.noted[r.key()+status] = true
	n.mu.Unlock()
}

func (n *Node) setRecipeMsg(s string) {
	n.mu.Lock()
	n.recipeMsg = s
	n.mu.Unlock()
}

func (n *Node) recipeModelsPresent(r recipe) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, m := range r.Models {
		s := n.slots[m.ID]
		if s == nil || s.pkg.Manifest.Version != string(m.Version) {
			return false
		}
	}
	return true
}

func (n *Node) saveRecipeState(st recipeState) {
	if err := config.WriteJSON(n.recipePath(), st); err != nil {
		n.Log.Warn("cannot save recipe state", "err", err)
	}
}

// httpBase is the http(s) origin of the hub link (where the token goes).
func httpBase(ws string) string {
	u, err := url.Parse(ws)
	if err != nil {
		return ws
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	}
	return u.Scheme + "://" + u.Host
}

func (n *Node) applyPendingRecipe() {
	n.enforceMu.Lock() // no trust enforcement in the middle of an install (quarantine.go), except while it downloads
	defer n.enforceMu.Unlock()
	n.mu.Lock()
	raw, send := n.pendingRc, n.recipeSend
	n.pendingRc = nil
	n.mu.Unlock()
	if raw == nil || send == nil {
		return
	}
	doc, kid, err := n.Keys.VerifyJSON(raw)
	if err != nil {
		return
	}
	var r recipe
	b, _ := json.Marshal(doc)
	_ = json.Unmarshal(b, &r)
	if l := n.revList(); l.RecipeRevoked(r.ID, int64(r.Version)) { // a list that came while it waited (enforceMu held)
		notes := fmt.Sprintf("revoked by list serial %d", l.Serial)
		_ = send(hub.RecipeStatus{Type: hub.TypeRecipeSt, Recipe: r.ID, Version: r.Version, Status: "revoked", Notes: notes})
		n.saveRecipeState(recipeState{ID: r.ID, Version: r.Version, Status: "revoked", Notes: notes, At: time.Now(), SignedBy: kid})
		n.setRecipeMsg(fmt.Sprintf("%s v%d revoked: %s", r.ID, r.Version, notes))
		return
	}
	n.setRecipeMsg(fmt.Sprintf("%s v%d applying", r.ID, r.Version))
	status, notes, tweaks := n.apply(r)
	if !n.Keys.Has(kid) { // the key was removed while it applied: never record it as applied
		status, notes, tweaks = "revoked", fmt.Sprintf("signed by publisher key %s, which this node no longer trusts", kid), nil
	}
	n.Log.Info("recipe done", "id", r.ID, "version", r.Version, "status", status, "notes", notes)
	if due := n.DueBenchmarks(false); len(due) > 0 {
		_ = send(hub.Benchmark{Type: hub.TypeBenchmark, Results: due})
	}
	_ = send(hub.RecipeStatus{Type: hub.TypeRecipeSt, Recipe: r.ID, Version: r.Version, Status: status, Notes: trunc(notes, 1900)})
	n.saveRecipeState(recipeState{ID: r.ID, Version: r.Version, Status: status, Notes: notes, At: time.Now(), Models: tweaks, SignedBy: kid})
	n.setRecipeMsg(fmt.Sprintf("%s v%d %s: %s", r.ID, r.Version, status, notes))
	if n.link != nil {
		n.link.Nudge() // new models
	}
}

// apply installs the recipe's packages, loads them with its tweaks, applies node.config and runs the verify
// benchmark.
func (n *Node) apply(r recipe) (status, notes string, tweaks map[string]runtime.LoadOptions) {
	var log []string
	for k, v := range r.Node.Config {
		switch k {
		case "queueSize":
			if f, ok := v.(float64); ok && f >= 1 && f <= 64 {
				n.Settings.QueueSize = int(f)
			}
		case "maxInFlight":
			if f, ok := v.(float64); ok && f >= 1 && f <= 64 {
				n.Settings.MaxInFlight = int(f)
			}
		case "threads", "numThreads":
			if f, ok := v.(float64); ok && f >= 1 && f <= 64 {
				n.Settings.Threads = int(f)
			}
		default:
			log = append(log, "node.config."+k+" ignored on linux")
		}
	}
	dl := n.newDownloads()
	in := &pkg.Installer{HTTP: dl.client(), Base: httpBase(n.Creds.WSURL), Token: n.Creds.Token, Root: n.Paths.Models(), Keys: n.Keys}
	tweaks = map[string]runtime.LoadOptions{}
	for _, m := range r.Models {
		_, note, err := in.Install(n.work, m.ID, string(m.Version))
		if err != nil {
			return "failed", strings.Join(append(log, m.ID+": "+err.Error()), "; "), nil
		}
		log = append(log, note)
		p, err := pkg.Load(filepath.Join(n.Paths.Models(), m.ID), n.Keys, true)
		if err != nil {
			return "failed", strings.Join(append(log, m.ID+": "+err.Error()), "; "), nil
		}
		o := runtime.LoadOptions{Accelerators: m.Accelerators}
		for k, v := range m.Tweaks {
			switch k {
			case "numThreads":
				if f, ok := v.(float64); ok && f >= 1 && f <= 64 {
					o.Threads = int(f)
				}
			default:
				log = append(log, m.ID+": tweak "+k+" not used on linux")
			}
		}
		if l := n.revList(); n.revokedPkg(p) { // revocation.go: never put into service, moved to quarantine (enforceMu is held)
			n.enforceRevocationsLocked()
			return "failed", strings.Join(append(log, fmt.Sprintf("%s: revoked by list serial %d", m.ID, l.Serial)), "; "), nil
		}
		tweaks[m.ID] = o
		n.install(p, o)
		if p.SignedBy == "" || !n.Keys.Has(p.SignedBy) { // the key left while the model loaded
			n.mu.Lock()
			s := n.slots[m.ID]
			delete(n.slots, m.ID)
			n.mu.Unlock()
			if s != nil {
				n.unload(s)
			}
			return "failed", strings.Join(append(log, m.ID+": publisher key "+p.SignedBy+" is no longer trusted"), "; "), nil
		}
		n.mu.Lock()
		s := n.slots[m.ID]
		n.mu.Unlock()
		if s.state != "loaded" {
			return "failed", strings.Join(append(log, m.ID+": "+s.err), "; "), tweaks
		}
		if s.model.Notes != "" {
			log = append(log, m.ID+": "+s.model.Notes)
		}
	}
	if v := r.Verify.Benchmark; v.Model != "" {
		res, err := n.verifyBench(v.Model, v.Expect)
		log = append(log, res)
		if err != nil {
			return "failed", strings.Join(append(log, err.Error()), "; "), tweaks
		}
	}
	return "applied", strings.Join(log, "; "), tweaks
}

// verifyBench runs the model 12 times on a synthetic photo (2 warm-up runs) and checks the expectations.
func (n *Node) verifyBench(model string, expect map[string]string) (string, error) {
	n.mu.Lock()
	s := n.slots[model]
	n.mu.Unlock()
	if s == nil || s.model == nil || s.gone.Load() {
		return "", fmt.Errorf("verify: model %s is not loaded", model)
	}
	img := testPhoto(max(64, 2*s.pkg.Manifest.Input.Size))
	var inv, tot, run []float64
	for i := 0; i < 12; i++ {
		s.sem <- struct{}{}
		if s.gone.Load() {
			<-s.sem
			return "", fmt.Errorf("verify: model %s was unloaded", model)
		}
		res, err := runModel(s.model, context.Background(), img)
		<-s.sem
		if err != nil {
			return "", fmt.Errorf("verify: %w", err)
		}
		if i < 2 {
			continue
		}
		s.record(res.RunnerMs)
		inv, tot, run = append(inv, res.Timings["invoke"]), append(tot, res.Timings["total"]), append(run, res.RunnerMs)
	}
	got := map[string]float64{"p50InvokeMs": runtime.Percentile(inv, 50), "p95InvokeMs": runtime.Percentile(inv, 95), "p50TotalMs": runtime.Percentile(tot, 50),
		"p95TotalMs": runtime.Percentile(tot, 95), "p50ms": runtime.Percentile(run, 50), "p95ms": runtime.Percentile(run, 95)}
	summary := fmt.Sprintf("p50 invoke %.1f ms, p50 total %.1f ms (%s, %d threads)", got["p50InvokeMs"], got["p50TotalMs"], s.model.Backend, s.model.Threads)
	for k, want := range expect {
		v, ok := got[k]
		if !ok {
			continue
		}
		if !holds(v, want) {
			return summary, fmt.Errorf("verify: %s = %.1f, expected %s", k, v, want)
		}
	}
	return summary, nil
}

// holds evaluates "<N", "<=N", ">N", ">=N" (a bare number means <=).
func holds(v float64, cond string) bool {
	c := strings.TrimSpace(cond)
	op := "<="
	for _, o := range []string{"<=", ">=", "<", ">"} {
		if strings.HasPrefix(c, o) {
			op, c = o, strings.TrimSpace(c[len(o):])
			break
		}
	}
	x, err := strconv.ParseFloat(c, 64)
	if err != nil {
		return false
	}
	switch op {
	case "<":
		return v < x
	case "<=":
		return v <= x
	case ">":
		return v > x
	}
	return v >= x
}

// testPhoto is a deterministic colourful PNG.
func testPhoto(side int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, side, side*3/4))
	for y := 0; y < side*3/4; y++ {
		for x := 0; x < side; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 255 / side), uint8(y * 255 / side), uint8((x + y) % 256), 255})
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}
