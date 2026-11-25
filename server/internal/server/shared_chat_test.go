// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/store"
)

// chatPkgFiles is a signed chat package: manifest.json + model.gguf.
func chatPkgFiles(t *testing.T, priv ed25519.PrivateKey, id, version string) map[string][]byte {
	t.Helper()
	model := []byte("gguf weights of " + id)
	sum := sha256.Sum256(model)
	m := map[string]any{"schema": 1, "id": id, "version": version, "task": protocol.TaskChat, "file": "model.gguf",
		"sha256": hex.EncodeToString(sum[:]), "runtime": "llama.cpp", "memoryMB": 900}
	doc, _ := signing.Normalize(m)
	_, _ = signing.Sign(doc.(map[string]any), priv)
	b, _ := json.Marshal(doc)
	return map[string][]byte{"manifest.json": b, "model.gguf": model}
}

// Another owner's job never reaches a chat model that no signed package backs: a chat model is offered to other
// owners only when the hub's package store has its id and version as a signed chat package and the node does not
// mark it local. Its owner keeps using it; models of other tasks are unchanged.
func TestChatModelsSharedOnlyWhenSigned(t *testing.T) {
	for _, mode := range []string{"listings", "credits"} {
		t.Run(mode, func(t *testing.T) {
			priv, trust := publisher(t)
			var e *env
			if mode == "credits" {
				e, _ = marketCreditsEnv(t, trust)
				e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"stub-embed":1,"llm":1,"llm-local":1}}`)
			} else {
				e = newMarketEnv(t, trust)
			}
			bob, carol := e.owner("bob"), e.owner("carol")
			local := fakenode.ChatModel("llm-local")
			local.Local = true
			e.chatNode(carol, "carol.gpu", fakenode.Options{Models: []protocol.Model{fakenode.ChatModel("llm"), local, fakenode.DefaultModels()[0]}, Features: streaming})
			for _, m := range []string{"llm", "llm-local", "stub-embed"} {
				e.list("carol.gpu", m, 1000, store.VisibilityMarket)
			}
			if mode == "credits" {
				e.grant(bob, "5")
			} else {
				_ = e.st.Grant(bob, credits.Unit, "g", "")
			}
			offered := func(owner int64, id string) string {
				t.Helper()
				p := &auth.Principal{Name: "k", Kind: store.KindClient, Owner: owner, Reach: store.ReachMarket}
				os, _, _ := e.srv.offers(buyer{p: p, pref: store.RoutingBalanced}, id, e.srv.nodes.Candidates(id))
				var names []string
				for _, o := range os {
					names = append(names, o.node)
				}
				return strings.Join(names, ",")
			}
			if got := offered(bob, "llm"); got != "" {
				t.Fatalf("unsigned chat model offered to another owner: %q", got)
			}
			if got := offered(bob, "stub-embed"); got != "carol.gpu" {
				t.Fatalf("other tasks: %q", got)
			}
			for _, id := range []string{"llm", "llm-local"} {
				if got := offered(carol, id); got != "carol.gpu" {
					t.Fatalf("own %s: %q", id, got)
				}
			}
			for _, id := range []string{"llm", "llm-local"} {
				if r := e.do("POST", "/v1/admin/packages", adminKey, tarBytes(chatPkgFiles(t, priv, id, "1")), "Content-Type", "application/x-tar"); r.status != 201 {
					t.Fatalf("upload %s: %d %s", id, r.status, r.body)
				}
			}
			if got := offered(bob, "llm"); got != "carol.gpu" {
				t.Fatalf("signed chat model not offered: %q", got)
			}
			if got := offered(bob, "llm-local"); got != "" {
				t.Fatalf("a model the node marks local offered to another owner: %q", got)
			}
			if mode == "listings" { // end to end: the chat endpoint, before and after
				bobKey := e.ownerKey("bob-app", "client", bob)
				body := []byte(`{"model":"llm-local","messages":[{"role":"user","content":"hi"}]}`)
				if r := e.do("POST", "/openai/v1/chat/completions", bobKey, body); r.status != 404 {
					t.Fatalf("local chat model for another owner: %d %s", r.status, r.body)
				}
				carolKey := e.ownerKey("carol-app", "client", carol)
				if r := e.do("POST", "/openai/v1/chat/completions", carolKey, body); r.status != 200 {
					t.Fatalf("own chat model: %d %s", r.status, r.body)
				}
			}
		})
	}
}

func TestShareable(t *testing.T) {
	e := newEnv(t, nil)
	s := e.srv
	for _, c := range []struct {
		mo   protocol.Model
		want bool
	}{
		{protocol.Model{ID: "x", Version: "1", Task: "image-embedding"}, true},
		{protocol.Model{ID: "x", Version: "1", Task: "image-embedding", Local: true}, true},
		{protocol.Model{ID: "x", Version: "1", Task: protocol.TaskChat}, false},
		{protocol.Model{ID: "x", Version: "1", Task: protocol.TaskChat, Local: true}, false},
	} {
		if got := s.shareable(c.mo); got != c.want {
			t.Errorf("%+v: %v", c.mo, got)
		}
	}
	s.pkgs = nil
	if s.shareable(protocol.Model{ID: "x", Version: "1", Task: protocol.TaskChat}) {
		t.Error("no package store")
	}
}
