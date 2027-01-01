// SPDX-License-Identifier: Apache-2.0

package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// LibName is the TFLite C library file the installer puts in ~/.local/lib/aigw-node.
const LibName = "libtensorflowlite_c.so"

// MaxStarts is how often a freshly installed version may start without reaching the hub before the previous one
// is put back.
const MaxStarts = 3

// Source is where the hub serves updates: one of its LAN endpoints (pinned certificate) or its public URL.
type Source struct {
	Base string `json:"base"` // https://host[:port]
	Pin  string `json:"pin,omitempty"`
	Via  string `json:"via"` // lan | public
}

// Sources are the hub's update locations, LAN endpoints first, from the node's credentials: lan are the endpoints
// the hub advertised (wss://host:port/v1/nodes/connect), link the public WebSocket URL, pair the URL the pairing
// was redeemed at, pin the certificate pinned at pairing.
func Sources(lan []hub.Endpoint, link, pair, pin string) []Source {
	var out []Source
	seen := map[string]bool{}
	add := func(raw, pin, via string) {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return
		}
		scheme := map[string]string{"wss": "https", "https": "https", "ws": "http", "http": "http"}[u.Scheme]
		if scheme == "" {
			return
		}
		b := scheme + "://" + u.Host
		if seen[b] {
			return
		}
		seen[b] = true
		out = append(out, Source{Base: b, Pin: pin, Via: via})
	}
	for _, e := range lan {
		add(e.URL, e.CertSHA256, "lan")
	}
	add(link, pin, "public")
	add(pair, pin, "public")
	return out
}

// State is update.json in the node's state directory.
type State struct {
	Channel    string            `json:"channel"`
	LastCheck  time.Time         `json:"lastCheck,omitzero"`
	LastResult string            `json:"lastResult,omitempty"`
	Available  string            `json:"available,omitempty"` // a newer version the hub offers (not installed yet)
	Notes      string            `json:"notes,omitempty"`
	Installed  *Installed        `json:"installed,omitempty"` // the last update applied
	Bad        map[string]string `json:"bad,omitempty"`       // version → why it was rolled back (never retried)
	// Retry: versions whose trial could not reach the hub at all (a hub or network outage, not the release): tried
	// again after RetryWait, at most MaxUnreachableTrials times in all, then marked bad.
	Retry map[string]Retry `json:"retry,omitempty"`
}

// Retry is a version whose trial could not reach the hub.
type Retry struct {
	Count int       `json:"count"`
	Last  time.Time `json:"last"`
	Why   string    `json:"why"`
}

// MaxUnreachableTrials is how many trials of one version may fail only because the hub could not be reached before
// it is marked bad (each costs up to the trial's 3 minutes offline on the service path).
const MaxUnreachableTrials = 3

// RetryWait is the wait before the next trial after count unreachable ones: 1 h, then 4 h (about 5 h in all).
func RetryWait(count int) time.Duration {
	if count <= 1 {
		return time.Hour
	}
	return 4 * time.Hour
}

// TrialExitUnreachable is the trial run's exit code when it never got past the network to the hub (the trial child
// sets it; any other non-zero code is a failed release).
const TrialExitUnreachable = 4

// Installed is a version this updater put in place.
type Installed struct {
	Version  string    `json:"version"`
	Release  string    `json:"release"`
	Previous string    `json:"previous"` // the version it replaced (kept as <binary>.prev)
	At       time.Time `json:"at"`
	Starts   int       `json:"starts"`
	Healthy  bool      `json:"healthy"` // reached the hub after the swap
	Lib      bool      `json:"lib"`     // the TFLite library was replaced too (<lib>.prev)
}

// Updater checks for, downloads, proves and installs updates.
type Updater struct {
	StateDir string // node state directory: update.json, update/<release>/ staging
	Exe      string // the installed binary (resolved)
	Lib      string // the installer's TFLite library path; "" when the library is managed elsewhere
	Version  string // running version
	Channel  string
	Platform string // linux-amd64 | linux-arm64
	Keys     func() *trust.Keyring
	Sources  func() []Source
	Log      *slog.Logger
	Client   func(pin string, timeout time.Duration) *http.Client // default hub.HTTPClient
	Now      func() time.Time
}

