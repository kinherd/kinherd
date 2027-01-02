// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/store"
)

const countChat, countEmbed = "/openai/v1/chat/completions", "/openai/v1/embeddings"

// The ways to ask a provider for work: streamed, in one piece, with a value of stream that only some providers read, and
// embeddings. Each is 4000 characters, 1000 tokens, and one for the framing of a chat message.
var countAsks = []struct {
	name, path, body string
	prompt           int64
}{
	{"stream", countChat, `"stream":true,"messages":[{"role":"user","content":"PROMPT"}]`, 1001},
	{"one piece", countChat, `"messages":[{"role":"user","content":"PROMPT"}]`, 1001},
	{`stream "true"`, countChat, `"stream":"true","messages":[{"role":"user","content":"PROMPT"}]`, 1001},
	{"stream 1", countChat, `"stream":1,"messages":[{"role":"user","content":"PROMPT"}]`, 1001},
	{"embeddings", countEmbed, `"input":["PROMPT"]`, 1000},
	{"embeddings of tokens", countEmbed, `"input":[[` + strings.Repeat("11,", 499) + `11],[` + strings.Repeat("11,", 499) + `11]]`, 1000},
}

func countBody(ask string) string {
	return `{"model":"gpt-4o-mini",` + strings.Replace(ask, "PROMPT", strings.Repeat("p", 4000), 1) + `}`
}

// Whoever leaves before the provider's answer has used what they asked for, however they asked: in the key's tokens per
// minute and in its day, also after a restart.
func TestProviderCallerLeavesBeforeTheAnswer(t *testing.T) {
	for _, where := range []string{"before the headers", "before the headers over HTTP/2", "inside the answer"} {
		asked := make(chan struct{}, 1)
		up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if h2 := strings.HasSuffix(where, "HTTP/2"); h2 != (r.ProtoMajor == 2) {
				t.Errorf("%s: asked over %s", where, r.Proto)
			}
			if where == "inside the answer" {
				_, _ = io.WriteString(w, `{"object":`)
				_ = http.NewResponseController(w).Flush()
			}
			asked <- struct{}{}
			<-r.Context().Done()
		}))
		if up.EnableHTTP2 = strings.HasSuffix(where, "HTTP/2"); up.EnableHTTP2 {
			up.StartTLS()
		} else {
			up.Start()
		}
		defer up.Close()
		for _, c := range countAsks {
			t.Run(where+", "+c.name, func(t *testing.T) {
				e := providerEnv(t, up.URL, false)
				e.srv.upstream["up"].Transport = up.Client().Transport // knows the certificate
				_, key := e.adminKeyFor(store.HomeOwner, `{"name":"gone","tpmLimit":1000,"dailyQuota":5}`)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				go func() {
					<-asked
					time.Sleep(20 * time.Millisecond) // the headers arrive first
					cancel()
				}()
				req, _ := http.NewRequestWithContext(ctx, "POST", e.ts.URL+c.path, strings.NewReader(countBody(c.body)))
				req.Header.Set("Authorization", "Bearer "+key)
				if res, err := http.DefaultClient.Do(req); err == nil {
					t.Fatalf("the hub answered %d", res.StatusCode)
				}
				if st := e.auditStatus("gpt-4o-mini"); st != 499 {
					t.Errorf("audit status %d, want 499", st)
				}
				if n := e.srv.Auth().TokensLastMinute("gone"); n != c.prompt {
					t.Errorf("%d tokens counted, want %d", n, c.prompt)
				}
				if r := e.do("GET", "/v1/models", key, nil); r.status != 429 || errCode(t, r) != "token_rate_limited" {
					t.Errorf("the next request: %d %s", r.status, r.body)
				}
				e.st.Flush()
				if n, err := e.st.RequestsOnDay("gone", store.Day(time.Now())); n != 1 || err != nil {
					t.Errorf("%d requests today, want the one the provider had (%v)", n, err)
				}
			})
		}
	}
}

