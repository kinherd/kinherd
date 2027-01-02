// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/pkg"
	"kinherd.dev/hub/node-linux/internal/probe"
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
	Try      *recipeTry                     `json:"try,omitempty"`
}

// recipeTry is the last try of a recipe that is not applied.
type recipeTry struct {
	Doc   string    `json:"doc"`   // recipe.doc: a repaired recipe may keep its version (recipe push -replace)
	Basis string    `json:"basis"` // what the node was then (recipeBasis): after a change it starts over
	Count int       `json:"count"`
	At    time.Time `json:"at"`
	// Again: the download or the hub failed, the hub does not have a package (yet), too little RAM or disk was free, a chat
	// model did not load or answer, or the try did not end (the node stopped): tried again after recipeWaits. Anything else
	// would fail again.
	Again bool `json:"again"`
}

// diskFree is what is free on the disk of a directory; tests replace it.
var diskFree = probe.LiveEnv("").Statfs

// recipeWaits are the waits before the next tries, as in the app.
var recipeWaits = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour}

func (t *recipeTry) next() time.Time {
	return t.At.Add(recipeWaits[min(max(t.Count, 1), len(recipeWaits))-1])
}

// recipeBasis is what a failed recipe depends on besides itself: the node's version, its pairing and its trusted keys.
func (n *Node) recipeBasis() string {
	return n.Version + " " + n.Creds.PairedAt + " " + strings.Join(n.Keys.IDs(), ",")
}

// lastTry is st's try of this very recipe, nil when there is none that still counts.
func (n *Node) lastTry(st recipeState, r recipe) *recipeTry {
	if t := st.Try; t != nil && t.Doc == r.doc && t.Basis == n.recipeBasis() {
		return t
	}
	return nil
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
	doc string // digest of the signed document (readRecipe)
}