func (u *Updater) now() time.Time {
	if u.Now != nil {
		return u.Now()
	}
	return time.Now()
}

func (u *Updater) client(pin string, d time.Duration) *http.Client {
	if u.Client != nil {
		return u.Client(pin, d)
	}
	return hub.HTTPClient(pin, d)
}

func (u *Updater) statePath() string { return filepath.Join(u.StateDir, "update.json") }

// LoadState reads update.json (missing: empty).
func LoadState(stateDir string) State {
	var s State
	if b, err := os.ReadFile(filepath.Join(stateDir, "update.json")); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func (u *Updater) load() State { return LoadState(u.StateDir) }

// save writes update.json; it reaches the disk before the rename, so a power cut never loses what was marked bad.
func (u *Updater) save(s State) error {
	return config.WriteJSON(u.statePath(), s)
}

// Candidate is a verified newer release for this node.
type Candidate struct {
	Manifest *Manifest
	Node     Artifact
	Lib      *Artifact // nil: the library stays
	Source   Source
}

// ErrUpToDate means the hub offers nothing newer.
var ErrUpToDate = errors.New("up to date")

// Check reads the hub's manifest (each source in turn) and returns a candidate newer than the running version.
func (u *Updater) Check(ctx context.Context) (*Candidate, error) {
	st := u.load()
	st.Channel = u.Channel
	st.LastCheck = u.now().UTC()
	c, err := u.check(ctx, st)
	switch {
	case errors.Is(err, ErrUpToDate):
		st.LastResult, st.Available, st.Notes = "up to date ("+u.Version+")", "", ""
	case err != nil:
		st.LastResult = "check failed: " + err.Error()
	default:
		st.LastResult, st.Available, st.Notes = "update available: "+c.Manifest.Version, c.Manifest.Version, c.Manifest.Notes
	}
	if serr := u.save(st); serr != nil {
		u.Log.Warn("saving update.json failed", "err", serr)
	}
	return c, err
}

func (u *Updater) check(ctx context.Context, st State) (*Candidate, error) {
	keys := u.Keys()
	if keys == nil || keys.Len() == 0 {
		return nil, errors.New("no trusted publisher key: updates cannot be verified (pair with --publisher)")
	}
	var errs []string
	for _, src := range u.Sources() {
		b, err := u.get(ctx, src, "/updates/manifest.json?channel="+url.QueryEscape(u.Channel), maxManifest)
		if err != nil {
			errs = append(errs, src.Base+": "+err.Error())
			continue
		}
		m, err := Verify(b, keys)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", src.Base, err) // a bad manifest is not retried elsewhere: report it
		}
		if m.Channel != u.Channel {
			return nil, fmt.Errorf("%w: manifest is for channel %s, not %s", ErrInvalid, m.Channel, u.Channel)
		}
		if Compare(m.Version, u.Version) <= 0 {
			return nil, ErrUpToDate
		}
		if why, bad := st.Bad[m.Version]; bad {
			return nil, fmt.Errorf("%s was rolled back here before (%s); waiting for a newer release (`kinherd-node update --unblock` allows it again)", m.Version, why)
		}
		if r, ok := st.Retry[m.Version]; ok {
			if next := r.Last.Add(RetryWait(r.Count)); u.now().Before(next) {
				return nil, fmt.Errorf("%s could not reach the hub in its trial (%d of %d: %s); trying again after %s",
					m.Version, r.Count, MaxUnreachableTrials, r.Why, next.Local().Format("2006-01-02 15:04"))
			}
		}
		node, ok := m.Find("node", u.Platform)
		if !ok {
			return nil, fmt.Errorf("release %s has no node binary for %s", m.Release, u.Platform)
		}
		if node.MinVersion != "" && Compare(u.Version, node.MinVersion) < 0 {
			return nil, fmt.Errorf("release %s needs %s or newer to update in place: reinstall (curl …/install.sh | sh)", m.Release, node.MinVersion)
		}
		c := &Candidate{Manifest: m, Node: node, Source: src}
		if lib, ok := m.Find("tflite", u.Platform); ok && u.Lib != "" {
			if sum, _, err := hashFile(u.Lib); err == nil && sum != lib.SHA256 {
				c.Lib = &lib
			}
		}
		return c, nil
	}
	if len(errs) == 0 {
		return nil, errors.New("no hub address to check")
	}
	return nil, errors.New(strings.Join(errs, "; "))
}

