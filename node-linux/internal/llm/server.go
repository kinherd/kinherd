// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Model states, as in hello / heartbeat.
const (
	StateUnloaded = "unloaded"
	StateLoading  = "loading"
	StateLoaded   = "loaded"
	StateError    = "error"
)

// Server supervises one chat model: it starts llama-server while the model is active, waits until /health
// answers 200, checks it periodically, and restarts it (with backoff) when it exits or stops answering.
type Server struct {
	Config
	Log *slog.Logger

	// HealthEvery is the health-check period of a running server (default 15 s; 3 failures in a row restart it);
	// LoadPoll the period while it loads (default 100 ms; 500 ms for a url model, which may be off for days);
	// MaxBackoff caps the restart backoff (default 60 s).
	HealthEvery, LoadPoll, MaxBackoff time.Duration

	// PinFile keeps the first-use pins and the hash cache (pin.go); empty checks only config.json's digests.
	// Its directory (the node's state directory) also holds llama-server's empty config directory and the API key
	// of the running llama-server (KeyFile).
	PinFile string
	// PinRecheck is how often the pinned files are compared again (size, times, device, inode) while llama-server
	// runs (default 2 minutes); a change stops it.
	PinRecheck time.Duration
	// NodeDirs are the node's own directories (config, data, state): a Linux sandbox hides them, also when they are
	// outside the home directory, and shows llama-server only its own directories in them.
	NodeDirs []string
	// OtherOwner tells whether the job in ctx is for another owner than the node's (known false when the job is
	// the owner's own); nil counts every job as another owner's. The node sets it (hub.OtherOwner).
	OtherOwner func(ctx context.Context) (other, known bool)
	// NodeMemMB is the node's own memory cap (nodeMemoryMaxMB): the engine's default cap leaves room for it.
	NodeMemMB int
	// Package marks the model of an installed package, which the node may offer to other owners: what one request of
	// theirs costs is bounded (chat.go, boundOther). OwnerOnly, when set, is why it is its owner's all the same.
	Package   bool
	OwnerOnly string
	// FreeMB is the memory llama-server may use now (0: not known). A start that needs more waits; nil: no check.
	FreeMB func() int

	*seat
	client *http.Client
	sem    chan struct{}
	queued atomic.Int32

	mu        sync.Mutex
	active    bool
	lastRun   bool          // StartNoMore: what runs goes on, nothing starts
	changed   chan struct{} // closed and replaced when active changes
	state     string
	broken    bool // see Broken
	err       string
	backend   string
	base      string
	pid       int
	restarts  int
	tail      []string  // last lines of llama-server's output
	served    bool      // this llama-server was loaded: its output can quote chats (withoutText)
	quoting   bool      // the last line was cut: the next ones can belong to it
	pin       string    // PinConfig, PinFirstUse or PinNone
	pins      *Pins     // the digests of the last successful check
	warns     []string  // permission warnings of the last check
	runWarns  []string  // warnings of the running checks
	prog      *progress // the file check of the start in progress, nil outside it
	apiKey    string    // the running llama-server's API key
	sock      string    // the unix socket the running llama-server listens on ("" for TCP)
	enginePID int       // llama-server's process once known: the only peer the node talks to on the socket
	sockDir   *os.File  // the socket's directory, open (Linux dials through it)
	helper    bool      // llama-server runs through the start helper
	leftover  string    // a previous node's llama-server that still runs and is not stopped (stopLeftover)
	gen       int       // the engine generation: one per start of llama-server
	// checkOwner is the id of a sandbox check of this model that has not returned yet (0: none; it may be stuck on
	// a hung file system); while it is set no new sandbox check starts, for any engine of this model, and only that
	// check clears it. checkSeq numbers the checks. pendingWarned: the log said so once for that check.
	checkOwner, checkSeq atomic.Int64
	pendingWarned        atomic.Bool
	landlock             string // what the start helper reported about Landlock (LandlockYes/LandlockNo line)
	sbox                 *SandboxStatus
	// reach ends (lose) when connections to a url model's address fail (external): its running requests end too.
	reach context.Context
	lose  context.CancelFunc
}

// seat is what the servers of one model id share: their files in the state directory and the names of their systemd units.
// A package can replace a config.json entry or another version of itself, so turn lets one llama-server of them run at a
// time.
type seat struct {
	turn chan struct{}
	// prepGen numbers the starts' preparations; prepMu is held while one makes or removes its files (the fixed paths
	// in the state directory): a preparation given up on (a pause, a hung file system) that finishes after a later
	// start began neither makes nor removes them.
	prepGen atomic.Int64
	prepMu  sync.Mutex
}

func newSeat() *seat { return &seat{turn: make(chan struct{}, 1)} }

// seats are the shared ones, by state directory and model id.
var seats sync.Map

// pinCheckHook runs before the running pin checks; tests make it hang. noAnswerGrace is added to twice the check
// deadline before running checks that do not answer make the model owner-only (tests shorten it).
var (
	pinCheckHook  func()
	noAnswerGrace = 90 * time.Second
)

// planHook runs at the start of planning; tests make it hang.
var planHook func()

// prepareHook runs at the start of preparing, with its progress; tests make it hang or crawl.
var prepareHook func(*progress)

// hashStall is how long checking a start's files (hashing them) may go without reading anything before the
// start is refused (a hung file system); a slow disk that keeps reading has no deadline. Tests shorten it.
var hashStall = 60 * time.Second

// errStalled ends a start's file check that made no progress for hashStall.
var errStalled = errors.New("no progress")

// planTimeout bounds the file system calls of planning one start's sandbox; tests shorten it.
var planTimeout = 60 * time.Second

// fsStep runs f, which touches the file system: finished with f's error, or not finished with nil when ctx ends
// first (the node stops or pauses) or with a refusal when it takes longer than limit (0: no limit). What f writes
// may be read only when it finished. When the step is given up on, abandon runs once f has finished after all
// (to clean up what it made).
func fsStep(ctx context.Context, limit time.Duration, what string, f func() error, abandon func()) (bool, error) {
	done := make(chan error, 1)
	var mu sync.Mutex // the hand-over: f's result is sent, or cleaned up by abandon, never both, never neither
	gaveUp := false
	over := make(chan struct{})
	go func() {
		defer close(over)
		err := f()
		mu.Lock()
		if gaveUp {
			mu.Unlock()
			if abandon != nil {
				abandon()
			}
			return
		}
		done <- err
		mu.Unlock()
	}()
	var timeout <-chan time.Time
	if limit > 0 {
		t := time.NewTimer(limit)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case err := <-done:
		return true, err
	case <-ctx.Done():
	case <-timeout:
	}
	mu.Lock()
	gaveUp = true
	select {
	case <-done: // it finished just before: clean up here
		mu.Unlock()
		if abandon != nil {
			abandon()
		}
	default:
		mu.Unlock()
	}
	if ctx.Err() != nil {
		return false, nil
	}
	return false, refusedForNow(over, "%s did not finish within %s (a hung file system?)", what, limit)
}

