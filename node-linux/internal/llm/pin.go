// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// PinFileName is the file in the node's state directory that keeps the chat models' pins: the SHA-256 of each
// model, mmproj and llama-server file, taken on first use or copied from config.json, with the size and times
// it had when it was last hashed (so a restart does not hash a large file again).
const PinFileName = "llm-pins.json"

// Hashes is a list of SHA-256 digests (64 lower-case hex digits). In JSON it is a string (one file) or a list
// (the shards of a split GGUF, in order).
type Hashes []string

// UnmarshalJSON accepts a string or a list of strings.
func (h *Hashes) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*h = nil
		if one != "" {
			*h = Hashes{one}
		}
		return nil
	}
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		return errors.New("sha256: a hex string or a list of them")
	}
	*h = list
	return nil
}

// MarshalJSON writes one digest as a string and several as a list.
func (h Hashes) MarshalJSON() ([]byte, error) {
	if len(h) == 1 {
		return json.Marshal(h[0])
	}
	return json.Marshal([]string(h))
}

var hexSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)

// shardRe matches the first file of a split GGUF ("model-00001-of-00003.gguf").
var shardRe = regexp.MustCompile(`-(\d{5})-of-(\d{5})\.gguf$`)

// ModelFiles are the files llama-server reads for model: model itself, and for the first shard of a split GGUF
// every shard in order.
func ModelFiles(model string) []string {
	m := shardRe.FindStringSubmatch(model)
	if m == nil || m[1] != "00001" {
		return []string{model}
	}
	n, _ := strconv.Atoi(m[2])
	base := model[:len(model)-len(m[0])]
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, fmt.Sprintf("%s-%05d-of-%s.gguf", base, i, m[2]))
	}
	return out
}

// Pins are the digests a model runs with.
type Pins struct {
	Model  []string `json:"model,omitempty"` // one per shard
	MMProj string   `json:"mmproj,omitempty"`
	Binary string   `json:"binary,omitempty"`
}

// Pin sources (Status.Pin).
const (
	PinConfig   = "config"    // every digest comes from config.json
	PinFirstUse = "first-use" // some were taken at the first start and kept in the state directory
	PinNone     = "unpinned"  // not checked yet, or no state directory to keep pins in
)

// PinError is a file that does not match its pin. The node does not retry: the file has to be put back, or the
// new digest set in config.json.
type PinError struct{ msg string }

func (e *PinError) Error() string { return e.msg }

type pinEntry struct {
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	MtimeMs int64  `json:"mtimeMs"`
	CtimeNs int64  `json:"ctimeNs,omitempty"`
	At      string `json:"pinnedAt,omitempty"`
}

// pinDoc is the pin file: model id → absolute file path → entry.
type pinDoc map[string]map[string]pinEntry

var pinMu sync.Mutex // the pin file is shared by every chat model of the node

type pinTarget struct {
	role, path, want string
}

func (c Config) pinTargets(bin string) ([]pinTarget, error) {
	files := ModelFiles(c.Model)
	if len(c.SHA256) > 0 && len(c.SHA256) != len(files) {
		return nil, &PinError{fmt.Sprintf("llm %s: sha256 has %d digest(s), but the model has %d file(s)", c.ID, len(c.SHA256), len(files))}
	}
	var out []pinTarget
	for i, f := range files {
		role := "model"
		if len(files) > 1 {
			role = fmt.Sprintf("model shard %d/%d", i+1, len(files))
		}
		t := pinTarget{role: role, path: f}
		if len(c.SHA256) > 0 {
			t.want = c.SHA256[i]
		}
		out = append(out, t)
	}
	if c.MMProj != "" {
		out = append(out, pinTarget{role: "mmproj", path: c.MMProj, want: c.MMProjSHA256})
	}
	out = append(out, pinTarget{role: "llama-server", path: bin, want: c.BinarySHA256})
	for i := range out {
		if a, err := filepath.Abs(out[i].path); err == nil {
			out[i].path = a
		}
	}
	return out, nil
}

// Verify checks the model (every shard), the mmproj and the llama-server binary bin against their pins before
// the node starts llama-server. A digest in config.json is the pin; without one the digest taken at the first
// start is (trust on first use), kept in stateFile. Each check is cached there as digest, size and times, so an
// unchanged file is not hashed again. A mismatch is a *PinError. An empty stateFile checks only the digests in
// config.json, without a cache.
func Verify(c Config, bin, stateFile string, log *slog.Logger) (Pins, string, error) {
	return verify(c, bin, stateFile, log, false)
}

// PinNow hashes the files of c as they are now and records them in stateFile (when not empty), replacing older
// entries of c.ID; `kinherd-node up` writes the result into config.json.
func PinNow(c Config, bin, stateFile string) (Pins, error) {
	c.SHA256, c.MMProjSHA256, c.BinarySHA256 = nil, "", ""
	p, _, err := verify(c, bin, stateFile, nil, true)
	return p, err
}