// readRecipe reads a verified document.
func readRecipe(doc map[string]any) (r recipe, err error) {
	b, _ := json.Marshal(doc)
	err = json.Unmarshal(b, &r)
	r.doc = fmt.Sprintf("%x", sha256.Sum256(b))
	return r, err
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
	on, _ := n.connection()
	n.mu.Lock()
	n.recipeSend = send // for the try that runs, if any: it tells how it ended
	first, busy := !on.Equal(n.recipesOn), n.applying != ""
	if first {
		for what := range n.noted {
			n.noted[what] = false
		}
	}
	n.mu.Unlock()
	if first && !busy {
		n.tellRecipe(send)
	}
	var chosen []byte
	var r recipe
	for _, raw := range f.Recipes {
		doc, kid, err := n.Keys.VerifyJSON(raw)
		if err != nil {
			n.Log.Warn("recipe ignored: signature", "err", err)
			continue
		}
		rc, err := readRecipe(doc)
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
	n.mu.Lock()
	n.recipesOn = on
	applying := chosen != nil && n.applying == r.doc
	n.pendingRc, n.listed = nil, r.doc // the frame is the whole list: what waited is chosen again below, or gone from the hub
	n.mu.Unlock()
	if chosen == nil || applying {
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
	try := n.lastTry(prev, r)
	if try == nil {
		n.setRecipeMsg(fmt.Sprintf("%s v%d waiting until the machine is idle", r.ID, r.Version))
	} else {
		notes := "the last try did not end"
		if prev.At.Equal(try.At) { // it did
			notes = prev.Notes
		}
		n.setRecipeMsg(failedMsg(r, notes, try))
		if !try.Again {
			return
		}
	}
	n.queueRecipe(chosen, try)
	n.startRecipe()
}

// report is what the hub hears of st.
func (st recipeState) report() hub.RecipeStatus {
	return hub.RecipeStatus{Type: hub.TypeRecipeSt, Recipe: st.ID, Version: st.Version, Status: st.Status, Notes: trunc(st.Notes, 1900)}
}

// tellRecipe sends the status of the last recipe again, once per connection: a link can be dead for a while before the
// node notices, so a status that was sent may not have arrived. The hub of an earlier pairing is another one.
func (n *Node) tellRecipe(send func(any) error) {
	st := n.readRecipeState()
	paired, _ := time.Parse(time.RFC3339, n.pairedAt())                       // zero: unknown
	if st.ID == "" || st.Status == "unknown-signer" || st.At.Before(paired) { // unknown-signer: the hub has no such status
		return
	}
	_ = send(st.report())
}

func (r recipe) key() string { return fmt.Sprintf("%s v%d", r.ID, r.Version) }

// queueRecipe keeps raw until the node serves, the hub is there and the wait after its last try (nil: none) is over.
func (n *Node) queueRecipe(raw []byte, try *recipeTry) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.pendingRc, n.recipeAt = raw, time.Time{}
	if try != nil {
		n.recipeAt = try.next()
	}
}

// connection tells the link's connections apart; up: it is connected, or there is no link yet (before Serve).
func (n *Node) connection() (since time.Time, up bool) {
	l := n.link.Load()
	if l == nil {
		return time.Time{}, true
	}
	st := l.Status()
	return st.Since, st.State == hub.StateConnected
}

// startRecipe applies the waiting recipe when it is due, the node serves and does not stop, and the hub is there and
// has sent its lists on this connection (they start with the trust updates and the revocations), as in the app.
func (n *Node) startRecipe() {
	on, up := n.connection()
	n.mu.Lock()
	due := up && on.Equal(n.recipesOn) && n.pendingRc != nil && n.applying == "" && !time.Now().Before(n.recipeAt)
	n.mu.Unlock()
	if due && n.serving.Load() && !n.stopping.Load() {
		go n.applyPendingRecipe()
	}
}

// noteRecipe says why a recipe is not for this node: once per run in the log and, with a status, once per connection to
// the hub.
func (n *Node) noteRecipe(r recipe, status, notes string, send func(any) error) {
	what := r.key() + status + notes
	n.mu.Lock()
	said, logged := n.noted[what]
	n.mu.Unlock()
	if said {
		return
	}
	if !logged {
		n.Log.Warn("recipe ignored: "+notes, "id", r.ID, "version", r.Version)
	}
	if send != nil && send(hub.RecipeStatus{Type: hub.TypeRecipeSt, Recipe: r.ID, Version: r.Version, Status: status, Notes: trunc(notes, 1900)}) != nil {
		return // said again after the next connect
	}
	n.mu.Lock()
	n.noted[what] = true
	n.mu.Unlock()
}

// failedMsg is the status text of a recipe that failed, with what happens next.
func failedMsg(r recipe, notes string, t *recipeTry) string {
	next := "not tried again before the recipe, the trusted publisher keys or the node change"
	if t.Again {
		next = "next try not before " + t.next().Format(time.RFC3339)
	}
	return fmt.Sprintf("%s failed: %s (%s)", r.key(), notes, next)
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
	if !n.applyMu.TryLock() { // one at a time; the loop in Serve starts the next one
		return
	}
	defer n.applyMu.Unlock()
	n.enforceMu.Lock() // no trust enforcement in the middle of an install (quarantine.go), except while it downloads
	defer n.enforceMu.Unlock()
	var doc map[string]any
	var kid string
	var r recipe
	n.mu.Lock()
	raw, err := n.pendingRc, error(nil)
	n.pendingRc = nil
	if raw != nil {
		if doc, kid, err = n.Keys.VerifyJSON(raw); err == nil {
			r, _ = readRecipe(doc)
			n.applying = r.doc
		}
	}
	n.mu.Unlock()
	if raw == nil || err != nil {
		return
	}
	ended := func() {
		n.mu.Lock()
		n.applying = ""
		n.mu.Unlock()
	}
	defer ended()
	send := func(v any) { // over the link that is up by then: a download may outlive the one the recipe came on
		n.mu.Lock()
		f := n.recipeSend
		n.mu.Unlock()
		if f != nil {
			_ = f(v)
		}
	}
	if l := n.revList(); l.RecipeRevoked(r.ID, int64(r.Version)) { // a list that came while it waited (enforceMu held)
		notes := fmt.Sprintf("revoked by list serial %d", l.Serial)
		st := recipeState{ID: r.ID, Version: r.Version, Status: "revoked", Notes: notes, At: time.Now(), SignedBy: kid}
		n.saveRecipeState(st)
		n.setRecipeMsg(fmt.Sprintf("%s v%d revoked: %s", r.ID, r.Version, notes))
		ended() // before the report, as below
		send(st.report())
		return
	}
	n.setRecipeMsg(fmt.Sprintf("%s v%d applying", r.ID, r.Version))
	// the try counts from its start: one that ends the node (a crash in the runtime, a stop) waits like a failed one
	st := n.readRecipeState()
	try := recipeTry{Doc: r.doc, Basis: n.recipeBasis(), Count: 1, At: time.Now(), Again: true}
	if last := n.lastTry(st, r); last != nil {
		try.Count += last.Count
	}
	st.Try = &try
	n.saveRecipeState(st)
	status, notes, tweaks, again := n.apply(r)
	if l := n.revList(); !n.Keys.Has(kid) { // the key was removed while it applied: never record it as applied
		status, notes, tweaks = "revoked", fmt.Sprintf("signed by publisher key %s, which this node no longer trusts", kid), nil
	} else if l.RecipeRevoked(r.ID, int64(r.Version)) { // a list that came during the download
		status, notes, tweaks = "revoked", fmt.Sprintf("revoked by list serial %d", l.Serial), nil
	}
	n.Log.Info("recipe done", "id", r.ID, "version", r.Version, "status", status, "notes", notes)
	if due := n.DueBenchmarks(false); len(due) > 0 {
		n.sendBenchmarks(due)
	}
	st = recipeState{ID: r.ID, Version: r.Version, Status: status, Notes: notes, At: time.Now(), Models: tweaks, SignedBy: kid}
	msg := fmt.Sprintf("%s v%d %s: %s", r.ID, r.Version, status, notes)
	if status == "failed" {
		try.At, try.Again = st.At, again
		st.Try = &try
	}
	n.saveRecipeState(st)
	n.mu.Lock()
	n.applying = ""                              // from here on a list with r queues it by itself
	if status == "failed" && n.listed == r.doc { // the hub neither took it back nor sent a newer one meanwhile
		msg = failedMsg(r, notes, &try)
		if again {
			n.pendingRc, n.recipeAt = raw, try.next()
		}
	}
	n.recipeMsg = msg
	n.mu.Unlock()
	send(st.report()) // saved and no longer applying: a connection that comes meanwhile tells it itself (onRecipes)
	n.nudge()         // new models
}

// sendBenchmarks sends due over the link that is up now; without one it is due again, and goes out with a next welcome.
func (n *Node) sendBenchmarks(due []hub.BenchResult) {
	n.mu.Lock()
	send := n.recipeSend
	n.mu.Unlock()
	if send == nil || send(hub.Benchmark{Type: hub.TypeBenchmark, Results: due}) != nil {
		n.BenchmarksUnsent(due)
	}
}

// apply installs the recipe's packages, loads them with its tweaks, applies node.config and runs the verify
// benchmark. again: a later try can succeed (recipeTry.Again).
func (n *Node) apply(r recipe) (status, notes string, tweaks map[string]runtime.LoadOptions, again bool) {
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
	in := &pkg.Installer{HTTP: dl.client(), Base: httpBase(n.Creds.WSURL), Token: n.Creds.Token, Root: n.Paths.Models(), Keys: n.Keys, Free: diskFree}
	tweaks = map[string]runtime.LoadOptions{}
	for _, m := range r.Models {
		_, note, err := in.Install(n.work, m.ID, string(m.Version))
		if err != nil {
			return "failed", strings.Join(append(log, m.ID+": "+err.Error()), "; "), nil, dl.again || errors.Is(err, syscall.ENOSPC)
		}
		log = append(log, note)
		p, err := pkg.Load(filepath.Join(n.Paths.Models(), m.ID), n.Keys, true)
		if err != nil {
			return "failed", strings.Join(append(log, m.ID+": "+err.Error()), "; "), nil, false
		}
		o := runtime.LoadOptions{Accelerators: m.Accelerators}
		for k, v := range m.Tweaks {
			switch k {
			case "numThreads":
				if p.Manifest.Task == pkg.TaskChat {
					log = append(log, m.ID+": tweak numThreads not used for a chat model (its package says threads)")
				} else if f, ok := v.(float64); ok && f >= 1 && f <= 64 {
					o.Threads = int(f)
				}
			default:
				log = append(log, m.ID+": tweak "+k+" not used on linux")
			}
		}
		if l := n.revList(); n.revokedPkg(p) { // revocation.go: never put into service, moved to quarantine (enforceMu is held)
			n.enforceRevocationsLocked()
			return "failed", strings.Join(append(log, fmt.Sprintf("%s: revoked by list serial %d", m.ID, l.Serial)), "; "), nil, false
		}
		tweaks[m.ID] = o
		if l, s := n.chat(m.ID); s == nil || l == nil || !l.Ready() || s.pkg.ManifestSHA256 != p.ManifestSHA256 { // a chat model that answers goes on
			n.install(p, o)
		}
		n.mu.Lock()
		s := n.slots[m.ID]
		n.mu.Unlock()
		why, again := s.err, s.lowRAM
		if p.Manifest.Task == pkg.TaskChat {
			if s.chat != nil {
				why = n.waitChat(s)
			}
			again = !s.gone.Load()
		}
		if p.SignedBy == "" || !n.Keys.Has(p.SignedBy) { // the key left while the model loaded
			n.mu.Lock()
			s := n.slots[m.ID]
			delete(n.slots, m.ID)
			n.mu.Unlock()
			if s != nil {
				n.unload(s)
			}
			return "failed", strings.Join(append(log, m.ID+": publisher key "+p.SignedBy+" is no longer trusted"), "; "), nil, false
		}
		if why != "" {
			return "failed", strings.Join(append(log, m.ID+": "+why), "; "), tweaks, again
		}
		notes := phoneOnlyNote(p.Manifest)
		if s.model != nil {
			notes = s.model.Notes
		}
		if notes != "" {
			log = append(log, m.ID+": "+notes)
		}
	}
	if v := r.Verify.Benchmark; v.Model != "" {
		l, _ := n.chat(v.Model)
		var res string
		var err error
		if l != nil {
			res, err = n.verifyChat(l, v.Expect)
		} else {
			res, err = n.verifyBench(v.Model, v.Expect)
		}
		if res != "" {
			log = append(log, res)
		}
		if err != nil {
			return "failed", strings.Join(append(log, err.Error()), "; "), tweaks, l != nil
		}
	}
	if !n.recipeModelsPresent(r) { // enforceMu was free at times
		return "failed", strings.Join(append(log, "a model was unloaded meanwhile: its publisher key was removed or it was revoked"), "; "), nil, false
	}
	return "applied", strings.Join(log, "; "), tweaks, false
}

// waitChat waits until the chat model of s has loaded, or says why it has not. Meanwhile it lets go of enforceMu, which its
// user holds, as a download does (newDownloads).
func (n *Node) waitChat(s *slot) string {
	n.enforceMu.Unlock()
	defer n.enforceMu.Lock()
	t := time.NewTicker(loadingEvery)
	defer t.Stop()
	for {
		st := s.chat.Status()
		switch {
		case s.gone.Load():
			return n.unservableWhy(s)
		case st.State == llm.StateLoaded:
			return ""
		case st.State == llm.StateError:
			return llm.RedactHome(st.Error) // the hub hears it
		case !st.Active || n.work.Err() != nil:
			n.mu.Lock()
			defer n.mu.Unlock()
			return "the node paused before the model had loaded: " + n.decision.Reason
		}
		select {
		case <-n.work.Done():
		case <-t.C:
		}
	}
}

// verifyChat asks the chat model for one short answer and says how fast it wrote it. It lets go of enforceMu as waitChat does.
func (n *Node) verifyChat(l *llm.Server, expect map[string]string) (string, error) {
	n.enforceMu.Unlock()
	defer n.enforceMu.Lock()
	other := false
	a := l.Chat(hub.WithOtherOwner(n.work, &other), []byte(`{"messages":[{"role":"user","content":"Count from 1 to 50."}],"max_tokens":64,"temperature":0}`),
		n.Settings.QueueSize, nil)
	var c struct {
		Timings struct {
			Tokens int     `json:"predicted_n"`
			Speed  float64 `json:"predicted_per_second"`
		} `json:"timings"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	err := json.Unmarshal(a.Body, &c)
	switch {
	case a.Status != 200:
		return "", fmt.Errorf("verify: %s", c.Error.Message)
	case err != nil || c.Timings.Tokens == 0:
		return "", fmt.Errorf("verify: model %s gave no answer", l.ID)
	}
	res := fmt.Sprintf("%d tokens at %.1f tokens per second (%s)", c.Timings.Tokens, c.Timings.Speed, l.Status().Backend)
	if len(expect) > 0 {
		res += ", expect not checked (for picture models)"
	}
	return res, nil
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