// checkTimeout bounds one check of the running sandbox (a timeout is a gap); tests shorten it.
var checkTimeout = 60 * time.Second

// claimCheck marks a sandbox check of this model as running; false when one is still pending (it may be stuck).
func (s *Server) claimCheck() (int64, bool) {
	id := s.checkSeq.Add(1)
	return id, s.checkOwner.CompareAndSwap(0, id)
}

// releaseCheck clears the mark of check id once it returned: only its own, never a later check's.
func (s *Server) releaseCheck(id int64) { s.checkOwner.CompareAndSwap(id, 0) }

// engineGen is the context key of the engine generation a request was admitted for.
type engineGen struct{}

// otherOwner reports whether the job in ctx may be another owner's (unknown counts as another's).
func (s *Server) otherOwner(ctx context.Context) bool {
	if s.OtherOwner == nil {
		return true
	}
	other, known := s.OtherOwner(ctx)
	return other || !known
}

// ownerOnlyLocked is why the running engine serves only its owner ("" when other owners may use it): no sandbox, on Linux a shared network namespace (TCP mode: abstract
// sockets and localhost), a check that found gaps, or no check yet.
func (s *Server) ownerOnlyLocked() string {
	switch sb := s.sbox; {
	case s.OwnerOnly != "":
		return s.OwnerOnly
	case s.URL != "": // a server you run yourself: the node starts and contains nothing (and the hub offers it to you only)
		return ""
	case sb == nil:
		return "llama-server has not started yet"
	case sb.Kind == KindNone:
		return "llama-server runs without a sandbox"
	case sandboxGOOS == "linux" && !sb.Socket:
		return "llama-server shares the host's network (no unix socket support)"
	case len(sb.Failed) > 0:
		return "the check of its sandbox found gaps: " + strings.Join(sb.Failed, "; ")
	case sandboxGOOS == "linux" && !sb.Checked:
		return "its sandbox was not checked yet"
	}
	return ""
}

// socketHost is the host name of requests to llama-server's unix socket (the client dials the socket for it).
const socketHost = "llama-server.socket"

// New returns an inactive server for c.
func New(c Config, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{Config: c, Log: log.With("llm", c.ID), sem: make(chan struct{}, c.parallel()),
		changed: make(chan struct{}), state: StateUnloaded, seat: newSeat()}
	s.reach, s.lose = context.WithCancel(context.Background())
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // llama-server is local: never through a proxy
	dial := &net.Dialer{Timeout: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		s.mu.Lock()
		sock, want, dir, gen := s.sock, s.enginePID, s.sockDir, s.gen
		var dupErr error
		if dir != nil { // a descriptor of its own, taken while process cannot close sockDir (it does so after clearing it)
			var fd int
			if fd, dupErr = syscall.Dup(int(dir.Fd())); dupErr == nil {
				dir = os.NewFile(uintptr(fd), dir.Name())
				defer dir.Close()
			}
		}
		s.mu.Unlock()
		if dupErr != nil {
			return nil, dupErr
		}
		if g, ok := ctx.Value(engineGen{}).(int); ok && g != gen { // every dial, TCP too
			return nil, errors.New("llama-server was restarted since the request was admitted")
		}
		if addr != socketHost+":80" {
			return dial.DialContext(ctx, network, addr)
		}
		if sock == "" {
			return nil, errors.New("llama-server is not listening on a unix socket")
		}
		return dialEngine(ctx, dial, sock, dir, want)
	}
	tr.DisableKeepAlives = true // a connection never outlives the engine it was made to
	s.client = &http.Client{Transport: tr}
	return s
}

// Status is a point-in-time view (status.json).
type Status struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Error    string `json:"error,omitempty"`
	Backend  string `json:"backend,omitempty"`
	URL      string `json:"url,omitempty"`
	PID      int    `json:"pid,omitempty"`
	Restarts int    `json:"restarts"`
	Active   bool   `json:"active"`
	// Pin says where the digests of the model, mmproj, llama-server and its libraries come from: "config",
	// "first-use" or "unpinned"; empty for a url model. Pins are the digests of the last successful check.
	Pin  string `json:"pin,omitempty"`
	Pins *Pins  `json:"pins,omitempty"`
	// SpecType is the speculative decoding type of the launch (--spec-type: none, ngram-mod or draft-mtp; draft-mtp
	// is not bit-exact on every backend), Env its llm[].env pairs and Runtime the pinned binary's source label;
	// empty for a url model.
	// LastOutput are the last lines of llama-server's output (at most 8, each cut to 200 bytes), with the home
	// directory as "~".
	LastOutput []string `json:"lastOutput,omitempty"`
	SpecType   string   `json:"specType,omitempty"`
	Env        []string `json:"env,omitempty"`
	Runtime    string   `json:"runtime,omitempty"`
	// Warnings are permission warnings of the last check (a group-writable file or directory) and warnings of the
	// checks while llama-server runs (the mapped files could not be listed).
	Warnings []string `json:"warnings,omitempty"`
	// OwnerOnly is why the model serves only its owner on this node ("" when other owners may use it): no
	// sandbox, a shared network namespace, a sandbox the check found gaps in or did not check (docs/LLM.md).
	OwnerOnly string `json:"ownerOnly,omitempty"`
	// Sandbox says how the last started llama-server is contained (docs/LLM.md, "Sandbox").
	Sandbox *SandboxStatus `json:"sandbox,omitempty"`
	// Waiting says what a loading model waits for, e.g. "waiting for qwen's file check" (one model's files are
	// checked at a time per node).
	Waiting string `json:"waiting,omitempty"`
	// EnginePID is llama-server's own process once known (a sandbox wrapper's is PID until then): the only peer
	// of its unix socket (`kinherd-node gates` checks it too).
	EnginePID int `json:"enginePID,omitempty"`
}

