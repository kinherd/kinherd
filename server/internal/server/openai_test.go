// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
)

func TestOpenAIModelsAndEmbeddings(t *testing.T) {
	e := newEnv(t, nil)
	e.node("tv", fakenode.Options{})
	key := e.key("sdk", "client", nil, 0)
	img := jpegBytes(t)
	dataURL := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img)

	l := e.do("GET", "/openai/v1/models", key, nil).json(t)
	data := l["data"].([]any)
	if l["object"] != "list" || len(data) != 1 || data[0].(map[string]any)["object"] != "model" || data[0].(map[string]any)["id"] != "stub-embed" {
		t.Fatalf("models %v", l)
	}
	if r := e.do("GET", "/openai/v1/models/stub-embed", key, nil); r.status != 200 {
		t.Fatalf("one model %d", r.status)
	}

	body, _ := json.Marshal(map[string]any{"model": "stub-embed", "input": []any{
		map[string]any{"type": "image_url", "image_url": map[string]string{"url": dataURL}},
		dataURL,
		map[string]any{"type": "image_url", "image_url": dataURL},
	}})
	r := e.do("POST", "/openai/v1/embeddings", key, body)
	if r.status != 200 {
		t.Fatalf("embeddings: %d %s", r.status, r.body)
	}
	var out struct {
		Object string `json:"object"`
		Model  string `json:"model"`
		Data   []struct {
			Object    string    `json:"object"`
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
		Usage map[string]int `json:"usage"`
	}
	_ = json.Unmarshal(r.body, &out)
	want := fakenode.Embedding(img, 8)
	if out.Object != "list" || out.Model != "stub-embed" || len(out.Data) != 3 || out.Usage == nil {
		t.Fatalf("shape %s", r.body)
	}
	for i, d := range out.Data {
		if d.Index != i || d.Object != "embedding" || len(d.Embedding) != 8 || d.Embedding[0] != want[0] {
			t.Fatalf("item %d %+v", i, d)
		}
	}
	// base64 = little-endian float32, what the OpenAI SDKs request by default
	body, _ = json.Marshal(map[string]any{"model": "stub-embed", "input": dataURL, "encoding_format": "base64"})
	var b64 struct {
		Data []struct {
			Embedding string `json:"embedding"`
		} `json:"data"`
	}
	_ = json.Unmarshal(e.do("POST", "/openai/v1/embeddings", key, body).body, &b64)
	raw, _ := base64.StdEncoding.DecodeString(b64.Data[0].Embedding)
	if len(raw) != 32 || math.Abs(float64(math.Float32frombits(binary.LittleEndian.Uint32(raw)))-want[0]) > 1e-6 {
		t.Fatalf("base64 embedding %v", raw)
	}

	cases := []struct {
		name string
		body string
		code int
		want string
	}{
		{"text to an image model", `{"model":"stub-embed","input":"a photo of a cat"}`, 400, "no node offers a text-embedding model"},
		{"remote URL", `{"model":"stub-embed","input":[{"type":"image_url","image_url":{"url":"https://example.com/a.jpg"}}]}`, 400, "not fetched"},
		{"token array", `{"model":"stub-embed","input":[[1,2,3]]}`, 400, "token arrays"},
		{"not an image", `{"model":"stub-embed","input":"data:image/png;base64,aGVsbG8="}`, 400, "does not contain"},
		{"unknown model", `{"model":"text-embedding-3-small","input":"x"}`, 404, "does not exist"},
		{"missing model", `{"input":"x"}`, 400, "model: required"},
		{"dimensions", `{"model":"stub-embed","input":"` + dataURL + `","dimensions":4}`, 400, "cannot be shortened"},
	}
	for _, c := range cases {
		r := e.do("POST", "/openai/v1/embeddings", key, []byte(c.body))
		var er struct {
			Error struct{ Code, Message, Type string } `json:"error"`
		}
		_ = json.Unmarshal(r.body, &er)
		if r.status != c.code || !strings.Contains(er.Error.Message, c.want) || er.Error.Type == "" || er.Error.Code == "" {
			t.Errorf("%s: %d %s", c.name, r.status, r.body)
		}
	}
	if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"x","messages":[]}`)); r.status != 404 || !strings.Contains(string(r.body), "not configured") {
		t.Fatalf("chat off: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/openai/v1/models", "", nil); r.status != 401 || !strings.Contains(string(r.body), `"type":"authentication_error"`) {
		t.Fatalf("openai 401: %d %s", r.status, r.body)
	}
}

func TestOpenAITextEmbeddingModel(t *testing.T) {
	e := newEnv(t, nil)
	e.node("mac", fakenode.Options{Models: textModel()})
	key := e.key("sdk", "client", nil, 0)
	r := e.do("POST", "/openai/v1/embeddings", key, []byte(`{"model":"stub-text","input":["hello","world"]}`))
	if r.status != 200 || len(r.json(t)["data"].([]any)) != 2 {
		t.Fatalf("text embeddings: %d %s", r.status, r.body)
	}
	img := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBytes(t))
	if r := e.do("POST", "/openai/v1/embeddings", key, []byte(`{"model":"stub-text","input":"`+img+`"}`)); r.status != 400 {
		t.Fatalf("image to a text model: %d", r.status)
	}
}

func TestChatCompletionsPassthrough(t *testing.T) {
	var gotAuth, gotModel string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		gotModel, _ = b["model"].(string)
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "bad path", 404)
			return
		}
		if b["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, chunk := range []string{`{"choices":[{"delta":{"content":"Hel"}}]}`, `{"choices":[{"delta":{"content":"lo"}}]}`} {
				_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
				w.(http.Flusher).Flush()
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Ratelimit-Remaining-Requests", "99")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hi"}}]}`)
	}))
	defer up.Close()
	e := newEnv(t, func(c *config.Config) {
		c.OpenAI.Providers = []config.Provider{{Name: "up", BaseURL: up.URL + "/v1", APIKey: "upstream-secret", TimeoutSec: 30}}
		c.OpenAI.Models = map[string]config.Alias{"small": {Provider: "up", Model: "gpt-real-name"}}
	})
	key := e.key("chat", "client", []string{"small", "up/*"}, 0)
	r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"small","messages":[{"role":"user","content":"hi"}]}`))
	if r.status != 200 || gotAuth != "Bearer upstream-secret" || gotModel != "gpt-real-name" || r.header.Get("X-Ratelimit-Remaining-Requests") != "99" {
		t.Fatalf("chat: %d %s auth=%q model=%q", r.status, r.body, gotAuth, gotModel)
	}
	r = e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"small","stream":true,"messages":[]}`))
	if r.status != 200 || !strings.HasPrefix(r.header.Get("Content-Type"), "text/event-stream") || !strings.Contains(string(r.body), "data: [DONE]") ||
		strings.Count(string(r.body), "data: ") != 3 {
		t.Fatalf("stream: %d %q", r.status, r.body)
	}
	if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"up/other","messages":[]}`)); r.status != 200 || gotModel != "other" {
		t.Fatalf("provider/model form: %d model=%s", r.status, gotModel)
	}
	if r := e.do("POST", "/openai/v1/chat/completions", key, []byte(`{"model":"big","messages":[]}`)); r.status != 404 {
		t.Fatalf("unknown alias: %d", r.status)
	}
	scoped := e.key("scoped", "client", []string{"stub-*"}, 0)
	if r := e.do("POST", "/openai/v1/chat/completions", scoped, []byte(`{"model":"small","messages":[]}`)); r.status != 404 {
		t.Fatalf("out-of-scope alias: %d", r.status)
	}
	models := e.do("GET", "/openai/v1/models", key, nil).json(t)["data"].([]any)
	if len(models) != 1 || models[0].(map[string]any)["owned_by"] != "up" {
		t.Fatalf("aliases not listed: %v", models)
	}
}

// A body of very many fields is refused, and says why.
func TestOpenAITooManyFields(t *testing.T) {
	e := providerEnv(t, "http://127.0.0.1:1", false)
	key := e.key("app", "client", nil, 0)
	var b strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&b, `,"f%d":1`, i)
	}
	for _, path := range []string{"embeddings", "chat/completions", "responses"} {
		r := e.do("POST", "/openai/v1/"+path, key, []byte(`{"model":"gpt-4o-mini","input":"x"`+b.String()+`}`))
		if r.status != 400 || errCode(t, r) != "bad_request" || !strings.Contains(string(r.body), "10000 fields") {
			t.Errorf("%s: %d %s", path, r.status, r.body)
		}
	}
}
