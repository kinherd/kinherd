// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"crypto/rand"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// PinFileName is the file in the node's state directory that keeps the chat models' first-use pins: the SHA-256
// of each model, mmproj, draft, llama-server and library file, with the size, times, device and inode it had when it was
// last hashed (so a restart does not hash a large file again).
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

// libRe matches shared libraries and ggml backend plugins: libggml-cuda.so, libllama.so.0, libmtmd.dylib.
var libRe = regexp.MustCompile(`\.(so|dylib)(\.[0-9]+)*$`)

// llamaLibs are the libraries pinned from the lib directory next to the binary's (which may be a shared one such
// as /usr/lib): llama.cpp's own.
var llamaLibs = []string{"libllama", "libggml", "libmtmd"}

// Pins are the digests a model runs with.
type Pins struct {
	Model     []string          `json:"model,omitempty"` // one per shard
	MMProj    string            `json:"mmproj,omitempty"`
	Draft     string            `json:"draft,omitempty"`
	Lora      string            `json:"lora,omitempty"`
	Binary    string            `json:"binary,omitempty"`
	Libraries map[string]string `json:"libraries,omitempty"` // file name → digest
}

// Pin sources (Status.Pin).
const (
	PinConfig   = "config"    // every digest comes from config.json
	PinFirstUse = "first-use" // some are taken at the first start and kept in the state directory
	PinNone     = "unpinned"  // no digests in config.json and no state directory to keep pins in
)

// PinSource says where c's digests come from: config.json when it has the model's, the binary's (which covers
// its libraries through librarySha256) and the mmproj's; else first-use pins in stateFile.
func (c Config) PinSource(stateFile string) string {
	switch {
	case len(c.SHA256) > 0 && c.BinarySHA256 != "" && (c.MMProj == "" || c.MMProjSHA256 != "") && (c.Draft == "" || c.DraftSHA256 != "") &&
		(c.Lora == "" || c.LoraSHA256 != ""):
		return PinConfig
	case stateFile != "":
		return PinFirstUse
	}
	return PinNone
}

// RefusedError is a reason the node does not start llama-server and does not retry until it restarts: a file
// that does not match its pin, unsafe permissions, or a llama.cpp config file it cannot control. A passing one (a
// slow or hung file system, loaded files that could not be listed) is tried again at the next resume.
type RefusedError struct {
	msg     string
	passing bool
	step    <-chan struct{} // closed when the file system step given up on is over; nil without one
}

func (e *RefusedError) Error() string { return e.msg }

func refused(format string, a ...any) error { return &RefusedError{msg: fmt.Sprintf(format, a...)} }

// refusedForNow is a passing refusal; step is closed when the step given up on is over (nil without one).
func refusedForNow(step <-chan struct{}, format string, a ...any) error {
	return &RefusedError{msg: fmt.Sprintf(format, a...) + "; pause and resume, or restart the node, to try again", passing: true, step: step}
}

// fileID is filled in by idOf (fileid_*.go).
type fileID struct {
	Ctime, Dev, Ino int64
	UID, GID        int
	ok              bool
}

// stamp is what a check remembers about a file.
type stamp struct {
	Size    int64 `json:"size"`
	MtimeMs int64 `json:"mtimeMs"`
	CtimeNs int64 `json:"ctimeNs,omitempty"`
	Dev     int64 `json:"dev,omitempty"`
	Ino     int64 `json:"ino,omitempty"`
}

func stampOf(fi os.FileInfo) (stamp, bool) {
	id := idOf(fi)
	return stamp{Size: fi.Size(), MtimeMs: fi.ModTime().UnixMilli(), CtimeNs: id.Ctime, Dev: id.Dev, Ino: id.Ino}, id.ok
}

type pinEntry struct {
	SHA256 string `json:"sha256"`
	Config string `json:"config,omitempty"` // the path as config.json has it ("llama-server" for $PATH)
	From   string `json:"from"`             // that path made absolute (found on $PATH); the binary's for its libraries
	Path   string `json:"path"`             // the file hashed (symlinks resolved)
	stamp
	At string `json:"pinnedAt,omitempty"`
}

