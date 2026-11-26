// SPDX-License-Identifier: Apache-2.0

package gates

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI answers like an OpenAI-compatible server with a well-behaved model; broken names the gate it gets
// wrong. Prompt tokens are the number of words of the messages.
type fakeAPI struct {
	broken  string
	noUsage bool // streams without usage (the speed gate counts chunks)
	maxCtx  int  // truncates prompts to this many tokens (0: no limit)
}

var (
	wordRe   = regexp.MustCompile(`nothing else: (\w+)`)
	trainRe  = regexp.MustCompile(`has (\d+) cars\. Each car has (\d+) seats\. (\d+) seats`)
	secretRe = regexp.MustCompile(`The secret code is ([A-Z0-9-]+)\.`)
)

func (f *fakeAPI) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			http.Error(w, `{"error":"unauthorized"}`, 401)
			return
		}
		id := "qwen2.5-1.5b-instruct"
		if f.broken == Load {
			id = "other"
		}
		fmt.Fprintf(w, `{"object":"list","data":[{"id":%q,"object":"model"}]}`, id)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string           `json:"model"`
			Stream   bool             `json:"stream"`
			Tools    []map[string]any `json:"tools"`
			Messages []msg            `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("bad request: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			http.Error(w, `{"error":"unauthorized"}`, 401)
			return
		}
		if req.Stream {
			f.stream(w)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		prompt := 0
		for _, m := range req.Messages {
			prompt += len(strings.Fields(m.text()))
		}
		text := last.text()
		if f.maxCtx > 0 && prompt > f.maxCtx {
			prompt = f.maxCtx
			text = strings.Join(strings.Fields(text)[:f.maxCtx/2], " ") // the start survives, the rest is cut
		}
		out := map[string]any{"role": "assistant", "content": "I am not sure."}
		finish := "stop"
		switch {
		case last.Role == "tool":
			out["content"] = "The code is " + last.text() + "."
			if f.broken == Tool {
				out["content"] = "The code is ABCD-EFGH."
			}
		case len(req.Tools) > 0:
			if f.broken == Tool {
				out["content"] = "I cannot call tools."
				break
			}
			out["content"] = nil
			out["tool_calls"] = []map[string]any{{"id": "call_1", "type": "function",
				"function": map[string]any{"name": "get_code", "arguments": "{}"}}}
			finish = "tool_calls"
		case wordRe.MatchString(text):
			out["content"] = wordRe.FindStringSubmatch(text)[1]
			if f.broken == Chat {
				finish = "length"
			}
		case trainRe.MatchString(text):
			m := trainRe.FindStringSubmatch(text)
			a, _ := strconv.Atoi(m[1])
			b, _ := strconv.Atoi(m[2])
			c, _ := strconv.Atoi(m[3])
			n := a*b - c
			if f.broken == Reasoning {
				n++
			}
			out["reasoning_content"] = "cars times seats minus taken"
			out["content"] = fmt.Sprintf("%d x %d = %d, minus %d.\nAnswer: %d", a, b, a*b, c, n)
		case secretRe.MatchString(text):
			out["content"] = secretRe.FindStringSubmatch(text)[1]
			if f.broken == Needle {
				out["content"] = "ZZZZ-ZZZZ"
			}
		}
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"index": 0, "message": out, "finish_reason": finish}},
			"usage":   map[string]int{"prompt_tokens": prompt, "completion_tokens": 5},
		})
	})
	return mux
}

func (f *fakeAPI) stream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	n := 40
	if f.broken == Speed {
		n = 8 // too few tokens
	}
	for i := 0; i < n; i++ {
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"word%d, \"}}]}\n\n", i)
		w.(http.Flusher).Flush()
	}
	fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n")
	if !f.noUsage {
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":%d}}\n\n", n)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// stepClock advances 10 ms on every reading, so the speed gate sees one token per reading: 100 tok/s.
type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(10 * time.Millisecond)
	return c.t
}

func run(t *testing.T, f *fakeAPI, o Options) *Record {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	o.BaseURL, o.APIKey, o.Model = srv.URL+"/v1/", "sk-test", "qwen2.5-1.5b-instruct"
	if o.ContextSize == 0 {
		o.ContextSize = 2048
	}
	o.Now = (&stepClock{t: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}).Now
	return Run(context.Background(), o)
}

func TestAllGatesPass(t *testing.T) {
	rec := run(t, &fakeAPI{}, Options{MinTPS: 20})
	if !rec.OK() || len(rec.Failed) != 0 || !slices.Equal(rec.Passed, Names) {
		t.Fatalf("result %s, failed %v: %+v", rec.Result, rec.Failed, rec.Gates)
	}
	if rec.Type != "recipeProof" || rec.Schema != 1 || rec.At != "2026-11-24T12:00:00Z" || rec.ContextSize != 2048 || rec.MinTPS != 20 {
		t.Fatalf("record header %+v", rec)
	}
	if rec.TPS < 90 || rec.TPS > 110 {
		t.Fatalf("tps %v, want about 100", rec.TPS)
	}
	if rec.PrefillTPS <= 0 {
		t.Fatalf("prefill tps %v", rec.PrefillTPS)
	}
	needle := rec.Gates[4].Detail
	m := regexp.MustCompile(`prompt (\d+) tokens`).FindStringSubmatch(needle)
	if m == nil {
		t.Fatalf("needle detail %q", needle)
	}
	if pt, _ := strconv.Atoi(m[1]); pt < 1638 || pt > 2048 { // 80 % .. 100 % of 2048
		t.Fatalf("needle prompt %d tokens, want about 85 %% of 2048", pt)
	}
	if !strings.Contains(rec.Gates[2].Detail, "reasoned") {
		t.Fatalf("reasoning detail %q", rec.Gates[2].Detail)
	}
	b, _ := json.Marshal(rec)
	for _, k := range []string{`"type":"recipeProof"`, `"gates":[`, `"passed":[`, `"failed":[]`, `"tps":`, `"prefillTps":`, `"result":"pass"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("JSON lacks %s: %s", k, b)
		}
	}
}

