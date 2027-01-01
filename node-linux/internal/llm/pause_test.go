// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// A pause (or a revocation) that arrives while the sandbox is set up is not lost: llama-server is not started at
// all, and it starts on the next resume.
func TestPauseWhileSandboxStarts(t *testing.T) {
	macLike(t)
	inner := startSandbox
	entered, goOn := make(chan struct{}, 8), make(chan struct{})
	startSandbox = func(s *Server, ctx context.Context, p sandboxPlan, env []string, base string) (*sandboxed, error) {
		entered <- struct{}{}
		<-goOn
		return inner(s, ctx, p, env, base)
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	<-entered
	s.SetActive(false)
	waitState(t, s, StateLoading)
	close(goOn)
	waitState(t, s, StateUnloaded)
	if _, err := os.Stat(runFile(filepath.Join(d, "state"), "m")); !os.IsNotExist(err) {
		t.Fatalf("llama-server was started while paused: %v", err)
	}
	s.mu.Lock()
	base := s.base // set once llama-server was started
	s.mu.Unlock()
	if base != "" {
		t.Fatalf("llama-server was started while paused (%s)", base)
	}
	s.SetActive(true)
	waitState(t, s, StateLoaded)
}

// A pause that arrives right after llama-server was started, before the loop watches for it, stops it.
func TestPauseRightAfterStart(t *testing.T) {
	macLike(t)
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	inner := startSandbox
	startSandbox = func(srv *Server, ctx context.Context, p sandboxPlan, env []string, base string) (*sandboxed, error) {
		sb, err := inner(srv, ctx, p, env, base)
		go func() { // pauses as soon as the process runs
			for {
				srv.mu.Lock()
				pid := srv.enginePID
				srv.mu.Unlock()
				if pid > 0 {
					srv.SetActive(false)
					return
				}
			}
		}()
		return sb, err
	}
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	waitFor(t, s, "stopped", func(st Status) bool { return !st.Active && st.State == StateUnloaded && st.PID == 0 })
}

// Once the node stops, llama-server runs on for the jobs, but when it ends no second one starts, also after the next look of
// the policy; and one whose sandbox is still set up does not start at all.
func TestStartNoMore(t *testing.T) {
	macLike(t)
	inner := startSandbox
	entered, goOn := make(chan struct{}, 8), make(chan struct{})
	startSandbox = func(s *Server, ctx context.Context, p sandboxPlan, env []string, base string) (*sandboxed, error) {
		entered <- struct{}{}
		<-goOn
		return inner(s, ctx, p, env, base)
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	<-entered
	s.StartNoMore()
	s.SetActive(true)
	close(goOn)
	waitFor(t, s, "off", func(st Status) bool { return !st.Active && st.State == StateUnloaded })

	s, cancel2 := startFake(t, Config{ID: "n", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel2()
	<-entered
	waitState(t, s, StateLoaded)
	s.StartNoMore()
	s.SetActive(true)
	if _, err := fakeGet(s, "/health"); err != nil || !s.Ready() {
		t.Errorf("the model that served is gone: %v", err)
	}
	_, _ = fakeGet(s, "/crash")
	waitFor(t, s, "off", func(st Status) bool { return !st.Active && st.State == StateUnloaded })
	s.SetActive(true)
	time.Sleep(100 * time.Millisecond) // the restart would come after 10 ms
	if st := s.Status(); st.Active || len(entered) != 0 {
		t.Errorf("started again: %+v", st)
	}
}

// A pause that arrives during a health check of a url model is not lost.
func TestPauseDuringHealthCheck(t *testing.T) {
	var s *Server
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 3 {
			s.SetActive(false)
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	s = New(Config{ID: "m", URL: srv.URL}, quiet())
	s.LoadPoll, s.HealthEvery = 10*time.Millisecond, 10*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.SetActive(true)
	go func() { defer close(done); s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor(t, s, "paused", func(st Status) bool { return !st.Active && st.State == StateUnloaded })
	if got := n.Load(); got != 3 {
		t.Errorf("%d health checks, want none after the pause in the third", got)
	}
}

// A pause stops a url model at once, also when its server hangs: no health check comes first.
func TestPauseWithHangingURLServer(t *testing.T) {
	var hang atomic.Bool
	gone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() {
			select {
			case <-r.Context().Done():
			case <-gone:
			}
		}
	}))
	defer srv.Close()
	defer close(gone)
	s := New(Config{ID: "m", URL: srv.URL}, quiet())
	s.LoadPoll, s.HealthEvery = 10*time.Millisecond, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.SetActive(true)
	go func() { defer close(done); s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitState(t, s, StateLoaded)
	hang.Store(true)
	start := time.Now()
	s.SetActive(false)
	waitState(t, s, StateUnloaded)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the pause took %s", took)
	}
}