// pinDoc is the pin file: model id → role ("model", "model shard 2/3", "mmproj", "llama-server",
// "library libggml.so") → entry.
type pinDoc map[string]map[string]pinEntry

var (
	pinMu sync.Mutex // the pin file is shared by every chat model of the node (lockPins: also other processes)
	// pinHolder is the id of the model whose check holds pinMu (nil when none): status names it to the models
	// that wait for it.
	pinHolder atomic.Pointer[string]
	// hashedHere remembers the files this process hashed against a config.json digest: such a digest is checked
	// by reading the file at least once per process, never only from the pin file's cache.
	hashedHere = map[string]stamp{}
)

type pinTarget struct {
	role, cfg, from, path, want string
	lib                         bool
}

// Watch is a file llama-server runs, as it was checked; Changed compares it again while llama-server runs.
type Watch struct {
	Role string
	From string // the path as named (symlinks kept); "" when Path was found by a directory scan
	Path string // the real file, or a scanned directory
	st   stamp
	ok   bool
	// a scanned directory: its kind and listing (runtimeFiles); a new or changed entry is a change
	dir     bool
	kind    string
	entries map[string]stamp
	absent  bool // the directory did not exist
}

// ResolveBinary is the llama-server executable c runs, as an absolute path (symlinks kept).
func (c Config) ResolveBinary() (string, error) {
	bin, err := exec.LookPath(c.binary())
	if err != nil {
		return "", fmt.Errorf("llama-server not found (%s): install llama.cpp or set llm[].binary (docs/LLM.md)", c.binary())
	}
	return filepath.Abs(bin)
}

// RealFiles are the resolved paths the node starts llama-server with: the binary, the model (its first shard),
// the mmproj and the draft ("" without one), from Verify's watch list.
func RealFiles(ws []Watch) (bin, model, mmproj, draft string) {
	for _, w := range ws {
		switch {
		case w.Role == "llama-server":
			bin = w.Path
		case w.Role == "model" || strings.HasPrefix(w.Role, "model shard 1/"):
			model = w.Path
		case w.Role == "mmproj":
			mmproj = w.Path
		case w.Role == "draft":
			draft = w.Path
		}
	}
	return bin, model, mmproj, draft
}

// RealLora is the resolved path of the lora adapter from Verify's watch list ("" without one).
func RealLora(ws []Watch) string {
	for _, w := range ws {
		if w.Role == "lora" {
			return w.Path
		}
	}
	return ""
}