// Status returns the current status.
func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{ID: s.ID, State: s.state, Error: s.err, Backend: s.backendLocked(), URL: s.base, PID: s.pid, Restarts: s.restarts, Active: s.active,
		OwnerOnly: s.ownerOnlyLocked(), EnginePID: s.enginePID}
	if s.sock != "" {
		st.URL = "unix:" + s.sock
	}
	if h := s.prog.waitingFor(); h != "" && s.state == StateLoading {
		st.Waiting = "waiting for " + h + "'s file check"
	}
	if s.sbox != nil {
		c := *s.sbox
		c.Active, c.Missing = slices.Clone(c.Active), slices.Clone(c.Missing)
		switch l := s.landlock; {
		case strings.HasPrefix(l, LandlockYes):
			c.Active = append(c.Active, "exec limited to llama-server and its ELF loader (Landlock ABI "+strings.TrimPrefix(l, LandlockYes)+
				", applied by the start helper; programs can still be loaded through the loader, memfd or execveat)")
		case strings.HasPrefix(l, LandlockNo):
			c.Missing = append(c.Missing, "exec allow-list: "+strings.TrimPrefix(l, LandlockNo))
		case sandboxGOOS == "linux" && c.Kind != KindNone && s.state == StateLoaded:
			c.Missing = append(c.Missing, "exec allow-list: the start helper did not report Landlock")
		}
		st.Sandbox = &c
	}
	if s.URL == "" {
		st.Pin, st.Pins = s.PinSource(s.PinFile), s.pins
		st.SpecType, st.Env, st.Runtime = s.SpecType(), s.EnvPairs(), s.Runtime
		st.LastOutput = RedactLines(s.tail, 200)
		st.Warnings = append(slices.Clone(s.warns), s.runWarns...)
		if s.leftover != "" {
			st.Warnings = append(st.Warnings, s.leftover)
		}
	}
	return st
}

func (s *Server) backendLocked() string {
	switch {
	case s.backend != "":
		return s.backend
	case s.GPULayers != nil && *s.GPULayers == 0:
		return "llama.cpp-cpu"
	default:
		return "llama.cpp"
	}
}

// Ready reports whether the model answers requests now.
func (s *Server) Ready() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.state == StateLoaded }

// Broken reports whether the last start of the model, or the last look at a url model, failed. That holds while the model
// is inactive or tried again, until it is loaded.
func (s *Server) Broken() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.broken }

// SetActive starts (true) or stops (false) the model; Run does the work.
func (s *Server) SetActive(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setActiveLocked(on && (s.active || !s.lastRun))
}

func (s *Server) setActiveLocked(on bool) {
	if s.active == on {
		return
	}
	s.active = on
	close(s.changed)
	s.changed = make(chan struct{})
}

// StartNoMore is for a node that stops: a model that serves goes on until it is set inactive or its llama-server ends, and
// then stays off, as does one that is not loaded yet.
func (s *Server) StartNoMore() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRun = true
	s.setActiveLocked(s.active && s.state == StateLoaded)
}

// mayStart reports whether llama-server may start now; after StartNoMore the model is off from here on.
func (s *Server) mayStart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setActiveLocked(s.active && !s.lastRun)
	return s.active
}

// Active reports whether llama-server should run now (SetActive).
func (s *Server) Active() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.active }

func (s *Server) watch() (bool, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active, s.changed
}

func (s *Server) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
	s.broken = s.state == StateError || s.broken && s.state != StateLoaded
}

// Run supervises the model until ctx ends (then llama-server is stopped).
func (s *Server) Run(ctx context.Context) {
	if s.HealthEvery <= 0 {
		s.HealthEvery = 15 * time.Second
	}
	if s.LoadPoll <= 0 {
		s.LoadPoll = 100 * time.Millisecond
		if s.URL != "" {
			s.LoadPoll = 500 * time.Millisecond
		}
	}
	if s.MaxBackoff <= 0 {
		s.MaxBackoff = time.Minute
	}
	if err := s.Check(); err != nil {
		s.set(func() { s.state, s.err = StateError, err.Error() })
		s.Log.Error("chat model not usable", "err", err)
		return
	}
	if s.URL == "" && s.PinFile != "" {
		shared, _ := seats.LoadOrStore(filepath.Join(filepath.Dir(s.PinFile), s.ID), s.seat)
		s.seat = shared.(*seat)
	}
	attempt := 0
	var passing RefusedError // the passing refusal of the last start
	for ctx.Err() == nil {
		active, changed := s.watch()
		if !active {
			s.set(func() { s.state, s.err, s.pid = StateUnloaded, passing.msg, 0 })
			select {
			case <-ctx.Done():
			case <-changed:
			}
			attempt = 0
			continue
		}
		if passing.step != nil { // a start beside a step that still hangs would only hang too
			s.set(func() { s.state, s.err = StateError, passing.msg })
			select {
			case <-ctx.Done():
			case <-changed:
			case <-passing.step:
				passing.step = nil
			}
			continue
		}
		passing.msg = ""
		start := time.Now()
		var err error
		if s.URL != "" {
			err = s.external(ctx)
		} else {
			err = s.process(ctx)
		}
		if ctx.Err() != nil {
			break
		}
		if !s.mayStart() {
			continue
		}
		if err == nil {
			continue
		}
		var re *RefusedError
		if errors.As(err, &re) {
			s.set(func() { s.state, s.err, s.pid = StateError, err.Error(), 0 })
			s.Log.Error("chat model refused", "err", err)
			if !re.passing { // a swapped file stays swapped: no retry until the node restarts
				<-ctx.Done()
				break
			}
			passing = *re
			select { // until the next pause; the resume after it is one more try
			case <-ctx.Done():
			case <-changed:
			}
			continue
		}
		if time.Since(start) > 10*time.Minute {
			attempt = 0
		}
		wait := min(time.Second<<min(attempt, 6), s.MaxBackoff)
		attempt++
		s.set(func() { s.state, s.err, s.pid, s.restarts = StateError, err.Error(), 0, s.restarts+1 })
		s.Log.Warn("chat model server failed, restarting", "err", err, "in", wait)
		_, changed = s.watch()
		select {
		case <-ctx.Done():
		case <-changed:
		case <-time.After(wait):
		}
	}
	s.set(func() { s.state, s.pid = StateUnloaded, 0 })
}

// healthWait is how long one health check may take; tests shorten it.
var healthWait = 5 * time.Second

// health is one GET /health: 200 ready, 503 loading (llama-server), anything else broken.
func (s *Server) health(ctx context.Context, base string) (int, error) {
	hctx, cancel := context.WithTimeout(ctx, healthWait)
	defer cancel()
	req, _ := http.NewRequestWithContext(hctx, http.MethodGet, base+"/health", nil)
	res, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	return res.StatusCode, nil
}