func TestEachGateFails(t *testing.T) {
	for _, gate := range Names {
		t.Run(gate, func(t *testing.T) {
			rec := run(t, &fakeAPI{broken: gate}, Options{MinTPS: 20})
			if rec.OK() || !slices.Contains(rec.Failed, gate) {
				t.Fatalf("%s should fail: %+v", gate, rec.Gates)
			}
			for _, g := range rec.Gates {
				switch {
				case g.Gate == gate:
					if g.Pass || g.Skipped || g.Detail == "" {
						t.Errorf("%s: %+v", gate, g)
					}
				case gate == Load:
					if !g.Skipped || g.Pass {
						t.Errorf("after a failed load %s must be skipped: %+v", g.Gate, g)
					}
				case !g.Pass:
					t.Errorf("%s failed too: %+v", g.Gate, g)
				}
			}
		})
	}
}

func TestSpeedFloor(t *testing.T) {
	rec := run(t, &fakeAPI{}, Options{MinTPS: 500})
	if rec.OK() || !slices.Equal(rec.Failed, []string{Speed}) || !strings.Contains(rec.Gates[5].Detail, "floor 500.0") {
		t.Fatalf("%+v", rec.Gates[5])
	}
}

func TestSpeedCountsChunksWithoutUsage(t *testing.T) {
	rec := run(t, &fakeAPI{noUsage: true}, Options{MinTPS: 20})
	if !rec.OK() || !strings.Contains(rec.Gates[5].Detail, "(chunks)") {
		t.Fatalf("%+v", rec.Gates[5])
	}
}

func TestNeedleTruncatedContextFails(t *testing.T) {
	// a server whose real context is smaller than claimed cuts the prompt: the needle gate must notice
	rec := run(t, &fakeAPI{maxCtx: 1024}, Options{MinTPS: 20, ContextSize: 4096})
	if !slices.Equal(rec.Failed, []string{Needle}) {
		t.Fatalf("failed %v: %+v", rec.Failed, rec.Gates[4])
	}
}

func TestUnauthorized(t *testing.T) {
	srv := httptest.NewServer((&fakeAPI{}).handler(t))
	defer srv.Close()
	rec := Run(context.Background(), Options{BaseURL: srv.URL + "/v1", Model: "qwen2.5-1.5b-instruct"})
	if rec.OK() || !strings.Contains(rec.Gates[0].Detail, "HTTP 401") || !rec.Gates[1].Skipped {
		t.Fatalf("%+v", rec.Gates)
	}
}

func TestLaunchSHA256(t *testing.T) {
	a := LaunchSHA256([]string{"llama-server", "--model", "m.gguf", "--port", "0"})
	if len(a) != 64 || a != LaunchSHA256([]string{"llama-server", "--model", "m.gguf", "--port", "0"}) {
		t.Fatal(a)
	}
	if a == LaunchSHA256([]string{"llama-server", "--model", "m.gguf", "--port", "1"}) {
		t.Fatal("different launches, same hash")
	}
	// the hash is over the compact JSON array, without HTML escaping
	if got := LaunchSHA256([]string{"a<b"}); got != "8c144a7602db11518476ebee4a99fe584abc50a50e0338474e00e191886f5ed2" { // sha256 of ["a<b"]
		t.Fatal(got)
	}
	if h, err := FileSHA256(strings.NewReader("")); err != nil || h != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatal(h, err)
	}
}

// The proof record says whether the node checked the engine's sandbox and what was missing.
func TestRecordSandboxFields(t *testing.T) {
	b, err := json.Marshal(Record{Sandbox: "systemd", SandboxChecked: true, SandboxMissing: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"sandbox":"systemd"`, `"sandboxChecked":true`, `"sandboxMissing":["x"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s lacks %s", b, want)
		}
	}
}