func (c Config) pinTargets(bin string) ([]pinTarget, []scanDir, error) {
	files := ModelFiles(c.Model)
	if len(c.SHA256) > 0 && len(c.SHA256) != len(files) {
		return nil, nil, refused("llm %s: sha256 has %d digest(s), but the model has %d file(s)", c.ID, len(c.SHA256), len(files))
	}
	var out []pinTarget
	add := func(role, cfg, from, want string) error {
		from, err := filepath.Abs(from)
		if err != nil {
			return err
		}
		real, err := filepath.EvalSymlinks(from)
		if err != nil {
			return fmt.Errorf("%s: %w", role, err)
		}
		out = append(out, pinTarget{role: role, cfg: cfg, from: from, path: real, want: want})
		return nil
	}
	for i, f := range files {
		role, want := "model", ""
		if len(files) > 1 {
			role = fmt.Sprintf("model shard %d/%d", i+1, len(files))
		}
		if len(c.SHA256) > 0 {
			want = c.SHA256[i]
		}
		if err := add(role, f, f, want); err != nil {
			return nil, nil, err
		}
	}
	if len(files) > 1 { // llama-server finds the other shards next to the first one, by name
		real := make([]string, len(files))
		for i := range files {
			real[i] = out[i].path
		}
		if !slices.Equal(ModelFiles(real[0]), real) {
			return nil, nil, refused("llm %s: the shards of a split model must resolve to one directory with their shard names (%s)",
				c.ID, strings.Join(real, ", "))
		}
	}
	if c.MMProj != "" {
		if err := add("mmproj", c.MMProj, c.MMProj, c.MMProjSHA256); err != nil {
			return nil, nil, err
		}
	}
	if c.Draft != "" {
		if err := add("draft", c.Draft, c.Draft, c.DraftSHA256); err != nil {
			return nil, nil, err
		}
	}
	if c.Lora != "" {
		if err := add("lora", c.Lora, c.Lora, c.LoraSHA256); err != nil {
			return nil, nil, err
		}
		if err := loraPathOK(c.ID, out[len(out)-1].path); err != nil { // the file llama-server gets is the resolved one
			return nil, nil, refused("%v", err)
		}
	}
	if err := add("llama-server", c.binary(), bin, c.BinarySHA256); err != nil {
		return nil, nil, err
	}
	binT := out[len(out)-1]
	libs, dirs, err := runtimeFiles(binT.path)
	if err != nil {
		return nil, nil, err
	}
	for _, l := range libs {
		name := filepath.Base(l)
		want := ""
		if c.BinarySHA256 != "" { // config.json pins the binary: its librarySha256 is the whole set
			if want = c.LibrarySHA256[name]; want == "" {
				return nil, nil, refused("llm %s: %s, which llama-server loads, is not in librarySha256; refusing to start llama-server", c.ID, l)
			}
		}
		out = append(out, pinTarget{role: "library " + name, cfg: binT.cfg, from: binT.from, path: l, want: want, lib: true})
	}
	if c.BinarySHA256 != "" {
		have := map[string]bool{}
		for _, l := range libs {
			have[filepath.Base(l)] = true
		}
		for name := range c.LibrarySHA256 {
			if !have[name] {
				return nil, nil, refused("llm %s: library %s of librarySha256 is missing; refusing to start llama-server", c.ID, name)
			}
		}
	}
	return out, dirs, nil
}

func hasPrefix(s string, ps []string) bool {
	for _, p := range ps {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// permProblem judges one file or directory (path, as the messages name it): refused when it belongs to another
// user than this one or root, or others may write it (a root-owned sticky directory such as /tmp excepted); a
// warning when its group may write it and that group is not the owner's private group (groupWrite; checkPerms
// refuses that too where it is strict).
func permProblem(fi os.FileInfo, uid int, path string) (refuse, warn string) {
	id := idOf(fi)
	if !id.ok {
		return "", "" // not known on this system
	}
	mode := fi.Mode()
	switch {
	case id.UID != uid && id.UID != 0:
		return fmt.Sprintf("is owned by another user (uid %d)", id.UID), ""
	case mode&os.ModeSymlink != 0: // a symlink's own mode bits mean nothing (always 0777 on Linux); its directory decides
		return "", ""
	case mode.Perm()&0o002 != 0 && !(fi.IsDir() && mode&os.ModeSticky != 0 && id.UID == 0):
		return "is writable by others (chmod o-w)", ""
	case mode.Perm()&0o020 != 0 && !(fi.IsDir() && mode&os.ModeSticky != 0 && id.UID == 0):
		if ok, problem := groupWrite(mode.Perm(), id.UID, id.GID, path); !ok {
			return "", problem
		}
	}
	return "", ""
}

// checkPerms checks path, every directory above it, and every hop on the way to it from from (the path as named:
// each symlink, each directory a symlink's target is resolved in, one component at a time) with permProblem,
// like ssh's StrictModes. It returns the warnings. With strict (why) group-writable is refused too, with why as
// the advice.
func checkPerms(role, from, path, strict string) ([]string, error) {
	uid := os.Getuid()
	var warns []string
	seen := map[string]bool{}
	judge := func(p string) error {
		if seen[p] {
			return nil
		}
		seen[p] = true
		fi, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("%s: %w", role, err)
		}
		real := p // by its real path, so warnings about one directory reached two ways are one
		if fi.Mode()&os.ModeSymlink == 0 {
			if r, err := filepath.EvalSymlinks(p); err == nil {
				real = r
			}
		}
		what := real
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			what = "symlink " + p // the symlink itself, not where it points
		case fi.IsDir():
			what = "directory " + real
		}
		r, w := permProblem(fi, uid, real)
		if r != "" {
			return refused("%s: %s %s; refusing to start llama-server", role, what, r)
		}
		if w != "" && strict != "" {
			return refused("%s: %s %s; %s", role, what, w, strict)
		}
		if w != "" {
			warns = append(warns, what+" "+w)
		}
		return nil
	}
	up := func(p string) error { // p and every directory above it
		for {
			if err := judge(p); err != nil {
				return err
			}
			parent := filepath.Dir(p)
			if parent == p {
				return nil
			}
			p = parent
		}
	}
	if err := up(path); err != nil {
		return nil, err
	}
	if from != "" && from != path {
		hops, err := resolveHops(from)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", role, err)
		}
		for _, h := range hops {
			if err := up(h); err != nil {
				return nil, err
			}
		}
	}
	return warns, nil
}

