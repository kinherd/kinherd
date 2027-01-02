// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type otherKey struct{}

// ownersJobs tells other owners' jobs by otherJob.
func ownersJobs(ctx context.Context) (other, known bool) { return ctx.Value(otherKey{}) != nil, true }

func otherJob(ctx context.Context) context.Context { return context.WithValue(ctx, otherKey{}, true) }

// What another owner's request costs on a package's model is bounded: the answer's length, one answer, and it uses no
// prompt read before. The owner's own requests and the models of config.json keep their limits.
func TestOtherOwnersRequestIsBounded(t *testing.T) {
	up := httptest.NewServer(fakeLlama("m", nil))
	defer up.Close()
	for _, c := range []struct {
		name           string
		pkg, other     bool
		ask, max, want int
	}{
		{"another owner", true, true, 3000, 2048, MaxOtherOwnerTokens},
		{"another owner who asks for little", true, true, 7, 2048, 7},
		{"another owner of a model with short answers", true, true, 3000, 100, 100},
		{"the owner", true, false, 3000, 2048, 2048},
		{"config.json", false, true, 3000, 2048, 2048},
	} {
		s := New(Config{ID: "m", URL: up.URL, MaxTokens: c.max}, quiet())
		s.OtherOwner, s.Package, s.LoadPoll = ownersJobs, c.pkg, 10*time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		s.SetActive(true)
		go s.Run(ctx)
		waitState(t, s, StateLoaded)
		job := ctx
		if c.other {
			job = otherJob(ctx)
		}
		body, _ := json.Marshal(map[string]any{"messages": []any{map[string]string{"role": "user", "content": "x"}}, "max_tokens": c.ask, "n": 5,
			"logprobs": true, "top_logprobs": 1000000})
		if a := s.Chat(job, body, 4, nil); a.Status != 200 {
			t.Fatalf("%s: %d %s", c.name, a.Status, a.Body)
		}
		var sent map[string]any
		_ = json.Unmarshal([]byte(lastBody.Load().(string)), &sent)
		if sent["max_tokens"] != float64(c.want) {
			t.Errorf("%s: max_tokens %v, want %d", c.name, sent["max_tokens"], c.want)
		}
		bounded := c.pkg && c.other
		for _, k := range []string{"n", "logprobs", "top_logprobs"} {
			if _, passed := sent[k]; passed == bounded {
				t.Errorf("%s: %s = %v", c.name, k, sent[k])
			}
		}
		if cache, set := sent["cache_prompt"]; set != bounded || set && cache != false {
			t.Errorf("%s: cache_prompt = %v", c.name, cache)
		}
		cancel()
	}
}

// slowChat is a url model of a package whose answers wait until goOn closes; asked counts the requests that reached it.
func slowChat(t *testing.T) (s *Server, asked *atomic.Int32, goOn chan struct{}) {
	asked, goOn = new(atomic.Int32), make(chan struct{})
	mux := fakeLlama("m", nil)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			asked.Add(1)
			<-goOn
		}
		mux.ServeHTTP(w, r)
	}))
	s = New(Config{ID: "m", URL: up.URL}, quiet())
	s.OtherOwner, s.Package, s.LoadPoll = ownersJobs, true, 10*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); up.Close() })
	s.SetActive(true)
	go s.Run(ctx)
	waitState(t, s, StateLoaded)
	return s, asked, goOn
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("never: " + what)
}

// Another owner never waits for a package's model, so the owner waits for one answer of theirs at most.
func TestOtherOwnerNeverWaits(t *testing.T) {
	s, asked, goOn := slowChat(t)
	ctx := context.Background()
	answers := make(chan Answer, 2)
	go func() { answers <- s.Chat(otherJob(ctx), []byte(question), 4, nil) }()
	until(t, "the first request runs", func() bool { return asked.Load() == 1 })
	go func() { answers <- s.Chat(ctx, []byte(question), 4, nil) }()
	until(t, "the owner waits", func() bool { return s.queued.Load() == 1 })
	busy := make(chan Answer, 1)
	go func() { busy <- s.Chat(otherJob(ctx), []byte(question), 4, nil) }()
	select {
	case a := <-busy:
		if a.Status != 429 {
			t.Errorf("another owner behind a running request: %d %s", a.Status, a.Body)
		}
	case <-time.After(5 * time.Second):
		t.Error("another owner waits")
	}
	close(goOn)
	for range 2 {
		if a := <-answers; a.Status != 200 {
			t.Errorf("%d %s", a.Status, a.Body)
		}
	}
}

// A request that waited while the model was told to stop never reaches it, also when its server still runs.
func TestStoppedWhileARequestWaits(t *testing.T) {
	s, asked, goOn := slowChat(t)
	ctx := context.Background()
	answers := make(chan Answer, 2)
	go func() { answers <- s.Chat(ctx, []byte(question), 4, nil) }()
	until(t, "the first request runs", func() bool { return asked.Load() == 1 })
	go func() { answers <- s.Chat(ctx, []byte(question), 4, nil) }()
	until(t, "the second waits", func() bool { return s.queued.Load() == 1 })
	s.mu.Lock() // told to stop, and its llama-server has not ended yet
	s.active = false
	s.mu.Unlock()
	close(goOn)
	a, b := <-answers, <-answers
	if got := [2]int{min(a.Status, b.Status), max(a.Status, b.Status)}; got != [2]int{200, 503} || asked.Load() != 1 {
		t.Errorf("answers %v, %d requests reached the model", got, asked.Load())
	}
}