func (u *Updater) get(ctx context.Context, src Source, path string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.Base+path, nil)
	if err != nil {
		return nil, err
	}
	res, err := u.client(src.Pin, 30*time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, errors.New("the hub has no release on this channel")
	}
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("answer too large")
	}
	return b, nil
}

// Staged is a downloaded and verified candidate, ready for the trial.
type Staged struct {
	Candidate
	Dir  string // State/update/<release>
	Bin  string // Dir/kinherd-node
	LibF string // Dir/libtensorflowlite_c.so, "" when the library stays
}

// Prepare downloads the candidate's files (from the source that answered, then the others), checks sha256 and
// size, and runs `<new> version`, which must print the manifest's version.
func (u *Updater) Prepare(ctx context.Context, c *Candidate) (*Staged, error) {
	dir := filepath.Join(u.StateDir, "update", c.Manifest.Release)
	_ = os.RemoveAll(filepath.Join(u.StateDir, "update"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Staged{Candidate: *c, Dir: dir, Bin: filepath.Join(dir, "kinherd-node")}
	if err := u.download(ctx, c, c.Node, s.Bin, 0o755); err != nil {
		return nil, err
	}
	if c.Lib != nil {
		s.LibF = filepath.Join(dir, LibName)
		if err := u.download(ctx, c, *c.Lib, s.LibF, 0o644); err != nil {
			return nil, err
		}
	}
	vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, s.Bin, "version").Output()
	if errors.Is(err, syscall.ENOEXEC) {
		return nil, fmt.Errorf("%w: the new binary is for another system than %s: not installed", ErrBroken, u.Platform)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: the new binary does not start here (%v): not installed", ErrBroken, err)
	}
	if got := strings.TrimSpace(string(out)); got != c.Manifest.Version {
		return nil, fmt.Errorf("%w: the new binary says it is %q, the manifest says %s: not installed", ErrBroken, got, c.Manifest.Version)
	}
	return s, nil
}

func (u *Updater) download(ctx context.Context, c *Candidate, a Artifact, dst string, mode os.FileMode) error {
	srcs := []Source{c.Source}
	for _, s := range u.Sources() {
		if s.Base != c.Source.Base {
			srcs = append(srcs, s)
		}
	}
	var last error
	for _, src := range srcs {
		if last = u.downloadFrom(ctx, src, a, dst, mode); last == nil {
			return nil
		}
		u.Log.Warn("update download failed", "file", a.Name, "from", src.Base, "err", last)
		if errors.Is(last, errMismatch) {
			return last // the hub served something else than the publisher signed: do not shop around
		}
	}
	return last
}

var errMismatch = errors.New("does not match the signed manifest")

// ErrBroken marks a release that can never work here (its files do not match the signed manifest, or the binary
// does not start or reports another version); it is recorded as bad and not retried.
var ErrBroken = errors.New("broken release")

func (u *Updater) downloadFrom(ctx context.Context, src Source, a Artifact, dst string, mode os.FileMode) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.Base+a.URL, nil)
	if err != nil {
		return err
	}
	res, err := u.client(src.Pin, 2*time.Hour).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", a.Name, res.StatusCode)
	}
	f, err := os.OpenFile(dst+".part", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(res.Body, a.Size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst + ".part")
		return err
	}
	if sum := hex.EncodeToString(h.Sum(nil)); n != a.Size || sum != a.SHA256 {
		os.Remove(dst + ".part")
		return fmt.Errorf("%w: %s: sha256 %s (%d bytes) %w (%s, %d bytes)", ErrBroken, a.Name, sum, n, errMismatch, a.SHA256, a.Size)
	}
	if err := os.Chmod(dst+".part", mode); err != nil {
		return err
	}
	return os.Rename(dst+".part", dst)
}

// TrialOptions say what the new version must show in its trial run.
type TrialOptions struct {
	Args           []string      // the running node's `run` flags
	Timeout        time.Duration // default 3 minutes
	RequireModel   bool          // the running node had a model loaded
	RequireRuntime bool          // the running node had the TFLite runtime
	RequireKeys    bool          // the running node had its sealing keys open (TrialKeysEnv)
	Env            []string
}

