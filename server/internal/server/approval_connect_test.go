// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// connecting is a node key that waits for approval, and its connection before the hello.
func connecting(t *testing.T, e *env, name string) (int64, *websocket.Conn) {
	t.Helper()
	k, secret, pending, err := e.srv.createPairedKey(store.PairedKey{Name: name, Source: "code"}, false)
	if err != nil || !pending {
		t.Fatalf("pairing: %v, pending %v", err, pending)
	}
	c, _, err := websocket.Dial(context.Background(), fakenode.URL(e.ts.URL), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + secret}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return k.ID, c
}

func sayHello(t *testing.T, c *websocket.Conn) {
	t.Helper()
	b, _ := json.Marshal(protocol.Hello{Type: protocol.TypeHello, Models: fakenode.DefaultModels(), Device: tvDevice()})
	if err := c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

// nextFrame reads the next frame; "" when the connection ended or nothing came in time.
func nextFrame(c *websocket.Conn, wait time.Duration) (typ string, data []byte, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if _, data, err = c.Read(ctx); err != nil {
		return "", nil, err
	}
	var env protocol.Envelope
	_ = json.Unmarshal(data, &env)
	return env.Type, data, nil
}

// approvedNode reads frames until the recipes, which only an approved node gets; known: the node knows that it is
// approved, from the welcome (early) or an approval frame before them.
func approvedNode(t *testing.T, c *websocket.Conn) (known, early bool) {
	t.Helper()
	for {
		typ, data, err := nextFrame(c, 5*time.Second)
		if err != nil {
			t.Fatalf("no recipes: %v", err)
		}
		switch typ {
		case protocol.TypeWelcome:
			var w protocol.Welcome
			_ = json.Unmarshal(data, &w)
			known, early = !w.Pending, !w.Pending
		case protocol.TypeApproval:
			known = true
		case protocol.TypeRecipes:
			return known, early
		}
	}
}

// An approval between a node's connect request and its hello works on that connection.
func TestApprovalBeforeTheHello(t *testing.T) {
	e := newEnv(t, trustSeedKeys)
	id, c := connecting(t, e, "tv")
	if r := e.do("POST", fmt.Sprintf("/v1/admin/approvals/%d/approve", id), adminKey, nil); r.status != 200 {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}
	sayHello(t, c)
	if known, _ := approvedNode(t, c); !known {
		t.Error("the node was not told")
	}
	if !e.srv.Nodes().Has("stub-embed") {
		t.Error("not routable")
	}
}

// The same with the approval and the hello at the same moment, in every order.
func TestApprovalRacesTheHello(t *testing.T) {
	e := newEnv(t, trustSeedKeys)
	rounds := 1000
	if testing.Short() {
		rounds = 50
	}
	inWelcome := 0
	for i := range rounds {
		name := fmt.Sprintf("tv%d", i)
		id, c := connecting(t, e, name)
		done := make(chan error, 1)
		go func() {
			time.Sleep(time.Duration(i%40) * 25 * time.Microsecond)
			done <- e.srv.approveNode(id)
		}()
		time.Sleep(time.Duration(i/40%25) * 40 * time.Microsecond)
		sayHello(t, c)
		known, early := approvedNode(t, c)
		if !known {
			t.Errorf("round %d: the node was not told", i)
		}
		if early {
			inWelcome++
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		for _, n := range e.srv.nodes.WSNodes() {
			if n.Name == name && n.Pending() {
				t.Errorf("round %d: pending", i)
			}
		}
		_ = c.CloseNow()
	}
	t.Logf("%d of %d approvals came before the welcome", inWelcome, rounds)
}

// A node without an approval stays pending, and one whose approval cannot be read does not stay connected.
func TestPendingNodeStaysPending(t *testing.T) {
	e := newEnv(t, trustSeedKeys)
	_, c := connecting(t, e, "tv")
	sayHello(t, c)
	typ, data, err := nextFrame(c, 5*time.Second)
	var w protocol.Welcome
	if err != nil || json.Unmarshal(data, &w) != nil || typ != protocol.TypeWelcome || !w.Pending {
		t.Fatalf("welcome: %v %s", err, data)
	}
	if e.srv.Nodes().Has("stub-embed") {
		t.Error("routable without an approval")
	}

	_, c = connecting(t, e, "box")
	if _, err := e.st.DB().Exec("ALTER TABLE node_approvals RENAME TO away"); err != nil {
		t.Fatal(err)
	}
	sayHello(t, c)
	if typ, _, err := nextFrame(c, 5*time.Second); websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
		t.Errorf("approval unreadable: frame %q, %v", typ, err)
	}
	if e.srv.Nodes().Has("stub-embed") {
		t.Error("routable without a readable approval")
	}
}