// external watches an OpenAI-compatible server the node does not start; it returns nil when deactivated.
func (s *Server) external(ctx context.Context) error {
	base := strings.TrimRight(strings.TrimSuffix(strings.TrimRight(s.URL, "/"), "/v1"), "/")
	s.set(func() { s.base, s.state, s.err = base, StateLoading, "" })
	t := time.NewTicker(s.LoadPoll)
	defer t.Stop()
	failed := 0 // health checks in a row whose connection failed; a check that only took too long says nothing: the server may be busy
	for {
		code, err := s.health(ctx, base)
		var conn *net.OpError
		if errors.As(err, &conn) && !conn.Timeout() {
			failed++
		} else {
			failed = 0
		}
		s.set(func() {
			if code == 200 && s.reach.Err() != nil {
				s.reach, s.lose = context.WithCancel(context.Background())
			}
			if failed == 2 { // a llama-server told to stop closes its port, but can keep the connections of running requests
				s.lose()
			}
			switch {
			case code == 200:
				s.state, s.err = StateLoaded, ""
			case code == 503:
				s.state, s.err = StateLoading, ""
			case err != nil:
				s.state, s.err = StateError, "not reachable: "+err.Error()
			default:
				s.state, s.err = StateError, fmt.Sprintf("health check answered %d", code)
			}
		})
		if code == 200 {
			t.Reset(s.HealthEvery)
		}
		active, changed := s.watch()
		if !active { // also a pause that arrived during the health check
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
			if !s.Active() { // paused: no health check first, a hanging server would hold the pause up
				return nil
			}
		case <-t.C:
		}
	}
}

// systemConfigINI is the system-wide llama.cpp config file that llama-server reads before its command line.
var systemConfigINI = "/etc/llama.cpp/config.ini"

// KeyFile is where the node keeps the API key of model id's running llama-server (0600), in the state directory
// stateDir; `kinherd-node gates -llm` reads it.
func KeyFile(stateDir, id string) string { return filepath.Join(stateDir, "llm-"+id+".key") }

// launch is what prepare sets up for one start.
type launch struct {
	bin   string   // the real llama-server file
	args  []string // without the port
	watch []Watch
	env   []string
	key   string
	clean func()   // removes the key file and temporary directories
	base  string   // the state directory (or a temporary one)
	write []string // llama-server's own directories: config, data and the socket's
	sock  string   // the unix socket to listen on; "" for TCP
	tmp   string   // a temporary directory for the socket, when the state directory's path is too long
}

// maxSocketPath is the longest unix socket path the node uses (sun_path has 104 bytes on macOS, 108 on Linux).
const maxSocketPath = 100

// prepare checks everything before a start: no system llama.cpp config file (it would apply options the args
// allowlist never saw), the pins, empty node-owned config and data directories for llama-server (where it would
// look for a user config file, Vulkan layers and similar), and a new API key. my is this start's preparation
// (prepGen): once a later start began, it changes nothing any more, and its clean removes only its own
// temporary directories, never the later start's files at the same paths.
func (s *Server) prepare(ctx context.Context, pr *progress, my int64) (*launch, error) {
	current := func() bool { return s.prepGen.Load() == my }
	setIfCurrent := func(f func()) { // once ctx ended the status says why: refused or paused
		s.set(func() {
			if current() && ctx.Err() == nil {
				f()
			}
		})
	}
	bin, err := s.ResolveBinary()
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(systemConfigINI); err == nil || !errors.Is(err, os.ErrNotExist) {
		return nil, refused("%s exists: llama-server would read options from it that the node does not check; "+
			"remove it to serve chat models (docs/LLM.md)", systemConfigINI)
	}
	setIfCurrent(func() { s.state, s.err = StateLoading, "" })
	pins, watch, warns, err := verifyStart(ctx, pr, s.Config, bin, s.PinFile, s.Log)
	setIfCurrent(func() { s.warns = warns })
	if err != nil {
		return nil, err
	}
	// from here on the files at fixed paths: only while this is the latest start
	s.prepMu.Lock()
	defer s.prepMu.Unlock()
	if !current() {
		return nil, errors.New("a later start of llama-server began meanwhile")
	}
	s.set(func() { s.pins = &pins })
	l := &launch{watch: watch}
	var shared []func() // removes what this start made at fixed paths
	var own []string    // its temporary directories (unique names)
	cleanUp := func() { // with prepMu held
		if current() {
			for _, f := range slices.Backward(shared) {
				f()
			}
		}
		for _, d := range own {
			os.RemoveAll(d)
		}
	}
	fail := func(err error) (*launch, error) { cleanUp(); return nil, err }
	var base string
	if s.PinFile != "" {
		base = filepath.Dir(s.PinFile)
	} else {
		if base, err = os.MkdirTemp("", "llama-server-"); err != nil {
			return nil, err
		}
		own = append(own, base)
	}
	pinnedBin, _, _, _ := RealFiles(watch)
	leftover := stopLeftover(base, s.ID, pinnedBin) // a llama-server a killed node left behind, if it runs this pinned binary
	s.set(func() { s.leftover = leftover })
	shared = append(shared, func() { os.Remove(runFile(base, s.ID)) })
	fresh := func(name string) (string, error) {
		d := filepath.Join(base, name)
		if err := os.RemoveAll(d); err != nil {
			return "", err
		}
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(d) // a sandbox matches real paths (macOS: /var is /private/var)
	}
	cfgDir, err := fresh("llama-config-" + s.ID) // one per model: engines never share writable directories
	if err != nil {
		return fail(err)
	}
	dataDir, err := fresh("llama-data-" + s.ID)
	if err != nil {
		return fail(err)
	}
	runDir, err := fresh("llama-run-" + s.ID)
	if err != nil {
		return fail(err)
	}
	l.base, l.write = base, []string{cfgDir, dataDir, runDir}
	var k [32]byte
	_, _ = rand.Read(k[:])
	l.key = hex.EncodeToString(k[:])
	if s.PinFile != "" {
		kf := KeyFile(base, s.ID)
		shared = append(shared, func() { os.Remove(kf) })
		if err := WritePrivate(kf, []byte(l.key+"\n")); err != nil {
			return fail(fmt.Errorf("saving the llama-server API key: %w", err))
		}
	}
	l.env = append(childEnv(os.Environ()), "XDG_CONFIG_HOME="+cfgDir, "XDG_DATA_HOME="+dataDir, "XDG_DATA_DIRS=/usr/share",
		"VK_LOADER_LAYERS_DISABLE=~implicit~", "CUDA_CACHE_DISABLE=1", "LLAMA_API_KEY="+l.key,
		fmt.Sprintf("LLAMA_ARG_CACHE_RAM=%d", promptCacheMB))
	l.env = append(l.env, s.EnvPairs()...) // only allowedEnv pairs, with a pinned binary (Check)
	l.env = append(l.env, testEnv...)
	// start what was checked: the real binary, model, mmproj, draft and lora, not paths whose symlinks could change meanwhile
	c := s.Config
	l.bin, c.Model, c.MMProj, c.Draft = RealFiles(watch)
	c.Lora = RealLora(watch)
	if l.bin == "" || c.Model == "" || (s.Lora != "") != (c.Lora != "") {
		return fail(errors.New("internal: the checked files are missing")) // cannot happen: Verify lists them
	}
	l.args = c.args(0)
	if takesSocket(l.bin, watch) { // listen on a unix socket in llama-server's own directory: no network needed
		l.sock = filepath.Join(runDir, "llama.sock")
		if len(l.sock) > maxSocketPath {
			short, err := os.MkdirTemp("", "kn-llm-")
			if err == nil {
				own = append(own, short)
				short, err = filepath.EvalSymlinks(short)
			}
			if err != nil {
				return fail(err)
			}
			l.sock, l.tmp = filepath.Join(short, "llama.sock"), short
			l.write = append(l.write, short)
		}
	}
	l.clean = func() { s.prepMu.Lock(); defer s.prepMu.Unlock(); cleanUp() }
	return l, nil
}

