// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// A not_local refusal carries X-Should-Retry: false on every route, so the OpenAI SDKs (which retry any 409 twice
// by default) raise it at once. Status, body and the other headers stay as they were; other answers do not get it.
func TestNotLocalTellsClientsNotToRetry(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: "http://127.0.0.1:1/v1", TimeoutSec: 1}}
		c.OpenAI.Models = map[string]config.Alias{"small": {Provider: "up", Model: "m"}}
	})
	e.node("tv", fakenode.Options{})
	e.chatNode(store.HomeOwner, "mac", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm")}, Features: streaming})
	local, plain := e.localKey("home", true), e.localKey("app", false)
	img := jpegBytes(t)
	embed := []byte(`{"model":"stub-embed","input":[{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,` + b64(img) + `"}}]}`)
	streamHi := strings.Replace(chatHi, `"model":"llm"`, `"model":"llm","stream":true`, 1)

	refusals := []struct {
		name, path string
		body       []byte
		hdr        []string
	}{
		{"native run", "/v1/models/stub-embed/run", img, viaCloudflare},
		{"openai chat", "/openai/v1/chat/completions", []byte(chatHi), viaCloudflare},
		{"openai chat stream", "/openai/v1/chat/completions", []byte(streamHi), viaCloudflare},
		{"openai embeddings", "/openai/v1/embeddings", embed, viaCloudflare},
		{"cloud provider alias", "/openai/v1/chat/completions", []byte(`{"model":"small","messages":[]}`), nil},
		{"anthropic messages", "/anthropic/v1/messages", []byte(msgHi), viaCloudflare},
		{"anthropic count_tokens", "/anthropic/v1/messages/count_tokens", []byte(msgHi), viaCloudflare},
		{"route", "/v1/route", []byte(`{"model":"stub-embed"}`), viaCloudflare},
	}
	for _, c := range refusals {
		r := e.do("POST", c.path, local, c.body, c.hdr...)
		if r.status != 409 || errCode(t, r) != "not_local" {
			t.Fatalf("%s: want 409 not_local, got %d %s", c.name, r.status, r.body)
		}
		if got := r.header.Values(apierr.HeaderShouldRetry); len(got) != 1 || got[0] != "false" {
			t.Errorf("%s: %s = %q, want exactly \"false\"", c.name, apierr.HeaderShouldRetry, got)
		}
		if r.header.Get(HeaderPathMissing) == "" {
			t.Errorf("%s: %s lost", c.name, HeaderPathMissing)
		}
	}

	// Other answers keep the SDKs' own retry rule.
	others := []struct {
		name string
		r    resp
		want int
	}{
		{"served", e.do("POST", "/openai/v1/chat/completions", local, []byte(chatHi)), 200},
		{"plain key via cloudflare", e.do("POST", "/openai/v1/chat/completions", plain, []byte(chatHi), viaCloudflare...), 200},
		{"bad key", e.do("POST", "/openai/v1/chat/completions", "sk-aigw-nope", []byte(chatHi)), 401},
		{"unknown model", e.do("POST", "/openai/v1/chat/completions", local, []byte(`{"model":"nope","messages":[]}`)), 404},
		{"bad body", e.do("POST", "/openai/v1/chat/completions", local, []byte(`{`)), 400},
	}
	for _, o := range others {
		if o.r.status != o.want || o.r.header.Get(apierr.HeaderShouldRetry) != "" {
			t.Errorf("%s: %d (want %d), %s = %q", o.name, o.r.status, o.want, apierr.HeaderShouldRetry, o.r.header.Get(apierr.HeaderShouldRetry))
		}
	}

	// The SDK tests (sdk/python/tests, sdk/js/test) serve sdk/testdata/not_local_refusal.json as the hub's
	// refusal: it must be exactly what the hub sends.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "sdk", "testdata", "not_local_refusal.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	r := e.do("POST", "/openai/v1/chat/completions", local, []byte(chatHi), viaCloudflare...)
	if r.status != fx.Status {
		t.Errorf("fixture status %d, hub %d", fx.Status, r.status)
	}
	for k, v := range fx.Headers {
		if got := r.header.Get(k); got != v {
			t.Errorf("fixture header %s = %q, hub sends %q", k, v, got)
		}
	}
	var want bytes.Buffer
	if err := json.Compact(&want, fx.Body); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want.Bytes(), r.body) {
		t.Errorf("fixture body differs from the hub's:\n fixture %s\n hub     %s", want.Bytes(), r.body)
	}
}
