// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// leavingServer is a model server that takes questions and never ends an answer. leave does what llama-server does when it
// is told to stop: nothing listens any more, and the connections of the running questions stay. While slow is set, its
// health checks are not answered.
func leavingServer(t *testing.T) (url string, asked chan struct{}, slow *atomic.Bool, leave func()) {
	t.Helper()
	asked, slow = make(chan struct{}, 8), &atomic.Bool{}
	end := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			if slow.Load() {
				<-r.Context().Done()
			}
			return
		}
		var req struct{ Stream bool }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"one\"}}]}\n\n"))
			w.(http.Flusher).Flush()
		}
		asked <- struct{}{}
		<-end
	}))
	t.Cleanup(func() { close(end); up.Close() })
	return up.URL, asked, slow, func() { _ = up.Listener.Close() }
}

func startURL(t *testing.T, url string) *Server {
	t.Helper()
	s := New(Config{ID: "m", URL: url, Parallel: 2}, quiet())
	s.LoadPoll, s.HealthEvery = 10*time.Millisecond, 50*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.SetActive(true)
	go func() { defer close(done); s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitState(t, s, StateLoaded)
	return s
}

const question = `{"messages":[{"role":"user","content":"x"}]}`

// A url model's server that stops listening ends the running questions, whole and streamed, with the answer for a model
// that is not running; once it listens again, questions are taken again.
func TestQuestionEndsWhenTheServerLeaves(t *testing.T) {
	url, asked, _, leave := leavingServer(t)
	s := startURL(t, url)
	whole, stream := make(chan Answer, 1), make(chan Answer, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go func() { whole <- s.Chat(ctx, []byte(question), 4, nil) }()
	go func() { stream <- s.Chat(ctx, []byte(question), 4, func(json.RawMessage) error { return nil }) }()
	<-asked
	<-asked
	leave()
	for what, c := range map[string]chan Answer{"whole": whole, "stream": stream} {
		a := <-c
		if a.Status != 503 || !strings.Contains(string(a.Body), "model m is not available right now") {
			t.Errorf("%s: %d %s", what, a.Status, a.Body)
		}
		if what == "stream" && (a.Usage == nil || a.Usage.Completion != 1) {
			t.Errorf("the streamed token is not counted: %+v", a.Usage)
		}
	}

	l, err := net.Listen("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Skip("the port was taken meanwhile: ", err)
	}
	back := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })}
	go func() { _ = back.Serve(l) }()
	defer back.Close()
	waitState(t, s, StateLoaded)
	if a := s.Chat(ctx, []byte(question), 4, nil); a.Status != 200 {
		t.Errorf("after it came back: %d %s", a.Status, a.Body)
	}
}

// A server that is too busy for its health checks keeps its question.
func TestQuestionStaysWithABusyServer(t *testing.T) {
	before := healthWait
	healthWait = 20 * time.Millisecond
	t.Cleanup(func() { healthWait = before }) // after the server of this test has stopped
	url, asked, slow, _ := leavingServer(t)
	s := startURL(t, url)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan Answer, 1)
	go func() { got <- s.Chat(ctx, []byte(question), 4, nil) }()
	<-asked
	slow.Store(true)
	waitState(t, s, StateError)
	select {
	case a := <-got:
		t.Errorf("ended by slow health checks: %d %s", a.Status, a.Body)
	case <-time.After(500 * time.Millisecond): // about seven more checks
	}
}
