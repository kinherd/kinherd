// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"testing"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
)

// A busy node's Retry-After reaches the clients of every API, embeddings included.
func TestNodeRetryAfterReachesEveryAPI(t *testing.T) {
	e := newEnv(t, nil)
	e.node("mac", fakenode.Options{Models: append(textModel(), fakenode.ChatModel("llm")), Handle: func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
		return protocol.Result{Status: 429, Body: json.RawMessage(`{"error":{"code":"busy","message":"full"}}`)}, true
	}})
	key := e.key("sdk", "client", nil, 0)
	for path, body := range map[string]string{
		"/v1/models/stub-text/run":    "x",
		"/openai/v1/embeddings":       `{"model":"stub-text","input":"x"}`,
		"/openai/v1/chat/completions": `{"model":"llm","messages":[{"role":"user","content":"x"}]}`,
		"/anthropic/v1/messages":      `{"model":"llm","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`,
	} {
		if r := e.do("POST", path, key, []byte(body), "Content-Type", "text/plain"); r.status != 429 || r.header.Get("Retry-After") != "1" {
			t.Errorf("%s: %d, Retry-After %q: %s", path, r.status, r.header.Get("Retry-After"), r.body)
		}
	}
}