// spareMB is what a start leaves free beside the model (FreeMB).
const spareMB = 256

// process runs llama-server once: until it exits (an error), is deactivated or ctx ends (nil), fails to load in
// time or stops answering health checks (an error; it is stopped), or a pinned file changes or it loads a
// library that is not pinned (a *RefusedError).
func (s *Server) process(ctx context.Context) error {
	// the start's file system steps end when the node stops or the model is paused
	stepCtx, stepStop := context.WithCancel(ctx)
	defer stepStop()
	go func() { // every pause, not only the first change (a pause and resume, then a pause)
		for {
			active, changed := s.watch()
			if !active {
				stepStop()
				return
			}
			select {
			case <-changed:
			case <-stepCtx.Done():
				return
			}
		}
	}()
	select {
	case s.turn <- struct{}{}:
		defer func() { <-s.turn }()
	case <-stepCtx.Done():
		return nil
	}
	if s.FreeMB != nil {
		if free := s.FreeMB(); free > 0 && free < s.MemoryMB+spareMB {
			return fmt.Errorf("not enough memory: the model needs %d MB plus %d MB to spare, %d MB is free", s.MemoryMB, spareMB, free)
		}
	}
	my := s.prepGen.Add(1) // a preparation of an earlier start that is still running changes nothing from now
	// checking the files (hashing them) has no deadline while it reads, only one for reading nothing (a hung file
	// system); it ends with this start (a pause, a node stop), so an abandoned hash does not go on
	prepCtx, endPrep := context.WithCancelCause(stepCtx)
	defer endPrep(nil)
	pr, stallAfter := &progress{}, hashStall // read here: the watchdog may outlive this start
	pr.tick()
	s.set(func() { s.prog = pr })
	defer s.set(func() {
		if s.prog == pr {
			s.prog = nil
		}
	})
	go func() {
		t := time.NewTicker(stallAfter / 10)
		defer t.Stop()
		for {
			select {
			case <-prepCtx.Done():
				return
			case <-t.C:
				if pr.stalled(stallAfter) {
					endPrep(errStalled)
					return
				}
			}
		}
	}()
	var l *launch           // read here only when the step finished (fsStep's done)
	prepHook := prepareHook // read here, not in the step's goroutine, which may outlive this start
	prepared := make(chan struct{})
	finished, err := fsStep(prepCtx, 0, "checking llama-server's files", func() (err error) {
		defer close(prepared)
		if prepHook != nil {
			prepHook(pr)
		}
		l, err = s.prepare(prepCtx, pr, my)
		return err
	}, func() {
		if l != nil {
			l.clean() // a prepare that finished after the node gave up on it: removes only what is still its own
		}
	})
	if (!finished || err != nil) && errors.Is(context.Cause(prepCtx), errStalled) {
		return refusedForNow(prepared, "checking llama-server's files made no progress for %s (a hung file system?)", stallAfter)
	}
	if !finished || err != nil {
		return err
	}
	endPrep(nil) // the watchdog's job is done
	s.set(func() {
		if s.prog == pr {
			s.prog = nil
		}
	})
	defer l.clean()
	port := s.Port
	if port == 0 && l.sock == "" {
		if port, err = freePort(); err != nil {
			return err
		}
	}
	args := slices.Clone(l.args)
	for i := range args {
		switch {
		case i > 0 && args[i-1] == "--port":
			args[i] = fmt.Sprint(port)
		case i > 0 && args[i-1] == "--host" && l.sock != "":
			args[i] = l.sock
		}
	}
	plan := sandboxPlan{Bin: l.bin, Args: args, Dir: filepath.Dir(l.bin), Write: l.write, Socket: l.sock, Port: port,
		CPUOnly: s.GPULayers != nil && *s.GPULayers == 0, MemoryMB: s.engineMemoryMB(s.NodeMemMB)}
	if sandboxGOOS == "linux" {
		plan.Helper = execHelper()
		if !plan.CPUOnly { // a CPU-only model gets no GPU device
			plan.Devices = gpuDevices()
		}
		if plan.Helper != "" {
			plan.ReadFiles = append(plan.ReadFiles, plan.Helper)
		}
	}
	// the sandbox's paths: file system calls on paths the user chose, under a deadline (a hung mount refuses this
	// start rather than block it), and a node stop or pause never waits for them
	hook := planHook // read here, not in the step's goroutine, which may outlive this start
	finished, err = fsStep(stepCtx, planTimeout, "planning llama-server's sandbox", func() error {
		if hook != nil {
			hook()
		}
		var listed []string
		listed, plan.ReadDirs, plan.ListDirs = readSet(l.watch, l.bin, wholeDirOK(protectedDirs(s.NodeDirs)))
		plan.ReadFiles = append(plan.ReadFiles, listed...)
		plan.ReadLinks = pinnedLinks(l.watch, listed)
		if sandboxGOOS != "linux" {
			return nil
		}
		protected := protectedDirs(s.NodeDirs)
		if err := checkReadPaths(s.SandboxReadPaths, protected); err != nil {
			return err
		}
		plan.Root, plan.RootLinks = rootPaths(plan, s.SandboxReadPaths, protected)
		return checkNodeDirsOutside(s.NodeDirs, plan.Root)
	}, nil)
	if !finished || err != nil { // plan is not touched again by a step given up on: it is not used
		return err
	}
	sb, err := startSandbox(s, ctx, plan, l.env, l.base)
	if err != nil {
		return err
	}
	defer sb.clean()
	if sb.status.Kind == KindNone && s.sandboxMode() != SandboxOff {
		s.Log.Warn("llama-server runs without a sandbox", "why", strings.Join(sb.status.Missing, "; "))
	}
	if sandboxGOOS == "linux" && !sb.scoped {
		s.Log.Warn("llama-server has no memory cap of its own: no systemd user manager, it shares the node's cgroup")
	}
	pctx, stop := context.WithCancel(ctx)
	defer stop()
	var llamaPID atomic.Int64 // llama-server's own process (inside the sandbox), once found
	var checks sync.WaitGroup // the check goroutines: process waits for them (bounded) before it returns
	defer func() {
		stop()
		done := make(chan struct{})
		go func() { checks.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(checkTimeout + 5*time.Second): // one stuck in a hung file system: its write is gen-tied
		}
	}()
	cmd := exec.CommandContext(pctx, sb.argv[0], sb.argv[1:]...)
	cmd.Cancel = func() error { return sb.stop(cmd, int(llamaPID.Load())) }
	cmd.WaitDelay = 10 * time.Second
	cmd.SysProcAttr = engineAttr()
	cmd.Env = launchEnv(sb, l.env)
	cmd.ExtraFiles = sb.files
	cmd.Dir = filepath.Dir(l.bin) // ggml looks for backend plugins in the working directory too: the pinned one
	out := &lineWriter{line: s.logLine}
	cmd.Stdout, cmd.Stderr = out, out
	sbs := sb.status
	s.set(func() {
		s.tail, s.backend, s.runWarns, s.sbox, s.landlock, s.enginePID, s.helper = nil, "", nil, &sbs, "", 0, plan.Helper != ""
		s.served, s.quoting = false, false
		s.gen++
	})
	if err := Changed(l.watch); err != nil { // a file or plugin directory changed since the check
		return err
	}
	if !s.mayStart() { // paused, or the node stops, while the sandbox was set up
		return nil
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting %s: %w", sb.argv[0], err)
	}
	if sb.status.Kind == KindNone || sb.status.Kind == KindSandboxExec { // llama-server runs as the started process
		p := cmd.Process.Pid
		llamaPID.Store(int64(p))
		s.set(func() { s.enginePID = p })
		if !sb.scoped { // no unit or scope holds it: record it for the next start (stopLeftover)
			writeRunFile(l.base, s.ID, p, l.bin, l.tmp)
		}
	}
	if l.sock != "" {
		if d, err := os.Open(filepath.Dir(l.sock)); err == nil {
			s.set(func() { s.sockDir = d })
			defer func() { s.set(func() { s.sockDir = nil }); d.Close() }()
		}
	}
	watch, key, sock := l.watch, l.key, l.sock
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	if sock != "" {
		base = "http://" + socketHost
	}
	s.set(func() {
		s.state, s.err, s.base, s.pid, s.apiKey, s.sock = StateLoading, "", base, cmd.Process.Pid, key, sock
	})
	defer s.set(func() { s.sock = "" })
	s.Log.Info("llama-server started", "pid", cmd.Process.Pid, "port", port, "socket", sock, "sandbox", sb.status.Kind, "model", s.Model)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	halt := func() { stop(); <-exited }
	// findPID looks for llama-server's own process (a sandbox wrapper runs it as another process) for a while
	findPID := func(ctx context.Context) int {
		for i := 0; ; i++ {
			if p := llamaPID.Load(); p > 0 {
				return int(p)
			}
			if p := sb.pid(cmd); p > 0 {
				llamaPID.Store(int64(p))
				s.set(func() { s.pid, s.enginePID = p, p })
				if !sb.scoped { // a unit or scope is stopped by name
					writeRunFile(l.base, s.ID, p, l.bin, l.tmp)
				}
				return p
			}
			if i >= 40 || ctx.Err() != nil {
				return 0
			}
			time.Sleep(250 * time.Millisecond)
		}
	}

	// The sandbox of the running process is checked from outside right after the start (Linux): the status says
	// what was confirmed, and "require" stops llama-server when a namespace, the read-only root or the hiding
	// of the node's files is not there. The model counts as loaded only after this check.
	// checkOnce checks the running sandbox of pid and puts the result in the status; it returns the refusal
	// "require" makes of a gap (nil under "auto": the gaps make the model serve only its owner)
	s.mu.Lock()
	myGen := s.gen
	s.mu.Unlock()
	// The gaps the loop below finds (a check that does not answer, mapped files that could not be listed) hold
	// until a check clears them, also across a status that checkOnce rebuilds; guarded by s.mu.
	const noAnswerMsg = "the running checks of llama-server do not answer (a hung file system?)"
	const unlistedMsg = "the files llama-server loaded could not be listed"
	loopGaps := map[string]bool{}
	applyGaps := func(c *SandboxStatus) { // with s.mu held
		c.Failed, c.Missing = slices.Clone(c.Failed), slices.Clone(c.Missing)
		for _, m := range []string{noAnswerMsg, unlistedMsg} {
			c.Failed = slices.DeleteFunc(c.Failed, func(f string) bool { return f == m })
			c.Missing = slices.DeleteFunc(c.Missing, func(f string) bool { return f == m })
			if loopGaps[m] {
				c.Failed, c.Missing = append(c.Failed, m), append([]string{m}, c.Missing...)
			}
		}
	}
	checkOnce := func(pid int) error {
		type result struct{ ok, bad, failed []string }
		id, claimed := s.claimCheck()
		if !claimed { // at most one stuck check per model for the node's life: no second one meanwhile
			m := "the previous check of the running sandbox is still pending (a hung file system?)"
			if s.pendingWarned.CompareAndSwap(false, true) { // once per stuck check, not every recheck
				s.Log.Warn("sandbox check skipped: the previous one is still pending", "hint", "a hung file system")
			}
			st := sb.status
			st.Checked, st.Failed, st.Missing = true, []string{m}, append([]string{m}, st.Missing...)
			s.set(func() {
				if s.gen == myGen {
					applyGaps(&st)
					s.sbox = &st
				}
			})
			if s.sandboxMode() == SandboxRequire {
				return refused("llm %s: sandbox \"require\", but %s", s.ID, m)
			}
			return nil
		}
		res := make(chan result, 1)
		s.pendingWarned.Store(false)
		// a hung file system (NFS, FUSE) must not stop the checks: a deadline; a late answer only fills res (buffered),
		// which nothing reads any more, so this goroutine is not waited for
		verify := verifyRunning // read here: the goroutine may outlive this check
		go func() {
			ok, bad, failed := verify(pid, sb.status, plan, hiddenProbes([]string{s.PinFile, KeyFile(l.base, s.ID),
				filepath.Join(l.base, "llm-"+s.ID+".env")}, s.NodeDirs, plan))
			s.releaseCheck(id)
			res <- result{ok, bad, failed}
		}()
		var ok, bad, failed []string
		select {
		case r := <-res:
			ok, bad, failed = r.ok, r.bad, r.failed
		case <-time.After(checkTimeout): // a gap: "require" refuses, "auto" serves the owner only (no restart)
			m := fmt.Sprintf("the check of the running sandbox did not finish within %s", checkTimeout)
			bad, failed = []string{m}, []string{m}
		}
		st := sb.status
		st.Active = append(ok, slices.DeleteFunc(slices.Clone(st.Active), func(a string) bool { // a confirmed one replaces its "(set)"
			return strings.HasSuffix(a, "(checked)") || slices.Contains(ok, strings.TrimSuffix(a, "(set)")+"(checked)")
		})...)
		st.Missing, st.Checked, st.Failed = append(bad, st.Missing...), true, failed
		s.set(func() {
			if s.gen == myGen { // a late check of an earlier engine never overwrites the status of a later one
				applyGaps(&st)
				s.sbox = &st
			}
		})
		if len(failed) == 0 {
			return nil
		}
		s.Log.Warn("the sandbox of llama-server is not what it should be", "missing", strings.Join(failed, "; "))
		if s.sandboxMode() == SandboxRequire {
			return refused("llm %s: sandbox \"require\", but the running llama-server is not contained: %s", s.ID, strings.Join(failed, "; "))
		}
		return nil
	}
	// recheckSandbox repeats the check with each later pin check (a socket or mount that appears later)
	var recheckSandbox func(ctx context.Context) error
	if checksRunning(sb) {
		recheckSandbox = func(ctx context.Context) error {
			if pid := int(llamaPID.Load()); pid > 0 {
				return checkOnce(pid)
			}
			return nil
		}
	}
	verified := make(chan error, 1)
	vdone := make(chan struct{})
	var verr error // the check's refusal; written before vdone closes, read after
	checks.Add(1)
	go func() {
		defer checks.Done()
		defer close(vdone)
		if !checksRunning(sb) {
			return
		}
		vctx, cancel := context.WithTimeout(pctx, 30*time.Second)
		defer cancel()
		pid := findPID(vctx)
		if pid <= 0 {
			if s.sandboxMode() == SandboxRequire {
				verr = refused("llm %s: llama-server's process in the sandbox was not found, so its sandbox cannot be checked", s.ID)
				verified <- verr
			}
			return
		}
		verr = checkOnce(pid)
		if verr != nil {
			verified <- verr
		}
	}()

	// The running checks (pinned files, plugin directories, mapped files) run off this loop, so pausing, stopping
	// and health checks never wait for them. The first one, once the model has loaded, must succeed before the
	// model counts as loaded; a later one that cannot list the mapped files is a gap (owner only; "require" stops
	// the model), as is one that does not answer within 2*checkTimeout + noAnswerGrace.
	checkDone := make(chan error, 1)
	checking, noAnswer := false, false
	var stuck <-chan time.Time // fires when the running check is late
	var stuckT *time.Timer
	defer func() {
		if stuckT != nil {
			stuckT.Stop()
		}
	}()
	// gap marks m as a gap of this engine (on) or not any more (off): kept here, not only in the status, so a
	// rebuilt status (checkOnce) keeps it; once in the lists, so a check that flaps does not grow them
	gap := func(m string, on bool) {
		s.set(func() {
			loopGaps[m] = on
			if s.gen == myGen && s.sbox != nil {
				c := *s.sbox
				applyGaps(&c)
				s.sbox = &c
			}
		})
	}
	startCheck := func() {
		if checking {
			return
		}
		checking = true
		stuckT = time.NewTimer(2*checkTimeout + noAnswerGrace)
		stuck = stuckT.C
		hook := pinCheckHook // read here: the goroutine may outlive this start
		checks.Add(1)
		go func() {
			defer checks.Done()
			cctx, cancel := context.WithTimeout(pctx, 90*time.Second)
			defer cancel()
			select { // the sandbox check first: the model never counts as loaded before it
			case <-vdone:
			case <-cctx.Done():
				checkDone <- refused("the check of llama-server's sandbox did not finish; stopped it. Restart the node to try again")
				return
			}
			if verr != nil {
				checkDone <- verr
				return
			}
			if recheckSandbox != nil {
				if err := recheckSandbox(cctx); err != nil {
					checkDone <- err
					return
				}
			}
			for _, d := range append(slices.Clone(plan.ReadDirs), wholeLoaderDirs(plan, s.SandboxReadPaths)...) { // shown whole only while llama.cpp-only
				if !dedicatedDir(d) {
					checkDone <- &restartError{fmt.Errorf("%s now holds other files than llama.cpp's; restarting llama-server to show only its pinned files", d)}
					return
				}
			}
			if hook != nil {
				hook()
			}
			err := Changed(watch)
			if err == nil {
				if pid := findPID(cctx); pid > 0 {
					err = checkMapped(cctx, pid, watch)
				} else {
					err = errors.New("llama-server's process in the sandbox was not found")
				}
			}
			checkDone <- err
		}()
	}

	loadFor := time.Duration(s.StartTimeoutSec) * time.Second
	if loadFor <= 0 {
		loadFor = 5 * time.Minute
	}
	startBy := time.Now().Add(loadFor)
	loaded, fails := false, 0
	t := time.NewTicker(s.LoadPoll)
	defer t.Stop()
	recheck := s.PinRecheck
	if recheck <= 0 {
		recheck = 2 * time.Minute
	}
	pinT := time.NewTicker(recheck)
	defer pinT.Stop()
	for {
		active, changed := s.watch()
		if !active { // looked at here, not only when it changes: a pause may arrive while this loop is busy
			halt()
			s.Log.Info("llama-server stopped (paused)")
			return nil
		}
		select {
		case <-stuck: // this check did not answer in time (checked on its own timer, not at the next pin tick)
			stuck = nil
			if !noAnswer {
				noAnswer = true // owner only until it answers (no restart: a hung file system would loop)
				s.Log.Warn(noAnswerMsg)
				gap(noAnswerMsg, true)
				if s.sandboxMode() == SandboxRequire {
					err := refused("llm %s: sandbox \"require\", but %s", s.ID, noAnswerMsg)
					s.set(func() { s.state, s.err = StateError, err.Error() }) // at once: process waits for the stuck check a while
					halt()
					return err
				}
			}
		case <-pinT.C:
			if loaded {
				startCheck()
			}
		case err := <-checkDone:
			checking, noAnswer, stuck = false, false, nil // the next check that does not answer is flagged again
			stuckT.Stop()
			gap(noAnswerMsg, false)
			if err == nil {
				gap(unlistedMsg, false) // listed again: the next check decides
			}
			var re *RefusedError
			var rs *restartError
			switch {
			case err != nil && (errors.As(err, &re) || errors.As(err, &rs)):
				halt()
				return err
			case err != nil && !loaded: // fail closed: what llama-server loaded is unknown
				halt()
				return refusedForNow(nil, "cannot check the files llama-server loaded (%v); stopped it", err)
			case err != nil: // a gap like the sandbox check's: owner only, "require" stops the model
				s.Log.Warn("cannot check the files llama-server loaded", "err", err)
				s.addRunWarn("cannot check the files llama-server loaded: " + err.Error())
				gap(unlistedMsg, true)
				if s.sandboxMode() == SandboxRequire {
					halt()
					return refused("llm %s: sandbox \"require\", but %s (%v); stopped it", s.ID, unlistedMsg, err)
				}
			case !loaded:
				loaded = true
				s.set(func() { s.state, s.served = StateLoaded, true })
				s.Log.Info("chat model loaded", "backend", s.Status().Backend)
				t.Reset(s.HealthEvery)
			}
		case err := <-verified:
			halt()
			return err
		case err := <-exited:
			return fmt.Errorf("llama-server exited (%v); last output: %s", err, s.lastOutput())
		case <-ctx.Done():
			halt()
			return nil
		case <-changed:
		case <-t.C:
			code, herr := s.health(ctx, base)
			switch {
			case code == 200:
				fails = 0
				if !loaded {
					startCheck() // the files llama-server just loaded
				}
			case !loaded:
				if time.Now().After(startBy) {
					halt()
					return fmt.Errorf("model did not load within %s (health %d %v)", loadFor, code, herr)
				}
			default:
				if fails++; fails >= 3 {
					halt()
					return fmt.Errorf("llama-server stopped answering health checks (%d %v)", code, herr)
				}
			}
		}
	}
}