// An answer in one piece counts what the provider reports, else the hub's estimate of the prompt and of the answer's text.
// One that breaks off, unlike a stream, counts the prompt alone, and so does one that is not JSON. What the provider
// refused, and what it never had, counts nothing.
func TestProviderAnswerWithoutUsageCounts(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":7,"completion_tokens":3}`
	answer := func(more string) string {
		return `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"` + strings.Repeat("x", 400) + `"}}]` + more + `}`
	}
	const estimate = -1
	for _, c := range []struct {
		name, answer string
		status       int
		text, want   int64 // tokens of the answer's text in a chat; want: a fixed count, or the estimate
	}{
		{"with usage", answer("," + usage), 200, 0, 10},
		{"no usage", answer(""), 200, 100, estimate},
		{"null", answer(`,"usage":null`), 200, 100, estimate},
		{"0/0", answer(`,"usage":{"prompt_tokens":0,"completion_tokens":0}`), 200, 100, estimate},
		{"usage that cannot be", answer(`,"usage":{"prompt_tokens":-7,"completion_tokens":3}`), 200, 100, estimate},
		{"not JSON", "hello", 200, 0, estimate},
		{"breaks off", "cut", 200, 0, estimate},
		{"late", "late", 200, 0, estimate},
		{"refused", `{"error":{"message":"no"}}`, 400, 0, 0},
		{"refused, breaks off", "cut", 500, 0, 0},
	} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(c.status)
			answer := c.answer
			if strings.HasSuffix(r.URL.Path, "/embeddings") { // has no text
				answer = strings.Replace(answer, "choices", "data", 1)
			}
			_, _ = io.WriteString(w, answer)
			_ = http.NewResponseController(w).Flush()
			switch c.answer {
			case "cut":
				panic(http.ErrAbortHandler)
			case "late":
				<-r.Context().Done()
			}
		}))
		defer up.Close()
		for _, ask := range countAsks {
			t.Run(c.name+", "+ask.name, func(t *testing.T) {
				e := newEnv(t, func(cf *config.Config) {
					cf.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: up.URL + "/v1", TimeoutSec: 1}}
					cf.OpenAI.Models = map[string]config.Alias{"gpt-4o-mini": {Provider: "up", Model: "gpt"}}
				})
				_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","tpmLimit":100000}`)
				r := e.do("POST", ask.path, key, []byte(countBody(ask.body)))
				if (r.status == 200) != (c.status == 200 && c.answer != "cut" && c.answer != "late") {
					t.Errorf("%d %s", r.status, r.body)
				}
				want := c.want
				if want == estimate {
					want = ask.prompt
					if ask.path == countChat {
						want += c.text
					}
				}
				if n := e.srv.Auth().TokensLastMinute("app"); n != want {
					t.Errorf("%d tokens counted, want %d", n, want)
				}
				m := string(e.do("GET", "/metrics", adminKey, nil).body)
				if est := strings.Contains(m, `aigateway_tokens_estimated_total{node="provider:up",kind="input"}`); est != (c.want == estimate) {
					t.Errorf("marked as an estimate: %v", est)
				}
			})
		}
	}
}

// A provider that cannot be reached never had the work, whether the time for it runs out or the caller leaves.
func TestProviderNotReachedCountsNothing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // takes connections and never answers the TLS handshake
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	e := newEnv(t, func(cf *config.Config) {
		cf.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: "https://" + ln.Addr().String(), TimeoutSec: 1}}
		cf.OpenAI.Models = map[string]config.Alias{"gpt-4o-mini": {Provider: "up", Model: "gpt"}}
	})
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","tpmLimit":1000}`)
	for _, c := range countAsks {
		if r := e.do("POST", c.path, key, []byte(countBody(c.body))); r.status != 504 {
			t.Errorf("%s: %d %s", c.name, r.status, r.body)
		}
		if n := e.srv.Auth().TokensLastMinute("app"); n != 0 {
			t.Fatalf("%s: %d tokens counted for a provider that never had the request", c.name, n)
		}
	}
}

// The usage chunk of a stream reaches a client that asked for it, also one whose value of stream the hub does not read.
func TestProviderUsageChunkOnlyWhenAsked(t *testing.T) {
	up := streamProvider(t, []string{aiChunk + "\n\n", `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}` + "\n\n", "data: [DONE]\n\n"}, 0, "close")
	e := providerEnv(t, up, false)
	key := e.key("app", "client", nil, 0)
	for _, stream := range []string{"true", `"true"`, "1"} {
		for asks, want := range map[string]bool{"": false, `,"stream_options":{"include_usage":true}`: true} {
			r := e.do("POST", countChat, key, []byte(`{"model":"gpt-4o-mini","stream":`+stream+asks+`,"messages":[{"role":"user","content":"x"}]}`))
			if got := strings.Contains(string(r.body), `"usage"`); r.status != 200 || got != want {
				t.Errorf("stream %s%s: %d, usage chunk %v, want %v", stream, asks, r.status, got, want)
			}
		}
	}
}

// A client that stops reading a provider's stream is one that left: 499 in the audit log, and what it was sent counts.
func TestProviderStreamClientStopsReading(t *testing.T) {
	old := sseWriteTimeout
	sseWriteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { sseWriteTimeout = old })
	chunk := `data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("x", 1<<20) + `"}}]}` + "\n\n"
	parts := make([]string, 40) // more than the buffers of the connection hold
	for i := range parts {
		parts[i] = chunk
	}
	e := providerEnv(t, streamProvider(t, parts, 0, "close"), false)
	_, key := e.adminKeyFor(store.HomeOwner, `{"name":"app","tpmLimit":1000}`)
	req, _ := http.NewRequest("POST", e.ts.URL+countChat, strings.NewReader(`{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"x"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if st := e.auditStatus("gpt-4o-mini"); st != 499 {
		t.Errorf("audit status %d, want 499", st)
	}
	if n := e.srv.Auth().TokensLastMinute("app"); n < 1<<18 && n != int64(e.cfg.Tokens.MaxPerRequest) {
		t.Errorf("%d tokens counted for megabytes of text", n)
	}
}