// resolveHops resolves p one component at a time and returns every path it looks at: each prefix, each symlink
// and each target a symlink is followed to (at most 40 symlinks).
func resolveHops(p string) ([]string, error) {
	var hops []string
	links := 0
	var walk func(cur string, rest []string) (string, error)
	walk = func(cur string, rest []string) (string, error) {
		for len(rest) > 0 {
			next := filepath.Join(cur, rest[0])
			rest = rest[1:]
			hops = append(hops, next)
			fi, err := os.Lstat(next)
			if err != nil {
				return "", err
			}
			if fi.Mode()&os.ModeSymlink == 0 {
				cur = next
				continue
			}
			if links++; links > 40 {
				return "", fmt.Errorf("%s: too many symlinks", p)
			}
			t, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			start := cur
			if filepath.IsAbs(t) {
				start = "/"
			}
			if cur, err = walk(start, strings.Split(strings.Trim(filepath.Clean(t), "/"), "/")); err != nil {
				return "", err
			}
		}
		return cur, nil
	}
	_, err := walk("/", strings.Split(strings.Trim(filepath.Clean(p), "/"), "/"))
	return hops, err
}

// Verify checks the model (every shard), the mmproj, the draft, the llama-server binary bin and the files it loads
// (runtimeFiles) against their pins before the node starts llama-server, and their permissions (checkPerms). A
// digest in config.json is the pin; it is checked by reading the file once per process, then while the file keeps
// its size, times, device and inode. Without one the digest taken at the first start is the pin (trust on first
// use), kept in stateFile with those details, so an unchanged file is not hashed again after a restart. A
// mismatch is a *RefusedError. An empty stateFile checks only the digests in config.json. It returns the
// digests, every file as checked, and the permission warnings.
func Verify(c Config, bin, stateFile string, log *slog.Logger) (Pins, []Watch, []string, error) {
	return verify(context.Background(), nil, c, bin, stateFile, log, modeStart)
}

// verifyStart is Verify for a start: it ends early when ctx ends (a pause, a later start, no progress), and it
// reports its progress to pr.
func verifyStart(ctx context.Context, pr *progress, c Config, bin, stateFile string, log *slog.Logger) (Pins, []Watch, []string, error) {
	return verify(ctx, pr, c, bin, stateFile, log, modeStart)
}

// progress is how far a start's check of its files got: when it last read bytes or moved to the next file. It
// is not stalled while it waits for another model's check (one hashes at a time per node: pinMu).
type progress struct {
	last    atomic.Int64 // unix nanoseconds
	waiting atomic.Int32
	onPinMu atomic.Bool // waiting for pinMu: another model's check holds it (pinHolder)
}

// waitingFor is the model whose file check this one waits for (pinMu), or "".
func (p *progress) waitingFor() string {
	if p == nil || !p.onPinMu.Load() {
		return ""
	}
	if h := pinHolder.Load(); h != nil {
		return *h
	}
	return ""
}