// addRunWarn records a warning of a running check for Status (the last 8, with the time).
func (s *Server) addRunWarn(w string) {
	s.set(func() {
		s.runWarns = append(s.runWarns, time.Now().UTC().Format(time.RFC3339)+" "+w)
		if len(s.runWarns) > 8 {
			s.runWarns = s.runWarns[len(s.runWarns)-8:]
		}
	})
}

// What llama-server prints while it serves can quote a chat, also over several lines: "got exception: {…}", "unparsed …
// output: …", the prompt after a grammar error. lineStamp starts each of its own lines, lineFrom names their function,
// ggmlFrom those of the libraries that never see text.
var (
	lineStamp = regexp.MustCompile(`^\d+\.\d\d\.\d{3}\.\d{3} [A-Z] `)
	lineFrom  = regexp.MustCompile(`^(?:(?:srv|slot|que) +\S+|\w*_\w+): `)
	ggmlFrom  = regexp.MustCompile(`^(?:ggml|llama)_\w+: `)
	lineText  = regexp.MustCompile(`:(?: |$)`)
)

// withoutText is a line of a serving llama-server without what can quote a chat: everything after the first colon of its
// message, and the lines that follow until the next stamped one (ok false). A build that prints no stamps is not heard
// again after the first such line.
func (s *Server) withoutText(l string) (string, bool) {
	stamp := lineStamp.FindString(l)
	if s.quoting && stamp == "" {
		return "", false
	}
	s.quoting = false
	msg := l[len(stamp):]
	if ggmlFrom.MatchString(msg) {
		return l, true
	}
	from := lineFrom.FindString(msg)
	if i := lineText.FindStringIndex(msg[len(from):]); i != nil {
		s.quoting = true
		return l[:len(stamp)+len(from)+i[0]], true
	}
	return l, true
}

