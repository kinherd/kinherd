// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
	// LoadPoll the period while it loads (default 500 ms); MaxBackoff caps the restart backoff (default 60 s).
	HealthEvery, LoadPoll, MaxBackoff time.Duration

	// PinFile keeps the first-use pins and the hash cache (pin.go); empty checks only config.json's digests.
	PinFile string

	client *http.Client
	sem    chan struct{}
	queued atomic.Int32

	mu       sync.Mutex
	active   bool
	changed  chan struct{} // closed and replaced when active changes
	state    string
	err      string
	backend  string
	base     string
	pid      int
	restarts int
	tail     []string // last lines of llama-server's output
	pin      string   // PinConfig, PinFirstUse or PinNone after the last check
	pins     Pins
}

// New returns an inactive server for c.
func New(c Config, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{Config: c, Log: log.With("llm", c.ID), client: &http.Client{}, sem: make(chan struct{}, c.parallel()),
		changed: make(chan struct{}), state: StateUnloaded}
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
	// Pin says where the digests of the model, mmproj and llama-server come from: "config", "first-use" or
	// "unpinned" (not checked yet); empty for a url model. Pins are the digests of the last check.
	Pin  string `json:"pin,omitempty"`
	Pins *Pins  `json:"pins,omitempty"`
}

// Status returns the current status.
func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{ID: s.ID, State: s.state, Error: s.err, Backend: s.backendLocked(), URL: s.base, PID: s.pid, Restarts: s.restarts, Active: s.active}
	if s.URL == "" {
		st.Pin = s.pin
		if st.Pin == "" {
			st.Pin = PinNone
		}
		if st.Pin != PinNone {
			p := s.pins
			st.Pins = &p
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

// SetActive starts (true) or stops (false) the model; Run does the work.
func (s *Server) SetActive(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == on {
		return
	}
	s.active = on
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *Server) watch() (bool, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active, s.changed
}

func (s *Server) set(f func()) { s.mu.Lock(); f(); s.mu.Unlock() }

// Run supervises the model until ctx ends (then llama-server is stopped).
func (s *Server) Run(ctx context.Context) {
	if s.HealthEvery <= 0 {
		s.HealthEvery = 15 * time.Second
	}
	if s.LoadPoll <= 0 {
		s.LoadPoll = 500 * time.Millisecond
	}
	if s.MaxBackoff <= 0 {
		s.MaxBackoff = time.Minute
	}
	if err := s.Check(); err != nil {
		s.set(func() { s.state, s.err = StateError, err.Error() })
		s.Log.Error("chat model not usable", "err", err)
		return
	}
	attempt := 0
	for ctx.Err() == nil {
		active, changed := s.watch()
		if !active {
			s.set(func() { s.state, s.err, s.pid = StateUnloaded, "", 0 })
			select {
			case <-ctx.Done():
			case <-changed:
			}
			attempt = 0
			continue
		}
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
		if active, _ := s.watch(); !active {
			continue
		}
		if err == nil {
			continue
		}
		var pe *PinError
		if errors.As(err, &pe) { // a swapped file stays swapped: no retry until the node restarts
			s.set(func() { s.state, s.err, s.pid = StateError, err.Error(), 0 })
			s.Log.Error("chat model refused", "err", err)
			<-ctx.Done()
			break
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

// health is one GET /health: 200 ready, 503 loading (llama-server), anything else broken.
func (s *Server) health(ctx context.Context, base string) (int, error) {
	hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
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
	for {
		code, err := s.health(ctx, base)
		s.set(func() {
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
		_, changed := s.watch()
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
			return nil
		case <-t.C:
		}
	}
}

// process runs llama-server once: until it exits (an error), is deactivated or ctx ends (nil), fails to load in
// time or stops answering health checks (an error; it is stopped).
func (s *Server) process(ctx context.Context) error {
	bin, err := exec.LookPath(s.binary())
	if err != nil {
		return fmt.Errorf("llama-server not found (%s): install llama.cpp or set llm[].binary (docs/LLM.md)", s.binary())
	}
	if a, err := filepath.Abs(bin); err == nil {
		bin = a
	}
	s.set(func() { s.state, s.err = StateLoading, "" })
	pins, source, err := Verify(s.Config, bin, s.PinFile, s.Log)
	if err != nil {
		return err
	}
	s.set(func() { s.pin, s.pins = source, pins })
	port := s.Port
	if port == 0 {
		if port, err = freePort(); err != nil {
			return err
		}
	}
	pctx, stop := context.WithCancel(ctx)
	defer stop()
	cmd := exec.CommandContext(pctx, bin, s.args(port)...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	cmd.Env = childEnv(os.Environ())
	out := &lineWriter{line: s.logLine}
	cmd.Stdout, cmd.Stderr = out, out
	s.set(func() { s.tail, s.backend = nil, "" })
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting %s: %w", bin, err)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	s.set(func() { s.state, s.err, s.base, s.pid = StateLoading, "", base, cmd.Process.Pid })
	s.Log.Info("llama-server started", "pid", cmd.Process.Pid, "port", port, "model", s.Model)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	halt := func() { stop(); <-exited }

	loadFor := time.Duration(s.StartTimeoutSec) * time.Second
	if loadFor <= 0 {
		loadFor = 5 * time.Minute
	}
	startBy := time.Now().Add(loadFor)
	loaded, fails := false, 0
	t := time.NewTicker(s.LoadPoll)
	defer t.Stop()
	for {
		_, changed := s.watch()
		select {
		case err := <-exited:
			return fmt.Errorf("llama-server exited (%v); last output: %s", err, s.lastOutput())
		case <-ctx.Done():
			halt()
			return nil
		case <-changed:
			if active, _ := s.watch(); !active {
				halt()
				s.Log.Info("llama-server stopped (paused)")
				return nil
			}
		case <-t.C:
			code, herr := s.health(ctx, base)
			switch {
			case code == 200:
				fails = 0
				if !loaded {
					loaded = true
					s.set(func() { s.state = StateLoaded })
					s.Log.Info("chat model loaded", "backend", s.Status().Backend)
					t.Reset(s.HealthEvery)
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

func (s *Server) logLine(l string) {
	s.Log.Debug("llama-server", "out", l)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backend == "" {
		s.backend = BackendFromLog(l)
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

// childEnv is the node's environment without llama.cpp's LLAMA_ARG_* variables, which set the same options as
// flags (a model URL, a Hugging Face repository, the host) and would get past the args allowlist, and without
// Hugging Face tokens.
func childEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(k, "LLAMA_ARG_") || k == "HF_TOKEN" || k == "HUGGING_FACE_HUB_TOKEN" || k == "LLAMA_API_KEY" {
			continue
		}
		out = append(out, e)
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
