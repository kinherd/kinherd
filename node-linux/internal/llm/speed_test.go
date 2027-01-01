// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// The node logs the prompt and answer speed llama-server reports for a request, streamed or not, without the
// rates of very short parts and without any text of the conversation.
func TestChatSpeedLogged(t *testing.T) {
	var timings string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"stream":true`) {
			fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"secret answer"}}]%s}`, timings)
			return
		}
		fmt.Fprint(w, `data: {"id":"c","choices":[{"index":0,"delta":{"content":"secret answer"}}]}`+"\n\n")
		fmt.Fprintf(w, "data: {\"id\":\"c\",\"choices\":[],\"usage\":{\"prompt_tokens\":1}%s}\n\ndata: [DONE]\n\n", timings)
	}))
	defer up.Close()
	var mu sync.Mutex
	var out strings.Builder
	s := New(Config{ID: "m", URL: up.URL}, slog.New(slog.NewTextHandler(lockedWriter{&mu, &out}, nil)))
	s.OtherOwner = ownJobs
	s.LoadPoll, s.HealthEvery = 10*time.Millisecond, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.SetActive(true)
	go func() { defer close(done); s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitState(t, s, StateLoaded)
	const both = `promptTokens=64 cachedTokens=900 promptTokensPerSec=812.3 answerTokens=16 answerTokensPerSec=41.7`
	for _, x := range []struct{ name, timings, want string }{
		{"both", `,"timings":{"cache_n":900,"prompt_n":64,"prompt_per_second":812.345,"predicted_n":16,"predicted_per_second":41.66}`, both},
		{"short prompt", `,"timings":{"cache_n":900,"prompt_n":63,"prompt_per_second":1375.1,"predicted_n":200,"predicted_per_second":40}`, `answerTokens=200 answerTokensPerSec=40`},
		{"short answer", `,"timings":{"cache_n":0,"prompt_n":3500,"prompt_per_second":600,"predicted_n":15,"predicted_per_second":9999}`, `promptTokens=3500 cachedTokens=0 promptTokensPerSec=600`},
		{"both short", `,"timings":{"prompt_n":1,"prompt_per_second":1375.1,"predicted_n":2,"predicted_per_second":9999}`, ""},
		{"another server", "", ""},
		{"not an object", `,"timings":[1]`, ""},
	} {
		timings = x.timings
		for _, emit := range []func(json.RawMessage) error{nil, func(json.RawMessage) error { return nil }} {
			mu.Lock()
			out.Reset()
			mu.Unlock()
			if a := s.Chat(ctx, []byte(`{"messages":[{"role":"user","content":"secret question"}]}`), 1, emit); a.Status != 200 {
				t.Fatalf("%s: %d %s", x.name, a.Status, a.Body)
			}
			mu.Lock()
			got := out.String()
			mu.Unlock()
			_, line, _ := strings.Cut(strings.TrimSpace(got), `msg="chat answered" llm=m `)
			if line != x.want || strings.Contains(got, "secret") || x.want == "" && got != "" {
				t.Errorf("%s (stream %v): logged %q, want %q", x.name, emit != nil, got, x.want)
			}
		}
	}
}
