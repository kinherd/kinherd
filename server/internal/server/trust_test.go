// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/signing"
	"kinherd.dev/hub/server/internal/trustupdate"
)

func trustDoc(t *testing.T, serial, prev int64, add []trustupdate.Key, remove []string, signers ...[]byte) []byte {
	t.Helper()
	doc := trustupdate.New(serial, prev, time.Now().Add(-time.Minute), time.Now().Add(24*time.Hour), add, remove, 0, "test")
	for _, s := range signers {
		priv, err := signing.ParsePrivate(string(s))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := trustupdate.Sign(doc, priv); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := signing.Canonical(doc)
	return b
}

func TestTrustUpdates(t *testing.T) {
	oldPriv, trustOld := publisher(t)
	e := newEnv(t, trustOld)
	newPub, newPriv, _ := signing.GenerateKey()
	_, strayPriv, _ := signing.GenerateKey()
	old, nw, stray := []byte(signing.EncodePrivate(oldPriv)), []byte(signing.EncodePrivate(newPriv)), []byte(signing.EncodePrivate(strayPriv))
	newKey := trustupdate.Key{KeyID: signing.KeyID(newPub), PublicKey: signing.EncodePublic(newPub), Name: "production"}
	oldID := signing.KeyID(oldPriv.Public().(ed25519.PublicKey))

	var mu sync.Mutex
	var frames []string
	var trustFrames []protocol.Trust
	e.node("tv", fakenode.Options{
		OnRecipes: func(protocol.Recipes) []protocol.RecipeStatus {
			mu.Lock()
			frames = append(frames, "recipes")
			mu.Unlock()
			return nil
		},
		OnFrame: func(typ string, data []byte) {
			if typ != protocol.TypeTrust {
				return
			}
			var tr protocol.Trust
			_ = json.Unmarshal(data, &tr)
			mu.Lock()
			frames = append(frames, "trust")
			trustFrames = append(trustFrames, tr)
			mu.Unlock()
		},
	})

	post := func(b []byte) resp { return e.do("POST", "/v1/admin/trust", adminKey, b) }
	if r := post(trustDoc(t, 1, 0, []trustupdate.Key{newKey}, nil)); r.status != 403 {
		t.Fatalf("unsigned: %d %s", r.status, r.body)
	}
	if r := post(trustDoc(t, 1, 0, []trustupdate.Key{newKey}, nil, stray)); r.status != 403 {
		t.Fatalf("untrusted signer: %d %s", r.status, r.body)
	}
	if r := post(trustDoc(t, 1, 0, []trustupdate.Key{newKey}, nil, nw)); r.status != 403 {
		t.Fatalf("self-signed: %d %s", r.status, r.body)
	}
	if r := post([]byte(`{"type":"trustUpdate"}`)); r.status != 400 {
		t.Fatalf("invalid: %d %s", r.status, r.body)
	}
	u1 := trustDoc(t, 1, 0, []trustupdate.Key{newKey}, nil, old)
	if r := post(u1); r.status != 201 || !strings.Contains(string(r.body), `"pushedTo":1`) {
		t.Fatalf("u1: %d %s", r.status, r.body)
	}
	if r := post(u1); r.status != 409 {
		t.Fatalf("u1 again: %d %s", r.status, r.body)
	}
	if r := post(trustDoc(t, 3, 2, nil, []string{oldID}, nw)); r.status != 409 {
		t.Fatalf("gap: %d %s", r.status, r.body)
	}
	// the key update 1 added may sign update 2, which retires the old key
	if r := post(trustDoc(t, 2, 1, nil, []string{oldID}, nw)); r.status != 201 {
		t.Fatalf("u2: %d %s", r.status, r.body)
	}
	r := e.do("GET", "/v1/admin/trust", adminKey, nil)
	if m := r.json(t); r.status != 200 || m["serial"] != float64(2) || len(m["updates"].([]any)) != 2 {
		t.Fatalf("admin list: %d %s", r.status, r.body)
	}
	node := e.key("other", "node", nil, 0)
	if r := e.do("GET", "/v1/trust", node, nil); r.status != 200 || strings.Count(string(r.body), `"type":"trustUpdate"`) != 2 {
		t.Fatalf("node GET: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/v1/trust", e.key("mac", "client", nil, 0), nil); r.status != 403 {
		t.Fatalf("client GET: %d", r.status)
	}

	// the connected node got the chain after each upload
	for i := 0; i < 300; i++ {
		mu.Lock()
		n := len(trustFrames)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(trustFrames) < 2 || len(trustFrames[len(trustFrames)-1].Updates) != 2 {
		t.Fatalf("trust frames: %+v", trustFrames)
	}
	mu.Unlock()

	// a node that connects now gets the chain before its recipes
	frames2 := make(chan string, 8)
	e.node("phone", fakenode.Options{Models: []protocol.Model{{ID: "m2", Version: "1", Task: "image-embedding", Backend: "cpu", State: "loaded"}},
		OnRecipes: func(protocol.Recipes) []protocol.RecipeStatus { frames2 <- "recipes"; return nil },
		OnFrame: func(typ string, _ []byte) {
			if typ == protocol.TypeTrust {
				frames2 <- "trust"
			}
		}})
	if a, b := <-frames2, <-frames2; a != "trust" || b != "recipes" {
		t.Fatalf("order on connect: %s, %s", a, b)
	}

	// pairing answers carry the chain
	r = e.do("POST", "/v1/admin/pairings", adminKey, []byte(`{"name":"new-node"}`))
	var pc struct{ Code string }
	_ = json.Unmarshal(r.body, &pc)
	r = e.do("POST", "/v1/nodes/pair", "", []byte(`{"code":"`+pc.Code+`","name":"n","device":{"manufacturer":"x","model":"y"}}`))
	var paired struct {
		TrustUpdates []json.RawMessage `json:"trustUpdates"`
	}
	if err := json.Unmarshal(r.body, &paired); err != nil || r.status != 201 || len(paired.TrustUpdates) != 2 {
		t.Fatalf("pair: %d %s", r.status, r.body)
	}
}