// TrialKeysEnv set to "1" tells the trial run that the running node had its sealing keys open: the trial then passes
// only when it opens them too. An environment variable, not a flag: a version that does not know it ignores it,
// while an unknown flag ends its trial with a usage error and marks the release bad. So the first release that reads
// it is tried by an older node that does not set it (the trial checks what it did before), and a downgrade to an
// older version that does not read it is tried as before.
const TrialKeysEnv = "AIGW_UPDATE_TRIAL_KEYS"

// ErrTrialInterrupted: the trial run was cut short because the running node is stopping (its context ended: a
// service stop or restart), not because the new version failed. Such a version is not marked bad; the next
// update check tries it again.
var ErrTrialInterrupted = errors.New("update trial interrupted")

// ErrTrialUnreachable: the trial run could not reach the hub at all (exit TrialExitUnreachable).
var ErrTrialUnreachable = errors.New("update trial could not reach the hub")

// Trial runs `<new> run --update-trial …` with the node's own credentials: it exits 0 once it is connected to
// the hub (and has loaded a model / the runtime / its sealing keys when the running node had). The running node
// must have closed its hub link and released its sealing keys first.
func (u *Updater) Trial(ctx context.Context, s *Staged, o TrialOptions) error {
	if o.Timeout <= 0 {
		o.Timeout = 3 * time.Minute
	}
	args := append([]string{"run"}, stripTrial(o.Args)...)
	args = append(args, "--update-trial", o.Timeout.String())
	if o.RequireModel {
		args = append(args, "--update-trial-model")
	}
	if o.RequireRuntime {
		args = append(args, "--update-trial-runtime")
	}
	cctx, cancel := context.WithTimeout(ctx, o.Timeout+30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, s.Bin, args...)
	keys := ""
	if o.RequireKeys {
		keys = "1"
	}
	cmd.Env = append(append(os.Environ(), TrialKeysEnv+"="+keys), o.Env...) // set either way: never inherited
	if s.LibF != "" {
		cmd.Env = append(cmd.Env, "AIGW_TFLITE_LIB="+s.LibF)
	} else if u.Lib != "" {
		cmd.Env = append(cmd.Env, "AIGW_TFLITE_LIB="+u.Lib)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	// The trial and every process it starts share their own process group: a stop or a timeout kills the whole
	// group, and so does the end of the trial, so a child that keeps the output pipe neither holds Trial up nor
	// outlives it. WaitDelay bounds the wait for the pipe after the trial has exited; ErrWaitDelay means the trial
	// itself exited 0 and only a child still held the pipe, which is a passed trial.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // leftovers of the group; ESRCH when there are none
	}
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		err = nil
	}
	if err != nil {
		tail := out.String()
		if len(tail) > 1500 {
			tail = tail[len(tail)-1500:]
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%w: trial run of %s stopped (%v)", ErrTrialInterrupted, s.Manifest.Version, err)
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == TrialExitUnreachable {
			return fmt.Errorf("%w: trial run of %s: %s", ErrTrialUnreachable, s.Manifest.Version, strings.TrimSpace(tail))
		}
		return fmt.Errorf("trial run of %s failed (%v): %s", s.Manifest.Version, err, strings.TrimSpace(tail))
	}
	return nil
}

func stripTrial(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--update-trial" || a == "-update-trial":
			i++
		case strings.HasPrefix(a, "--update-trial") || strings.HasPrefix(a, "-update-trial"):
		default:
			out = append(out, a)
		}
	}
	return out
}

// Install swaps the proven binary (and library) in: the current ones become <path>.prev, the new ones are renamed
// into place (same directory, so the rename is atomic).
func (u *Updater) Install(s *Staged) error {
	if err := swapIn(s.Bin, u.Exe, 0o755); err != nil {
		_ = os.RemoveAll(filepath.Join(u.StateDir, "update")) // Prepare stages again anyway; free the space now
		return fmt.Errorf("installing the binary: %w", err)
	}
	lib := false
	if s.LibF != "" && u.Lib != "" {
		if err := swapIn(s.LibF, u.Lib, 0o644); err != nil {
			_ = restore(u.Exe)
			_ = os.RemoveAll(filepath.Join(u.StateDir, "update"))
			return fmt.Errorf("installing the TFLite library: %w", err)
		}
		lib = true
	}
	st := u.load()
	delete(st.Retry, s.Manifest.Version)
	st.Installed = &Installed{Version: s.Manifest.Version, Release: s.Manifest.Release, Previous: u.Version, At: u.now().UTC(), Lib: lib}
	st.Available, st.Notes = "", ""
	st.LastResult = "installed " + s.Manifest.Version + " (was " + u.Version + ")"
	_ = os.RemoveAll(filepath.Join(u.StateDir, "update"))
	return u.save(st)
}