func verify(c Config, bin, stateFile string, log *slog.Logger, fresh bool) (Pins, string, error) {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ts, err := c.pinTargets(bin)
	if err != nil {
		return Pins{}, "", err
	}
	pinMu.Lock()
	defer pinMu.Unlock()
	doc := pinDoc{}
	if stateFile != "" {
		if b, err := os.ReadFile(stateFile); err == nil {
			if err := json.Unmarshal(b, &doc); err != nil {
				return Pins{}, "", &PinError{fmt.Sprintf("%s is corrupt (%v): fix or delete it", stateFile, err)}
			}
		}
	}
	old := doc[c.ID]
	if fresh {
		old = nil
	}
	next := map[string]pinEntry{}
	var pins Pins
	source, changed := PinConfig, fresh
	for _, t := range ts {
		if stateFile == "" && t.want == "" && !fresh {
			source = PinNone
			continue // nowhere to keep a pin
		}
		st, err := os.Stat(t.path)
		if err != nil {
			return Pins{}, "", fmt.Errorf("%s: %w", t.role, err)
		}
		e, had := old[t.path]
		stamp := pinEntry{Size: st.Size(), MtimeMs: st.ModTime().UnixMilli(), CtimeNs: ctimeNs(st)}
		cached := had && e.Size == stamp.Size && e.MtimeMs == stamp.MtimeMs && e.CtimeNs == stamp.CtimeNs &&
			(t.want == "" || t.want == e.SHA256)
		got := e.SHA256
		if !cached {
			if got, err = fileSHA256(t.path); err != nil {
				return Pins{}, "", fmt.Errorf("%s: %w", t.role, err)
			}
		}
		switch {
		case t.want != "" && got != t.want:
			return Pins{}, "", &PinError{fmt.Sprintf("%s %s: sha256 mismatch (config.json %s…, file %s…); refusing to start llama-server",
				t.role, t.path, t.want[:12], got[:12])}
		case t.want == "" && had && got != e.SHA256:
			return Pins{}, "", &PinError{fmt.Sprintf("%s %s changed since it was pinned on first use (pinned %s…, file now %s); "+
				"refusing to start llama-server. If you replaced it on purpose, set its digest in config.json or delete %s",
				t.role, t.path, e.SHA256[:12], got, stateFile)}
		case t.want == "" && !had:
			if !fresh {
				log.Warn("chat model file pinned on first use", "role", t.role, "path", t.path, "sha256", got)
			}
			stamp.At = time.Now().UTC().Format(time.RFC3339)
		default:
			stamp.At = e.At
		}
		if t.want == "" {
			source = firstUse(source)
		}
		stamp.SHA256 = got
		if !cached || !had {
			changed = true
		}
		next[t.path] = stamp
		switch {
		case t.role == "mmproj":
			pins.MMProj = got
		case t.role == "llama-server":
			pins.Binary = got
		default:
			pins.Model = append(pins.Model, got)
		}
	}
	if len(next) != len(old) {
		changed = true // a file is no longer used (a changed path in config.json)
	}
	if stateFile != "" && changed {
		doc[c.ID] = next
		if err := writePins(stateFile, doc); err != nil {
			log.Warn("could not save the chat model pins", "file", stateFile, "err", err)
			if source == PinFirstUse {
				return Pins{}, "", fmt.Errorf("saving the first-use pins: %w", err)
			}
		}
	}
	return pins, source, nil
}

func firstUse(s string) string {
	if s == PinNone {
		return s
	}
	return PinFirstUse
}

// StoredPins are the pins of c: config.json's digests, else those kept in stateFile (empty when none).
func StoredPins(c Config, stateFile string) Pins {
	p := Pins{Model: c.SHA256, MMProj: c.MMProjSHA256, Binary: c.BinarySHA256}
	bin := c.binary()
	if b, err := exec.LookPath(bin); err == nil {
		bin = b
	}
	ts, err := c.pinTargets(bin)
	if err != nil || stateFile == "" {
		return p
	}
	pinMu.Lock()
	doc := pinDoc{}
	if b, err := os.ReadFile(stateFile); err == nil {
		_ = json.Unmarshal(b, &doc)
	}
	pinMu.Unlock()
	var model []string
	for _, t := range ts {
		e, ok := doc[c.ID][t.path]
		if !ok {
			continue
		}
		switch t.role {
		case "mmproj":
			if p.MMProj == "" {
				p.MMProj = e.SHA256
			}
		case "llama-server":
			if p.Binary == "" {
				p.Binary = e.SHA256
			}
		default:
			model = append(model, e.SHA256)
		}
	}
	if len(p.Model) == 0 && len(model) == len(ModelFiles(c.Model)) {
		p.Model = model
	}
	return p
}

func writePins(path string, doc pinDoc) error {
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