func (p *progress) tick() {
	if p != nil {
		p.last.Store(time.Now().UnixNano())
	}
}

// wait runs f, which waits for another check, without counting the wait as a stall.
func (p *progress) wait(f func()) {
	if p == nil {
		f()
		return
	}
	p.waiting.Add(1)
	defer func() { p.tick(); p.waiting.Add(-1) }()
	f()
}

// stalled reports whether nothing moved for d (not while waiting).
func (p *progress) stalled(d time.Duration) bool {
	return p.waiting.Load() == 0 && time.Since(time.Unix(0, p.last.Load())) > d
}

// VerifyReadOnly is Verify without taking first-use pins or writing the pin file: a file that is not pinned yet
// is an error (`kinherd-node gates`).
func VerifyReadOnly(c Config, bin, stateFile string) (Pins, error) {
	p, _, _, err := verify(context.Background(), nil, c, bin, stateFile, nil, modeReadOnly)
	return p, err
}

const (
	modeStart    = iota // before a start: check, pin on first use
	modeFresh           // PinNow: the files as they are now become the pins
	modeReadOnly        // check only
)

// PinNow hashes the files of c as they are now and records them in stateFile (when not empty) as c.ID's pins,
// replacing older ones; `kinherd-node up` and `kinherd-node pin --reset` use it.
func PinNow(c Config, bin, stateFile string) (Pins, error) {
	c.SHA256, c.MMProjSHA256, c.DraftSHA256, c.LoraSHA256, c.BinarySHA256, c.LibrarySHA256 = nil, "", "", "", "", nil
	p, _, _, err := verify(context.Background(), nil, c, bin, stateFile, nil, modeFresh)
	return p, err
}

// sameSource reports whether pin entry e is for the file t names: config.json names the same path. Entries of
// an earlier version have no Config and are matched by From.
func sameSource(e pinEntry, t pinTarget) bool {
	if e.Config == "" {
		return e.From == t.from
	}
	return e.Config == t.cfg
}