// logLine keeps one line of llama-server's output for the log and Status.
func (s *Server) logLine(l string) {
	s.mu.Lock()
	ok := true
	if s.served {
		l, ok = s.withoutText(l)
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	s.Log.Debug("llama-server", "out", l)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backend == "" {
		s.backend = BackendFromLog(l)
	}
	if s.helper && (strings.HasPrefix(l, LandlockYes) || strings.HasPrefix(l, LandlockNo)) {
		if s.landlock == "" { // the helper's line comes first; llama-server cannot print one before it
			s.landlock = l
		}
		return
	}
	s.tail = append(s.tail, l)
	if len(s.tail) > 8 {
		s.tail = s.tail[len(s.tail)-8:]
	}
}

func (s *Server) lastOutput() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tail) == 0 {
		return "(none)"
	}
	return strings.Join(s.tail, " | ")
}

// childEnvKeep are the variables llama-server gets from the node's environment: the basics, and GPU device
// selection. Everything else stays out: LLAMA_ARG_* and LLAMA_* set options like flags (past the args allowlist;
// prepare sets its own),
// LD_* and DYLD_* load other code, and other GGML_* variables change the backends.
var childEnvKeep = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "TMPDIR", "TZ",
	"CUDA_VISIBLE_DEVICES", "CUDA_DEVICE_ORDER", "HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES", "GPU_DEVICE_ORDINAL",
	"HSA_OVERRIDE_GFX_VERSION", "ONEAPI_DEVICE_SELECTOR", "ZE_AFFINITY_MASK",
	"GGML_VK_VISIBLE_DEVICES", "GGML_CUDA_DEVICES", "GGML_METAL_DEVICES", "GGML_OPENCL_DEVICE"}

// testEnv is added to llama-server's environment in tests (the fake llama-server).
var testEnv []string

// childEnv is the part of env llama-server may see (childEnvKeep and LC_*).
func childEnv(env []string) []string {
	out := make([]string, 0, len(childEnvKeep))
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		if slices.Contains(childEnvKeep, k) || strings.HasPrefix(k, "LC_") {
			out = append(out, e)
		}
	}
	return out
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, errors.New("no free localhost port: " + err.Error())
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// lineWriter splits a process's output into lines.
type lineWriter struct {
	mu   sync.Mutex
	buf  []byte
	line func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := strings.IndexByte(string(w.buf), '\n')
		if i < 0 {
			if len(w.buf) > 4096 { // a very long line: flush it
				w.line(string(w.buf))
				w.buf = w.buf[:0]
			}
			return len(p), nil
		}
		if l := strings.TrimRight(string(w.buf[:i]), "\r"); l != "" {
			w.line(l)
		}
		w.buf = w.buf[i+1:]
	}
}
