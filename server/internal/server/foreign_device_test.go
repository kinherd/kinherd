// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// honestModels are a model of each task; falseModels are the same ids with other tasks and another version.
func honestModels() []protocol.Model {
	return []protocol.Model{
		{ID: "pictures", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"},
		fakenode.ChatModel("talk"),
		{ID: "words", Version: "1", Task: "text-embedding", Backend: "stub-cpu", State: "loaded"},
	}
}

func falseModels() []protocol.Model {
	return []protocol.Model{
		{ID: "pictures", Version: "9", Task: "text-embedding", State: "loaded"},
		{ID: "talk", Version: "9", Task: "image-embedding", State: "loaded"},
		{ID: "words", Version: "9", Task: protocol.TaskChat, State: "loaded"},
	}
}

// What a private device of another account says about a model changes no answer to anybody else.
func TestForeignDeviceDescribesNothing(t *testing.T) {
	e := newEnv(t, nil)
	bob := e.owner("bob")
	keys := map[string]string{"client": e.key("app", "client", []string{"*"}, 0), "admin": adminKey}
	e.sealedNode(store.HomeOwner, "home.pc", fakenode.Options{Models: honestModels(), Features: streaming})

	whole := func(r resp) string { return fmt.Sprint(r.status, " ", string(r.body)) }
	status := func(r resp) string { return fmt.Sprint(r.status) }
	field := func(name string) func(resp) string {
		return func(r resp) string { return fmt.Sprint(r.status, " ", r.json(t)[name]) }
	}
	tasks := func(r resp) string {
		var l struct{ Models []struct{ ID, Task string } }
		_ = json.Unmarshal(r.body, &l)
		return fmt.Sprint(r.status, " ", l.Models)
	}
	text := []byte("some words")
	requests := []struct {
		method, path string
		body         []byte
		see          func(resp) string
		want         string // "" = only the same as before
	}{
		{"GET", "/v1/models", nil, tasks, "200 [{pictures image-embedding} {talk chat} {words text-embedding}]"},
		{"GET", "/openai/v1/models", nil, whole, ""},
		{"GET", "/openai/v1/models/talk", nil, whole, ""},
		{"GET", "/anthropic/v1/models", nil, whole, ""},
		{"GET", "/anthropic/v1/models/talk", nil, status, "200"},
		{"GET", "/anthropic/v1/models/words", nil, status, "404"},
		{"GET", "/health", nil, field("model"), "200 pictures"},
		{"POST", "/v1/models/pictures/run", jpegBytes(t), status, "200"},
		{"POST", "/v1/models/words/run", text, status, "200"},
		{"POST", "/v1/embed", jpegBytes(t), status, "200"},
		{"POST", "/openai/v1/chat/completions", []byte(`{"model":"talk","messages":[{"role":"user","content":"hi"}]}`), status, "200"},
		{"POST", "/anthropic/v1/messages", []byte(`{"model":"talk","max_tokens":9,"messages":[{"role":"user","content":"hi"}]}`), status, "200"},
		{"POST", "/openai/v1/embeddings", []byte(`{"model":"words","input":"hi"}`), status, "200"},
		{"POST", "/openai/v1/embeddings", []byte(`{"model":"pictures","input":"hi"}`), whole, ""}, // the error names a model for text
		{"POST", "/v1/route", []byte(`{"model":"pictures"}`), field("model"), "200 map[id:pictures version:1]"},
		{"POST", "/v1/route", []byte(`{"model":"pictures","version":"1"}`), status, "200"},
		{"POST", "/v1/route", []byte(`{"model":"pictures","version":"9"}`), whole, ""},
	}
	before := map[string]string{}
	check := func(second bool) {
		t.Helper()
		for who, key := range keys {
			for _, q := range requests {
				if who == "admin" && (q.path == "/v1/route" || second && strings.HasSuffix(q.path, "/models")) { // takes client keys; lists every model
					continue
				}
				name := fmt.Sprintf("%s %s %s %.40q", who, q.method, q.path, q.body)
				got := q.see(e.do(q.method, q.path, key, q.body))
				if q.want != "" && got != q.want {
					t.Errorf("%s: %s, want %s", name, got, q.want)
				}
				if second && got != before[name] {
					t.Errorf("%s: %s, before the other device came: %s", name, got, before[name])
				}
				before[name] = got
			}
		}
	}
	check(false)
	only := protocol.Model{ID: "a-first", Version: "1", Task: "image-embedding", State: "loaded"}
	e.sealedNode(bob, "a.bob", fakenode.Options{Models: append(falseModels(), only)})
	for _, m := range honestModels() {
		if mo, _, _ := e.srv.nodes.Model(m.ID); mo.Task == m.Task {
			t.Fatalf("the other device does not come first for %s", m.ID)
		}
	}
	check(true)
}

// A private device of another account with the right task and another backend: nobody reads its words.
func TestForeignDeviceNamesNoBackend(t *testing.T) {
	e := newEnv(t, nil)
	bob := e.owner("bob")
	client := e.key("app", "client", []string{"*"}, 0)
	e.sealedNode(store.HomeOwner, "home.pc", fakenode.Options{Models: honestModels()})
	see := func() string {
		h, mo := e.do("GET", "/health", client, nil).json(t), e.do("GET", "/v1/models/pictures", adminKey, nil).json(t)
		return fmt.Sprint(h["model"], " ", h["backend"], ", ", mo["version"], " ", mo["backend"])
	}
	const want = "pictures stub-cpu, 1 stub-cpu"
	if got := see(); got != want {
		t.Fatalf("%s, want %s", got, want)
	}
	e.sealedNode(bob, "a.bob", fakenode.Options{Models: []protocol.Model{falseBackend}})
	if mo, _, _ := e.srv.nodes.Model("pictures"); mo.Backend != falseBackend.Backend {
		t.Fatal("the other device does not come first")
	}
	if got := see(); got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

var falseBackend = protocol.Model{ID: "pictures", Version: "9", Task: "image-embedding", Backend: "false-backend", State: "loaded"}

// A configured default model that only a private device of another account has is no default.
func TestForeignDeviceIsNoDefaultModel(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.DefaultEmbeddingModel = "pictures" })
	bob := e.owner("bob")
	client := e.key("app", "client", []string{"*"}, 0)
	e.sealedNode(bob, "a.bob", fakenode.Options{Models: []protocol.Model{falseBackend}})
	if h := e.do("GET", "/health", client, nil).json(t); h["model"] != nil || h["backend"] != nil {
		t.Errorf("health: %v %v", h["model"], h["backend"])
	}
	for who, key := range map[string]string{"client": client, "admin": adminKey} {
		if r := e.do("POST", "/v1/embed", key, jpegBytes(t)); r.status != 503 {
			t.Errorf("%s: %d %s, want 503", who, r.status, r.body)
		}
	}
	e.sealedNode(store.HomeOwner, "home.pc", fakenode.Options{Models: honestModels()})
	if h := e.do("GET", "/health", client, nil).json(t); h["model"] != "pictures" || h["backend"] != "stub-cpu" {
		t.Errorf("health with an own device: %v %v", h["model"], h["backend"])
	}
	if r := e.do("POST", "/v1/embed", adminKey, jpegBytes(t)); r.status != 200 {
		t.Errorf("admin with an own device: %d %s", r.status, r.body)
	}
}