func verify(ctx context.Context, pr *progress, c Config, bin, stateFile string, log *slog.Logger, mode int) (Pins, []Watch, []string, error) {
	pr.tick()
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	fresh := mode == modeFresh
	ts, dirs, err := c.pinTargets(bin)
	if err != nil {
		return Pins{}, nil, nil, err
	}
	pr.wait(func() { // one model's files are hashed at a time: they often share a disk
		if pr != nil {
			pr.onPinMu.Store(true)
			defer pr.onPinMu.Store(false)
		}
		pinMu.Lock()
	})
	defer pinMu.Unlock()
	id := c.ID
	pinHolder.Store(&id)
	defer pinHolder.Store(nil)
	if err := ctx.Err(); err != nil {
		return Pins{}, nil, nil, err
	}
	doc := pinDoc{}
	if stateFile != "" {
		var unlock func()
		pr.wait(func() { unlock, err = lockPins(stateFile) })
		if err != nil {
			return Pins{}, nil, nil, err
		}
		defer unlock()
		if doc, err = readPins(stateFile); err != nil {
			return Pins{}, nil, nil, err
		}
	}
	old := doc[c.ID]
	if fresh {
		old = nil
	}
	// libraries are pinned together with the binary: once it is, a library that was not there is refused
	libsPinned := false
	for _, t := range ts {
		if e, ok := old["llama-server"]; ok && t.role == "llama-server" && sameSource(e, t) {
			libsPinned = true
		}
	}
	next := map[string]pinEntry{}
	var pins Pins
	var watch []Watch
	var warns []string
	seenWarn := map[string]bool{}
	addWarns := func(ws []string) {
		for _, w := range ws {
			if !seenWarn[w] {
				seenWarn[w] = true
				warns = append(warns, w)
			}
		}
	}
	// the scanned directories: a group-writable one could get a new plugin; refused unless config.json pins the
	// libraries
	// group-writable code (the binary, its libraries and plugin directories) needs digests in config.json: a
	// swap is then caught, though only after llama-server may have run it. pin --reset writes them.
	codeStrict := ""
	if !fresh && c.BinarySHA256 == "" {
		codeStrict = fmt.Sprintf("group-writable code needs its digests in config.json otherwise: "+
			"`kinherd-node pin --reset %s` writes them", c.ID)
	}
	for _, d := range dirs {
		if d.Absent {
			watch = append(watch, Watch{Role: "plugin directory", Path: d.Path, dir: true, absent: true})
			continue
		}
		w, err := checkPerms("plugin directory", "", d.Path, codeStrict)
		if err != nil {
			return Pins{}, nil, nil, err
		}
		addWarns(w)
		ds, ents, err := listing(d)
		if err != nil {
			return Pins{}, nil, nil, fmt.Errorf("plugin directory %s: %w", d.Path, err)
		}
		watch = append(watch, Watch{Role: "plugin directory", Path: d.Path, st: ds, ok: true, dir: true, kind: d.Kind, entries: ents})
	}
	changed, unpinned := fresh, false
	for _, t := range ts {
		pr.tick()
		if err := ctx.Err(); err != nil {
			return Pins{}, nil, nil, err
		}
		e, had := old[t.role]
		if had && !sameSource(e, t) {
			had = false // config.json names another file now: pin that one
		}
		// a model, mmproj or draft: group-writable is refused only while a pin is taken on first use (a group member could
		// swap the file before the first hash); once pinned the digest catches a swap. Code: codeStrict.
		strict := codeStrict
		if t.role != "llama-server" && !t.lib {
			strict = ""
			if !fresh && t.want == "" && stateFile != "" && !had {
				strict = "refusing to pin it on first use; or set its digests in config.json (`kinherd-node pin --reset " + c.ID + "` writes them)"
			}
		}
		w, err := checkPerms(t.role, t.from, t.path, strict)
		if err != nil {
			return Pins{}, nil, nil, err
		}
		addWarns(w)
		fi, err := os.Stat(t.path)
		if err != nil {
			return Pins{}, nil, nil, fmt.Errorf("%s: %w", t.role, err)
		}
		st, known := stampOf(fi)
		from := t.from
		if t.lib {
			from = "" // found by a scan: Path is what is watched
		}
		watch = append(watch, Watch{Role: t.role, From: from, Path: t.path, st: st, ok: known})
		if stateFile == "" && t.want == "" && !fresh {
			unpinned = true
			continue // nowhere to keep a pin
		}
		switch {
		case had && !t.lib && e.Config != "" && e.From != t.from:
			return Pins{}, nil, nil, refused("%s %q now resolves to %s (pinned: %s); refusing to start llama-server. "+
				"If that is intended, run `kinherd-node pin --reset %s`", t.role, t.cfg, t.from, e.From, c.ID)
		}
		var got string
		switch {
		case t.want != "" && known && hashedHere[t.path+"\x00"+t.want] == st:
			got = t.want
		case t.want == "" && had && known && e.Path == t.path && e.stamp == st:
			got = e.SHA256
		default:
			if got, err = fileSHA256(ctx, pr, t.path); err != nil {
				return Pins{}, nil, nil, fmt.Errorf("%s: %w", t.role, err)
			}
		}
		ne := pinEntry{SHA256: got, Config: t.cfg, From: t.from, Path: t.path, stamp: st, At: e.At}
		switch {
		case t.want != "" && got != t.want:
			return Pins{}, nil, nil, refused("%s %s: sha256 mismatch (config.json %s…, file %s…); refusing to start llama-server",
				t.role, t.path, t.want[:12], got[:12])
		case t.want != "":
			hashedHere[t.path+"\x00"+t.want] = st
		case had && got != e.SHA256:
			return Pins{}, nil, nil, refused("%s %s changed since it was pinned on first use (pinned %s…, file now %s…); "+
				"refusing to start llama-server. After an intended upgrade run `kinherd-node pin --reset %s`",
				t.role, t.path, e.SHA256[:12], got[:12], c.ID)
		case !had && t.lib && libsPinned:
			return Pins{}, nil, nil, refused("%s %s appeared since llama-server was pinned on first use; refusing to start llama-server. "+
				"After an intended upgrade run `kinherd-node pin --reset %s`", t.role, t.path, c.ID)
		case !had && mode == modeReadOnly:
			return Pins{}, nil, nil, fmt.Errorf("%s %s is not pinned yet: start the node first (it pins on first use) "+
				"or set the digests in config.json (`kinherd-node pin --reset`)", t.role, t.path)
		case !had:
			if !fresh {
				log.Warn("chat model file pinned on first use", "role", t.role, "path", t.path, "sha256", got)
			}
			ne.At = time.Now().UTC().Format(time.RFC3339)
		}
		if !had || e != ne {
			changed = true
		}
		next[t.role] = ne
		switch {
		case t.role == "mmproj":
			pins.MMProj = got
		case t.role == "draft":
			pins.Draft = got
		case t.role == "lora":
			pins.Lora = got
		case t.role == "llama-server":
			pins.Binary = got
		case t.lib:
			if pins.Libraries == nil {
				pins.Libraries = map[string]string{}
			}
			pins.Libraries[filepath.Base(t.path)] = got
		default:
			pins.Model = append(pins.Model, got)
		}
	}
	if unpinned {
		log.Warn("chat model files not pinned: no digests in config.json and no state directory for first-use pins")
	}
	for _, w := range warns {
		log.Warn("chat model file permissions", "warning", w)
	}
	if len(next) != len(old) {
		changed = true // a file is no longer used
	}
	if stateFile != "" && changed && len(next) > 0 && mode != modeReadOnly {
		doc[c.ID] = next
		if err := writePins(stateFile, doc); err != nil {
			return Pins{}, nil, nil, fmt.Errorf("saving the chat model pins: %w", err)
		}
	}
	return pins, watch, warns, nil
}

