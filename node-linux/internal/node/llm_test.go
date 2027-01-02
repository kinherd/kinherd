// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
)

// A chat model behind an OpenAI-compatible server on localhost follows the guest policy: offered and served only
// while the node serves, and stopped (inactive) while it is paused.
func TestChatModelFollowsGuestPolicy(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = io.WriteString(w, `{"status":"ok"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`)
	}))
	defer up.Close()
	s := config.Defaults()
	s.LLM = []llm.Config{{ID: "llm", URL: up.URL}, {ID: "Bad Id", Model: "x"}}
	n, err := New(config.Paths{Config: t.TempDir(), Data: t.TempDir(), State: t.TempDir()}, s, &config.Credentials{Token: "sk-x"},
		slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(n.llms) != 1 {
		t.Fatalf("llms %d (the bad id must be dropped)", len(n.llms))
	}
	var _ hub.ChatBackend = n
	n.llms[0].LoadPoll = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.llms[0].Run(ctx)

	n.SetDecision(guest.Decision{Serving: true})
	for i := 0; i < 300 && !n.llms[0].Ready(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	ms := n.Models(true)
	if len(ms) != 1 || ms[0].ID != "llm" || ms[0].Task != "chat" || ms[0].State != "loaded" || !ms[0].Local || !n.IsChat("llm") || n.IsChat("other") {
		b, _ := json.Marshal(ms)
		t.Fatalf("models %s", b)
	}
	a := n.Chat(ctx, "llm", []byte(`{"messages":[{"role":"user","content":"x"}]}`), nil)
	if a.Status != 200 || a.Usage == nil || a.Usage.InputTokens != 5 || a.Usage.OutputTokens != 1 {
		t.Fatalf("chat %d %s %+v", a.Status, a.Body, a.Usage)
	}
	if st := n.Status(); len(st.LLM) != 1 || st.LLM[0].State != llm.StateLoaded {
		t.Fatalf("status %+v", st.LLM)
	}

	n.SetDecision(guest.Decision{Serving: false, Reason: "user active"})
	if a := n.Chat(ctx, "llm", []byte(`{"messages":[{"role":"user","content":"x"}]}`), nil); a.Status != 503 || !strings.Contains(string(a.Body), "user active") {
		t.Fatalf("paused chat %d %s", a.Status, a.Body)
	}
	for i := 0; i < 300 && n.llms[0].Status().State != llm.StateUnloaded; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if len(n.Models(true)) != 0 {
		t.Fatal("paused node offers its chat model")
	}
	if st := n.llms[0].Status(); st.Active || st.State != llm.StateUnloaded {
		t.Fatalf("paused llm %+v", st)
	}
	if a := n.Chat(ctx, "nope", []byte(`{}`), nil); a.Status != 404 {
		t.Fatalf("unknown model %d", a.Status)
	}
}

// The node's chat models tell the hub they are local (no manifest digest): it offers them to their owner only;
// the node hands the chat model the job's owner (hub.OtherOwner) for its own refusal.
func TestChatModelsOwnerOnlyToHub(t *testing.T) {
	s := config.Defaults()
	s.LLM = []llm.Config{{ID: "m", Model: "/nonexistent.gguf"}}
	n, err := New(config.Paths{Config: t.TempDir(), Data: t.TempDir(), State: t.TempDir()}, s, &config.Credentials{Token: "sk-x"},
		slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.llms[0].OtherOwner == nil {
		t.Fatal("the chat model cannot tell other owners' jobs")
	}
	own := false
	if other, known := n.llms[0].OtherOwner(hub.WithOtherOwner(context.Background(), &own)); other || !known {
		t.Fatal("own job not recognised")
	}
}
