// SPDX-License-Identifier: Apache-2.0

package node

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/llm"
)

// chatModel is the llama-server in the tests of chat recipes: health is what /health answers, asked (may be nil) runs
// before an answer.
type chatModel struct {
	health atomic.Int32
	asked  atomic.Pointer[func()]
}

// whenLoading runs f once the model of pkg-c loads.
func whenLoading(n *Node, f func()) {
	go func() {
		for range 1000 {
			if l, _ := n.chat("pkg-c"); l != nil && l.Status().State == llm.StateLoading {
				f()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

// chatRecipeNode is a serving node without packages whose hub has the chat package pkg-c, signed by the key 1.
func chatRecipeNode(t *testing.T) (*Node, *chatModel) {
	s := &chatModel{}
	s.health.Store(200)
	answer := chatHandler(nil)
	urlModels(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(int(s.health.Load()))
			return
		}
		if f := s.asked.Load(); f != nil {
			(*f)()
		}
		answer.ServeHTTP(w, r)
	}))
	n := chatNode(t, nil, nil)
	storeFor(t, n, chatPackage(t, "pkg-c", "1.0", seedKey(1), nil))
	serves(n, true)
	return n, s
}

// A recipe installs a chat package, loads it and measures one answer. A newer recipe with the same package leaves the
// running model alone.
func TestRecipeAppliesChatPackage(t *testing.T) {
	n, _ := chatRecipeNode(t)
	var p pushes
	p.push(n, signRecipe(t, seedKey(200), goodRecipe))
	if got := p.statuses(); !slices.Equal(got, []string{"r applied"}) {
		t.Fatalf("sent %+v", p.sent)
	}
	for _, want := range []string{"installed pkg-c v1.0", "tweak numThreads not used for a chat model", "64 tokens at 12.3 tokens per second", "expect not checked"} {
		if !strings.Contains(p.sent[0].Notes, want) {
			t.Errorf("notes %q lack %q", p.sent[0].Notes, want)
		}
	}
	l, _ := n.chat("pkg-c")
	if l == nil || !l.Ready() {
		t.Fatal("not loaded when the recipe was applied")
	}
	p.push(n, signRecipe(t, seedKey(200), strings.Replace(goodRecipe, `"version":1`, `"version":2`, 1)))
	if got := p.statuses(); !slices.Equal(got, []string{"r applied", "r applied"}) {
		t.Errorf("sent %+v", p.sent)
	}
	if now, _ := n.chat("pkg-c"); now != l {
		t.Error("the running model was replaced by itself")
	}
}

// A chat model that does not load fails the recipe with the reason, and a later try succeeds.
func TestChatRecipeFailsAndPasses(t *testing.T) {
	cut := func() { panic(http.ErrAbortHandler) }
	for _, c := range []struct {
		name, want string
		fail, pass func(n *Node, s *chatModel)
	}{
		{"no llama-server", "install llama.cpp", func(n *Node, s *chatModel) { n.FindLlamaServer = func() string { return "" } },
			func(n *Node, s *chatModel) { n.FindLlamaServer = func() string { return testExeDir + "/llama-server" } }},
		{"does not load", "health check answered 500", func(n *Node, s *chatModel) { s.health.Store(500) }, func(n *Node, s *chatModel) { s.health.Store(200) }},
		{"pause", "the node paused before the model had loaded: user active", func(n *Node, s *chatModel) {
			s.health.Store(503)
			whenLoading(n, func() { serves(n, false) })
		}, func(n *Node, s *chatModel) { s.health.Store(200); serves(n, true) }},
		{"no answer", "verify: ", func(n *Node, s *chatModel) { s.asked.Store(&cut) }, func(n *Node, s *chatModel) { s.asked.Store(nil) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, s := chatRecipeNode(t)
			c.fail(n, s)
			var p pushes
			p.push(n, signRecipe(t, seedKey(200), goodRecipe))
			if got := p.statuses(); !slices.Equal(got, []string{"r failed"}) || !strings.Contains(p.sent[0].Notes, c.want) || strings.Contains(p.sent[0].Notes, "; ;") {
				t.Fatalf("sent %+v", p.sent)
			}
			if m := n.Status().Recipe; !strings.Contains(m, "next try") {
				t.Errorf("status %q", m)
			}
			c.pass(n, s)
			due(n)
			n.startRecipe()
			settle(n)
			if got := p.statuses(); !slices.Equal(got, []string{"r failed", "r applied"}) {
				t.Errorf("later: sent %+v", p.sent)
			}
		})
	}
}

// A publisher key removed while a recipe's chat model loads or answers takes effect at once, and the recipe has failed.
func TestTrustChangeDuringChatRecipe(t *testing.T) {
	for _, when := range []string{"loads", "answers"} {
		t.Run(when, func(t *testing.T) {
			n, s := chatRecipeNode(t)
			var gone atomic.Bool
			end := func() {
				removeA(t, n)
				for i := 0; i < 400 && !gone.Load(); i++ {
					gone.Store(len(n.quarantined()) == 1)
					time.Sleep(5 * time.Millisecond)
				}
			}
			if when == "answers" {
				s.asked.Store(&end)
			} else {
				s.health.Store(503)
				whenLoading(n, end)
			}
			var p pushes
			p.push(n, signRecipe(t, seedKey(200), goodRecipe))
			if got := p.statuses(); !slices.Equal(got, []string{"r failed"}) || !strings.Contains(p.sent[0].Notes, "publisher key") {
				t.Errorf("sent %+v", p.sent)
			}
			if !gone.Load() {
				t.Error("the package was not in quarantine before the recipe ended")
			}
		})
	}
}