// Changed reports the first watched file that is no longer the one checked (another target of its symlinks, or
// another size, times, device or inode) as a *RefusedError, nil when none changed.
func Changed(ws []Watch) error {
	for _, w := range ws {
		if w.dir && w.absent {
			if _, err := os.Lstat(w.Path); !errors.Is(err, os.ErrNotExist) {
				return refused("plugin directory %s appeared; stopped llama-server", w.Path)
			}
			continue
		}
		if w.dir {
			ds, ents, err := listing(scanDir{Path: w.Path, Kind: w.kind})
			if err != nil || ds != w.st {
				return refused("plugin directory %s changed (%v); stopped llama-server", w.Path, err)
			}
			for n, st := range ents {
				if old, ok := w.entries[n]; !ok || old != st {
					return refused("%s in plugin directory %s is new or changed; stopped llama-server", n, w.Path)
				}
			}
			for n := range w.entries {
				if _, ok := ents[n]; !ok {
					return refused("%s in plugin directory %s is gone; stopped llama-server", n, w.Path)
				}
			}
			continue
		}
		if w.From != "" {
			if real, err := filepath.EvalSymlinks(w.From); err != nil || real != w.Path {
				return refused("%s %s now resolves to another file while llama-server runs; stopped it", w.Role, w.From)
			}
		}
		fi, err := os.Stat(w.Path)
		if err != nil {
			return refused("%s %s is gone while llama-server runs: %v", w.Role, w.Path, err)
		}
		st, _ := stampOf(fi)
		if st != w.st || (!w.ok && (st.Size != w.st.Size || st.MtimeMs != w.st.MtimeMs)) {
			return refused("%s %s changed while llama-server ran; stopped it", w.Role, w.Path)
		}
	}
	return nil
}

