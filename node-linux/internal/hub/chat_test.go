// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

// chatBackend adds a chat model "llm" that streams two chunks, or blocks until canceled for "slow".
type chatBackend struct {
	fakeBackend
	canceled chan struct{}
}

func (b *chatBackend) IsChat(model string) bool { return model == "llm" || model == "slow" }

func (b *chatBackend) Chat(ctx context.Context, model string, body []byte, emit func(json.RawMessage) error) ChatAnswer {
	if model == "slow" {
		<-ctx.Done()
		close(b.canceled)
		return ChatAnswer{Status: 499, Body: ErrorBody("canceled", "stopped")}
	}
	if emit != nil {
		for _, w := range []string{"he", "llo"} {
			if emit(json.RawMessage(`{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"`+w+`"}}]}`)) != nil {
				return ChatAnswer{Status: 499, Body: ErrorBody("canceled", "stopped")}
			}
		}
	}
	return ChatAnswer{Status: 200, Body: json.RawMessage(`{"object":"chat.completion","choices":[]}`), Usage: &Usage{InputTokens: 3, OutputTokens: 2}}
}

func TestLinkChatStreamAndCancel(t *testing.T) {
	h := newHub(t)
	be := &chatBackend{canceled: make(chan struct{})}
	l := &Link{URL: h.url(), Token: "t", Name: "box", AppVersion: "test", Backend: be, MaxInFlight: 4}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	c := <-h.conns
	hello := readJSON(t, c)
	if f, _ := hello["features"].([]any); len(f) != 3 || f[0] != FeatureChatStream || f[1] != FeatureCancel || f[2] != FeatureRevocations {
		t.Fatalf("features %v", hello["features"])
	}
	write(t, c, map[string]any{"type": "welcome", "hub": "h", "heartbeatSec": 30})
	body := base64.StdEncoding.EncodeToString([]byte(`{"messages":[{"role":"user","content":"hi"}]}`))

	// streamed: chunks in order, then the result with usage
	write(t, c, map[string]any{"type": "run", "id": "s1", "model": "llm", "contentType": "application/json", "bodyB64": body, "stream": true})
	for _, want := range []string{"he", "llo"} {
		ch := readJSON(t, c)
		if ch["type"] != "chunk" || ch["id"] != "s1" || ch["data"].(map[string]any)["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["content"] != want {
			t.Fatalf("chunk %v", ch)
		}
	}
	res := readJSON(t, c)
	if res["type"] != "result" || res["status"].(float64) != 200 || res["usage"].(map[string]any)["input_tokens"].(float64) != 3 {
		t.Fatalf("result %v", res)
	}
	// not streamed: just the result
	write(t, c, map[string]any{"type": "run", "id": "s2", "model": "llm", "contentType": "application/json", "bodyB64": body})
	if res := readJSON(t, c); res["type"] != "result" || res["id"] != "s2" {
		t.Fatalf("plain run %v", res)
	}
	// cancel stops the job
	write(t, c, map[string]any{"type": "run", "id": "s3", "model": "slow", "contentType": "application/json", "bodyB64": body, "stream": true})
	time.Sleep(50 * time.Millisecond)
	write(t, c, map[string]any{"type": "cancel", "id": "s3"})
	select {
	case <-be.canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel frame did not stop the job")
	}
	// the cancelled job still answers (so the hub learns its tokens), and the link keeps working
	if res := readJSON(t, c); res["id"] != "s3" || res["status"].(float64) != 499 {
		t.Fatalf("cancelled result: %v", res)
	}
	write(t, c, map[string]any{"type": "run", "id": "s4", "model": "m1", "bodyB64": "aGk="})
	if res := readJSON(t, c); res["id"] != "s4" {
		t.Fatalf("after cancel: %v", res)
	}
}