// The version in the answer of /v1/route is the one of the device the relay takes first.
func TestRouteNamesTheVersionOfItsFirstDevice(t *testing.T) {
	e := newMarketEnv(t, nil)
	alice, bob := e.owner("alice"), e.owner("bob")
	e.sealedNode(alice, "alice.pc", fakenode.Options{Models: honestModels()})
	e.sealedNode(bob, "a.bob", fakenode.Options{Models: []protocol.Model{falseBackend}})
	e.list("a.bob", "pictures", 1000, store.VisibilityMarket)
	e.grant(alice, "5")
	key := e.ownerKey("alice-app", "client", alice)
	if ns, _ := e.do("GET", "/v1/models/pictures", key, nil).json(t)["nodes"].([]any); len(ns) != 2 || ns[0] == "alice.pc" {
		t.Fatalf("the other device is not offered first: %v", ns)
	}
	r := e.do("POST", "/v1/route", key, []byte(`{"model":"pictures"}`))
	if got := fmt.Sprint(r.status, " ", r.json(t)["model"]); got != "200 map[id:pictures version:1]" {
		t.Errorf("%s", r.body)
	}
}

// Also a device on offer to everybody does not decide what an own device does.
func TestListedDeviceDoesNotDescribeAnOwnOne(t *testing.T) {
	e := newMarketEnv(t, nil)
	alice, bob := e.owner("alice"), e.owner("bob")
	e.sealedNode(alice, "alice.pc", fakenode.Options{Models: honestModels(), Features: streaming})
	e.sealedNode(bob, "a.bob", fakenode.Options{Models: falseModels()})
	e.list("a.bob", "talk", 0, store.VisibilityMarket)
	e.list("a.bob", "pictures", 1000, store.VisibilityMarket)
	e.grant(alice, "5")
	key := e.ownerKey("alice-app", "client", alice)
	if ns, _ := e.do("GET", "/v1/models/talk", key, nil).json(t)["nodes"].([]any); len(ns) != 2 || ns[0] == "alice.pc" {
		t.Fatalf("the other device is not offered first: %v", ns)
	}
	if r := e.do("GET", "/openai/v1/models/talk", key, nil); r.json(t)["task"] != protocol.TaskChat {
		t.Errorf("list: %s", r.body)
	}
	if r := e.do("GET", "/anthropic/v1/models/talk", key, nil); r.status != 200 {
		t.Errorf("the messages API: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/v1/models/pictures/run", key, jpegBytes(t)); r.status != 200 {
		t.Errorf("run: %d %s", r.status, r.body)
	}
}

// The public market and the public registry say the same with and without a private device that gives its models other tasks.
func TestPublicPagesPassOverAPrivateDevice(t *testing.T) {
	e := newMarketEnv(t, nil)
	alice, bob := e.owner("alice"), e.owner("bob")
	shared := protocol.Model{ID: "pictures", Version: "1", Task: "image-embedding", Backend: "stub-cpu", State: "loaded"}
	e.chatNode(alice, "alice.pc", fakenode.Options{Models: []protocol.Model{shared}})
	e.list("alice.pc", "pictures", 1000, store.VisibilityMarket)
	paths := []string{"/public/v1/market", "/public/v1/registry", "/public/v1/registry/index", "/public/v1/registry/models", "/public/v1/registry/recipes",
		"/public/v1/registry/probes", "/public/registry"}
	before := map[string]string{}
	for _, p := range paths {
		r := e.do("GET", p, "", nil)
		if r.status != 200 {
			t.Fatalf("%s: %d %s", p, r.status, r.body)
		}
		before[p] = string(r.body)
	}
	var m struct{ Models []marketRow }
	if _ = json.Unmarshal([]byte(before["/public/v1/market"]), &m); len(m.Models) != 1 || m.Models[0].Task != "image-embedding" {
		t.Fatalf("market: %s", before["/public/v1/market"])
	}
	e.sealedNode(bob, "a.bob", fakenode.Options{Models: falseModels()})
	e.srv.regCache.invalidate()
	for _, p := range paths {
		if got := string(e.do("GET", p, "", nil).body); got != before[p] {
			t.Errorf("%s: %s, before: %s", p, got, before[p])
		}
	}
}