// A package that its publisher did not sign stays its owner's.
func TestOwnerOnlyByThePackage(t *testing.T) {
	s, asked, goOn := slowChat(t)
	close(goOn)
	s.OwnerOnly = "its package is not signed"
	if a := s.Chat(otherJob(context.Background()), []byte(question), 4, nil); a.Status != 503 || asked.Load() != 0 {
		t.Errorf("another owner: %d %s", a.Status, a.Body)
	}
	if got := s.Status().OwnerOnly; got != s.OwnerOnly {
		t.Errorf("status %q", got)
	}
	if a := s.Chat(context.Background(), []byte(question), 4, nil); a.Status != 200 {
		t.Errorf("the owner: %d %s", a.Status, a.Body)
	}
}

// A model that does not fit says so with both numbers, and starts once the memory is there.
func TestMemoryForTheModel(t *testing.T) {
	macLike(t)
	d := tempDir(t)
	var free atomic.Int32
	free.Store(5255)
	s, stop := startFake(t, Config{ID: "m", Model: writeFile(t, filepath.Join(d, "m.gguf"), "weights"), MemoryMB: 5000}, filepath.Join(d, "state", PinFileName),
		func(s *Server) {
			s.Package, s.Memory = true, &Memory{Now: func() (int, int) { return int(free.Load()), 0 }}
		})
	defer stop()
	waitState(t, s, StateError)
	if got := s.Status().Error; !strings.Contains(got, "needs 5000 MB") || !strings.Contains(got, "5255 MB is free") {
		t.Errorf("error %q", got)
	}
	free.Store(5256)
	waitState(t, s, StateLoaded)
}

// A model holds its memory from before its start, whether config.json or a package has it, until its llama-server ended.
func TestMemoryOfAStartingModel(t *testing.T) {
	macLike(t)
	d := tempDir(t)
	oldHook := prepareHook
	defer func() { prepareHook = oldHook }()
	goOn, started := make(chan struct{}), make(chan struct{}, 9)
	prepareHook = func(*progress) { started <- struct{}{}; <-goOn }
	var total atomic.Int32
	total.Store(32000)
	mem := &Memory{Now: func() (int, int) { return 7900, int(total.Load()) }}
	start := func(id string, pkg bool) (*Server, context.CancelFunc) {
		return startFake(t, Config{ID: id, Model: writeFile(t, filepath.Join(d, id+".gguf"), "weights"), MemoryMB: 5000}, filepath.Join(d, "state", PinFileName),
			func(s *Server) { s.Package, s.Memory = pkg, mem })
	}
	first, stop := start("first", false)
	defer stop()
	<-started
	second, stop2 := start("second", true)
	defer stop2()
	waitState(t, second, StateError)
	if got := second.Status().Error; !strings.Contains(got, "needs 5000 MB") || !strings.Contains(got, "2900 MB is free") {
		t.Errorf("beside a model that starts: %q", got)
	}
	total.Store(8000)
	close(goOn)
	waitState(t, first, StateLoaded)
	until(t, "the error names what is left beside a loaded model", func() bool { return strings.Contains(second.Status().Error, "3000 MB is free") })
	first.SetActive(false)
	waitState(t, second, StateLoaded)
	if st := first.Status(); st.PID != 0 {
		t.Errorf("the first still runs: %+v", st)
	}
}

// A package's model that waits for memory does not try in a fixed rhythm: in step with an entry of config.json that fails
// again and again it would find that one's memory taken each time.
func TestPackageTriesOutOfStep(t *testing.T) {
	macLike(t)
	d := tempDir(t)
	tries := make(chan time.Time, 100)
	s, stop := startFake(t, Config{ID: "m", Model: writeFile(t, filepath.Join(d, "m.gguf"), "weights"), MemoryMB: 5000}, filepath.Join(d, "state", PinFileName),
		func(s *Server) {
			s.Package, s.MaxBackoff = true, 100*time.Millisecond
			s.Memory = &Memory{Now: func() (int, int) {
				select {
				case tries <- time.Now():
				default:
				}
				return 1000, 8000
			}}
		})
	defer stop()
	shortest, last := time.Hour, <-tries
	for range 25 {
		next := <-tries
		shortest, last = min(shortest, next.Sub(last)), next
	}
	if shortest >= s.MaxBackoff {
		t.Errorf("the shortest wait is %s", shortest)
	}
}

// Two servers of one model id in one state directory (a config.json entry and the package that replaces it) share files and
// unit names: the second llama-server starts once the first has ended.
func TestOneServerPerModelAtATime(t *testing.T) {
	macLike(t)
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	first, stop := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer stop()
	waitState(t, first, StateLoaded)
	second, stop2 := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", "other-pins.json"))
	defer stop2()
	time.Sleep(300 * time.Millisecond)
	if st := second.Status(); st.State != StateUnloaded || st.PID != 0 {
		t.Fatalf("started beside the first: %+v", st)
	}
	first.SetActive(false)
	waitState(t, second, StateLoaded)
	if st := first.Status(); st.PID != 0 {
		t.Errorf("the first still runs: %+v", st)
	}
}
