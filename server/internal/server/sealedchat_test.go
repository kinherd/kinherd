// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/ecdh"
	"slices"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// The job keys for a chat model leave out the Linux and Mac nodes that refuse sealed chats, and only those: the Android
// app answers them and announces nothing. For other models every node is named. A client that holds on to the key of an
// old node gets that node's plain 415 and goes on to the next one.
func TestSealedChatKeys(t *testing.T) {
	for _, mode := range []string{"plain", "credits"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t, nil)
			if mode == "credits" {
				e, _ = marketCreditsEnv(t, nil)
			}
			models := []protocol.Model{fakenode.ChatModel("chatty"), fakenode.DefaultModels()[0]}
			jobs := map[string]*ecdh.PrivateKey{}
			for _, n := range []struct {
				name, os string
				features []string
				old      bool
			}{
				{"old-linux", "Linux 6.8.0 (Ubuntu 24.04.1 LTS)", streaming, true},
				{"old-mac", "macOS 15.3.1", streaming, true},
				{"new-linux", "Linux 6.8.0 (Ubuntu 24.04.1 LTS)", append(slices.Clone(streaming), featureSealedChat), false},
				{"new-mac", "macOS 15.3.1", append(slices.Clone(streaming), featureSealedChat), false},
				{"phone", "Android 14 (API 34)", streaming, false},
			} {
				jobs[n.name], _ = e.sealedNode(store.HomeOwner, n.name, fakenode.Options{Models: models, Features: n.features, NoSealedChat: n.old,
					Device: protocol.Device{Manufacturer: "Example", Model: n.name, SoC: "x", OS: n.os, RAMMB: 1024}})
			}
			key := e.key("app", "client", nil, 0)
			named := func(model string) string {
				st, ks, r := e.sealingKeys(key, model)
				if st != 200 {
					t.Fatalf("%d %s", st, r.body)
				}
				var out []string
				for _, k := range ks {
					out = append(out, k.Node)
				}
				slices.Sort(out)
				return strings.Join(out, " ")
			}
			if got := named("chatty"); got != "new-linux new-mac phone" {
				t.Errorf("chat model: %s", got)
			}
			if got := named("stub-embed"); got != "new-linux new-mac old-linux old-mac phone" {
				t.Errorf("image model: %s", got)
			}
			if r, _ := e.sealedRunTo(key, "chatty", "old-linux", jobs["old-linux"], 9); r.status != 415 || strings.Contains(string(r.body), "sealed\"") {
				t.Errorf("an old node's key from before: %d %s", r.status, r.body)
			}

			c := &sealing.Client{Hub: e.ts.URL, Key: key, TrustOnFirstUse: true}
			old, err := c.Keys(context.Background(), "stub-embed") // what an older hub names for the chat model too
			if err != nil {
				t.Fatal(err)
			}
			slices.SortFunc(old, func(a, b sealing.KeyEntry) int { return strings.Compare(b.Node, a.Node) })
			old = slices.DeleteFunc(old, func(k sealing.KeyEntry) bool { return k.Node != "old-linux" && k.Node != "new-linux" })
			c.Pins = map[string]string{"old-linux": old[0].JobKey.Fingerprint(), "new-linux": old[1].JobKey.Fingerprint()}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			a, err := c.RunKeys(ctx, old, "chatty", "application/json", []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil || a.Status != 200 || a.Meta["servedBy"] != "new-linux" || !strings.Contains(string(a.Body), "echo: hi") {
				t.Errorf("a client behind an older hub: %v %+v", err, a)
			}
		})
	}
}
