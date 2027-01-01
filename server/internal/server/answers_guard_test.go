// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"strings"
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

// A model that only another account's device has gets exactly the answer of a model that does not exist.
func TestForeignModelLooksMissing(t *testing.T) {
	e := newEnv(t, nil)
	e.chatNode(e.owner("bob"), "bobs-pc", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("bob-llm")}})
	key := e.key("home", "client", nil, 0)
	for path, body := range map[string]string{
		"/v1/models/MODEL/run":         "x",
		"/v1/route":                    `{"model":"MODEL"}`,
		"/openai/v1/embeddings":        `{"model":"MODEL","input":"x"}`,
		"/openai/v1/chat/completions":  `{"model":"MODEL","messages":[{"role":"user","content":"x"}]}`,
		"/openai/v1/responses":         `{"model":"MODEL","input":"x"}`,
		"/anthropic/v1/messages":       `{"model":"MODEL","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`,
		"/v1/sealing/keys?model=MODEL": "",
		"/anthropic/v1/models/MODEL":   "",
		"/openai/v1/models/MODEL":      "",
		"/v1/models/MODEL":             "",
	} {
		answer := func(model string) string {
			method, b := "POST", []byte(strings.ReplaceAll(body, "MODEL", model))
			if body == "" {
				method, b = "GET", nil
			}
			r := e.do(method, strings.ReplaceAll(path, "MODEL", model), key, b)
			if r.status != 404 {
				t.Errorf("%s with %s: %d", path, model, r.status)
			}
			return strings.ReplaceAll(string(r.body), model, "MODEL")
		}
		if foreign, missing := answer("bob-llm"), answer("nothing"); foreign != missing {
			t.Errorf("%s tells them apart:\n foreign %s\n missing %s", path, foreign, missing)
		}
	}
}

// The hint to use a text model names only one this key may use.
func TestEmbeddingsHintNamesOwnModels(t *testing.T) {
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{})
	e.chatNode(e.owner("bob"), "bobs-pc", fakenode.Options{Models: textModel()})
	r := e.do("POST", "/openai/v1/embeddings", e.key("home", "client", nil, 0), []byte(`{"model":"stub-embed","input":"text"}`))
	if r.status != 400 || strings.Contains(string(r.body), "stub-text") || !strings.Contains(string(r.body), "no node offers a text-embedding model") {
		t.Fatalf("%d %s", r.status, r.body)
	}
}