// swapIn copies src next to dst, keeps dst as dst.prev and renames the copy over dst.
func swapIn(src, dst string, mode os.FileMode) error {
	tmp := dst + ".new"
	if err := copyFile(src, tmp, mode); err != nil {
		os.Remove(tmp) // a partial copy (full disk) must not stay next to dst
		return err
	}
	if _, err := os.Stat(dst); err == nil {
		_ = os.Remove(dst + ".prev")
		if err := os.Link(dst, dst+".prev"); err != nil {
			if err := copyFile(dst, dst+".prev", mode); err != nil {
				os.Remove(tmp)
				return err
			}
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func restore(dst string) error {
	if _, err := os.Stat(dst + ".prev"); err != nil {
		return fmt.Errorf("no previous version kept at %s.prev", dst)
	}
	return os.Rename(dst+".prev", dst)
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

// TrialFailed records a failed trial of version: a trial that could not reach the hub at all
// (ErrTrialUnreachable) is retried after RetryWait, up to MaxUnreachableTrials in all; any other failure, and the
// last unreachable one, marks the version bad.
func (u *Updater) TrialFailed(version string, err error) {
	if !errors.Is(err, ErrTrialUnreachable) {
		u.MarkBad(version, err.Error())
		return
	}
	st := u.load()
	r := st.Retry[version]
	r.Count++
	r.Last = u.now().UTC()
	r.Why = err.Error()
	if len(r.Why) > 300 {
		r.Why = r.Why[:300] + "…"
	}
	if r.Count >= MaxUnreachableTrials {
		u.MarkBad(version, fmt.Sprintf("%d trials could not reach the hub; last: %s", r.Count, r.Why))
		return
	}
	if st.Retry == nil {
		st.Retry = map[string]Retry{}
	}
	st.Retry[version] = r
	st.Available, st.Notes = "", ""
	st.LastResult = fmt.Sprintf("update to %s could not reach the hub in its trial (%d of %d); trying again after %s",
		version, r.Count, MaxUnreachableTrials, r.Last.Add(RetryWait(r.Count)).Local().Format("2006-01-02 15:04"))
	_ = os.RemoveAll(filepath.Join(u.StateDir, "update"))
	if err := u.save(st); err != nil {
		u.Log.Warn("saving update.json failed", "err", err)
	}
}

// MarkBad records a version that failed (its trial, or its starts after the swap) so it is never retried.
func (u *Updater) MarkBad(version, why string) {
	st := u.load()
	if st.Bad == nil {
		st.Bad = map[string]string{}
	}
	delete(st.Retry, version)
	if len(why) > 300 {
		why = why[:300] + "…"
	}
	st.Bad[version] = why
	st.Available, st.Notes = "", ""
	st.LastResult = "update to " + version + " failed: " + why
	_ = os.RemoveAll(filepath.Join(u.StateDir, "update"))
	if err := u.save(st); err != nil {
		u.Log.Warn("saving update.json failed", "err", err)
	}
}

// Rollback puts the previous binary (and library) back and marks the installed version bad.
func (u *Updater) Rollback(why string) error {
	st := u.load()
	if st.Installed == nil {
		return errors.New("nothing to roll back")
	}
	in := *st.Installed
	if err := restore(u.Exe); err != nil {
		return err
	}
	if in.Lib && u.Lib != "" {
		if err := restore(u.Lib); err != nil {
			u.Log.Warn("restoring the previous TFLite library failed", "err", err)
		}
	}
	u.MarkBad(in.Version, why)
	st = u.load()
	st.Installed = nil
	st.LastResult = "rolled back " + in.Version + " to " + in.Previous + ": " + why
	return u.save(st)
}

// Blocked are the versions that failed or were rolled back here, sorted.
func (s State) Blocked() []string { return slices.Sorted(maps.Keys(s.Bad)) }

// Unblock forgets which versions failed or were rolled back here, so the next check offers them again. It returns
// those versions.
func (u *Updater) Unblock() ([]string, error) {
	st := u.load()
	versions := st.Blocked()
	if len(versions) == 0 {
		return nil, nil
	}
	st.Bad = nil
	st.LastResult = "allowed again: " + strings.Join(versions, ", ")
	return versions, u.save(st)
}

// Started is called when a node starts: it counts the starts of a freshly installed version that has not yet
// reached the hub; past MaxStarts it rolls back (true: the previous binary is in place, re-exec it). A version that was
// rolled back and runs again was installed by hand: it is not blocked any more.
func (u *Updater) Started() (rolledBack bool, err error) {
	st := u.load()
	if _, bad := st.Bad[u.Version]; bad {
		delete(st.Bad, u.Version)
		st.LastResult = "running " + u.Version
		return false, u.save(st)
	}
	in := st.Installed
	if in == nil || in.Healthy || in.Version != u.Version {
		return false, nil
	}
	in.Starts++
	if in.Starts > MaxStarts {
		return true, u.Rollback(fmt.Sprintf("started %d times without reaching the hub", in.Starts-1))
	}
	return false, u.save(st)
}

// Healthy records that the running (installed) version reached the hub.
func (u *Updater) Healthy() {
	st := u.load()
	if st.Installed == nil || st.Installed.Healthy || st.Installed.Version != u.Version {
		return
	}
	st.Installed.Healthy = true
	st.LastResult = "running " + u.Version + " (updated from " + st.Installed.Previous + ")"
	if err := u.save(st); err != nil {
		u.Log.Warn("saving update.json failed", "err", err)
	}
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// LoopOptions schedule the checks of a running node.
type LoopOptions struct {
	First   time.Duration   // first check after start (plus jitter)
	Every   time.Duration   // then every (default 6 h)
	Jitter  time.Duration   // random extra delay, so a fleet does not check at once (default Every/10)
	Auto    bool            // download and offer updates found by the periodic checks (else only record them)
	Trigger <-chan struct{} // an explicit request (kinherd-node update): check and apply now, even when !Auto
	Rand    func(n int64) int64
}

// Loop checks on a schedule and calls ready with each staged (downloaded, verified, version-checked) update; ready
// returns once the update was tried (normally it does not return: the process is replaced).
func (u *Updater) Loop(ctx context.Context, o LoopOptions, ready func(*Staged)) {
	if o.Every <= 0 {
		o.Every = 6 * time.Hour
	}
	if o.Jitter <= 0 {
		o.Jitter = o.Every / 10
	}
	jit := func(max time.Duration) time.Duration {
		if o.Rand == nil || max <= 0 {
			return 0
		}
		return time.Duration(o.Rand(int64(max)))
	}
	if o.First > o.Every {
		o.First = o.Every
	}
	t := time.NewTimer(o.First + jit(min(o.Jitter, o.First)))
	defer t.Stop()
	for {
		explicit := false
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-o.Trigger:
			explicit = true
		}
		c, err := u.Check(ctx)
		switch {
		case errors.Is(err, ErrUpToDate):
			u.Log.Info("update check: up to date", "version", u.Version, "channel", u.Channel)
		case err != nil:
			u.Log.Warn("update check failed", "err", err)
		case !o.Auto && !explicit:
			u.Log.Info("update available (autoUpdate is off: kinherd-node update installs it)", "version", c.Manifest.Version)
		default:
			u.Log.Info("update available: downloading", "version", c.Manifest.Version, "release", c.Manifest.Release, "from", c.Source.Base,
				"keyId", c.Manifest.KeyID, "tflite", c.Lib != nil)
			s, err := u.Prepare(ctx, c)
			if err != nil {
				u.Log.Warn("update not applied", "version", c.Manifest.Version, "err", err)
				if errors.Is(err, ErrBroken) {
					u.MarkBad(c.Manifest.Version, err.Error())
				}
			} else {
				ready(s)
			}
		}
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(o.Every + jit(o.Jitter))
	}
}