// StoredPins are the pins of c kept in stateFile (first-use pins), empty when none.
func StoredPins(c Config, stateFile string) (Pins, error) {
	pinMu.Lock()
	defer pinMu.Unlock()
	unlock, err := lockPins(stateFile)
	if err != nil {
		return Pins{}, err
	}
	defer unlock()
	doc, err := readPins(stateFile)
	if err != nil {
		return Pins{}, err
	}
	var p Pins
	shards := map[int]string{}
	for r, e := range doc[c.ID] {
		var i, n int
		switch {
		case r == "mmproj":
			p.MMProj = e.SHA256
		case r == "draft":
			p.Draft = e.SHA256
		case r == "lora":
			p.Lora = e.SHA256
		case r == "llama-server":
			p.Binary = e.SHA256
		case strings.HasPrefix(r, "library "):
			if p.Libraries == nil {
				p.Libraries = map[string]string{}
			}
			p.Libraries[strings.TrimPrefix(r, "library ")] = e.SHA256
		case r == "model":
			shards[1] = e.SHA256
		default:
			if _, err := fmt.Sscanf(r, "model shard %d/%d", &i, &n); err == nil {
				shards[i] = e.SHA256
			}
		}
	}
	for i := 1; shards[i] != ""; i++ {
		p.Model = append(p.Model, shards[i])
	}
	return p, nil
}

// ForgetPins removes c's first-use pins from stateFile.
func ForgetPins(id, stateFile string) error {
	pinMu.Lock()
	defer pinMu.Unlock()
	unlock, err := lockPins(stateFile)
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := readPins(stateFile)
	if err != nil {
		return err
	}
	if _, ok := doc[id]; !ok {
		return nil
	}
	delete(doc, id)
	return writePins(stateFile, doc)
}

// checkStateDir refuses a state directory someone else could write to.
func checkStateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	id := idOf(fi)
	switch {
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case id.ok && id.UID != os.Getuid():
		return fmt.Errorf("%s is owned by another user", dir)
	case fi.Mode().Perm()&0o002 != 0:
		return fmt.Errorf("%s is writable by others; run: chmod o-w %s", dir, shQuote(dir))
	}
	if ok, problem := groupWriteOf(fi, dir); !ok {
		return fmt.Errorf("%s %s", dir, problem)
	}
	return nil
}

// groupWriteOf is groupWrite for fi; without owner and group (not known on this system) group-write is refused.
func groupWriteOf(fi os.FileInfo, path string) (ok bool, problem string) {
	id := idOf(fi)
	if !id.ok {
		if fi.Mode().Perm()&0o020 != 0 {
			return false, "is writable by its group; run: chmod g-w " + shQuote(path)
		}
		return true, ""
	}
	return groupWrite(fi.Mode().Perm(), id.UID, id.GID, path)
}

func readPins(path string) (pinDoc, error) {
	doc := pinDoc{}
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return doc, nil
	}
	if err != nil {
		return nil, err
	}
	if err := checkStateDir(filepath.Dir(path)); err != nil {
		return nil, refused("chat model pins: %v; refusing to use %s", err, path)
	}
	if !fi.Mode().IsRegular() || (idOf(fi).ok && idOf(fi).UID != os.Getuid()) || fi.Mode().Perm()&0o002 != 0 {
		return nil, refused("%s is not a regular file of this user, or others may write it; refusing to use it", path)
	}
	if ok, problem := groupWriteOf(fi, path); !ok {
		return nil, refused("%s %s; refusing to use it", path, problem)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, refused("%s is corrupt (%v): fix or delete it", path, err)
	}
	return doc, nil
}

func writePins(path string, doc pinDoc) error {
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return WritePrivate(path, append(b, '\n'))
}

// WritePrivate atomically replaces path with b (0600): a new file with a random name created with O_EXCL (no
// symlink is followed), renamed over path, in a directory that must be this user's and not writable by others.
func WritePrivate(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := checkStateDir(dir); err != nil {
		return err
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(dir, "."+filepath.Base(path)+"."+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|oNoFollow, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if serr := f.Sync(); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmp)
		return werr
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// fileSHA256 hashes path, telling pr after every read; it stops when ctx ends.
func fileSHA256(ctx context.Context, pr *progress, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			pr.tick()
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
