// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// A hub that is killed while a device works on a priced request gives the amount back as soon as it starts again. What was
// charged stays charged, a ticket's amount stays held, and so does that of a request which came in since the start.
func TestKilledHubGivesHeldCreditsBack(t *testing.T) {
	e, _ := marketCreditsEnv(t, nil)
	carol, dan := e.owner("carol"), e.owner("dan")
	working, goOn := make(chan bool), make(chan bool)
	job, _ := e.sealedNode(carol, "carol.tv", fakenode.Options{})
	stuck, _ := e.sealedNode(carol, "carol.pc", fakenode.Options{Handle: func(*websocket.Conn, protocol.Run) (protocol.Result, bool) {
		close(working)
		<-goOn
		return protocol.Result{Status: 500, Body: json.RawMessage(`{"error":{"code":"internal","message":"stopped"}}`)}, true
	}})
	e.share("carol.tv", "stub-embed")
	e.share("carol.pc", "stub-embed")
	e.grant(dan, "30")
	app := e.ownerKey("dan-app", store.KindClient, dan)
	if r, _ := e.sealedRunTo(app, "stub-embed", "carol.tv", job, 10); r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	hold := func(st *store.Store, ref, source string) {
		t.Helper()
		if _, err := st.Reserve(store.HoldRequest{Ref: ref, Buyer: dan, Model: "stub-embed", Source: source, Amount: 2 * credits.Unit, Seller: carol, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	hold(e.st, "t:1", store.HoldDirect)
	var wg sync.WaitGroup
	wg.Go(func() { e.sealedRunTo(app, "stub-embed", "carol.pc", stuck, 100_000) })
	defer wg.Wait()
	defer close(goOn)
	<-working
	time.Sleep(2 * time.Millisecond)

	// What a killed hub leaves behind is its database as it is now.
	var old string
	if err := e.st.DB().QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hub.db")
	for _, part := range []string{"", "-wal"} {
		if err := copyFile(old+part, path+part); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	st, err := store.Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	balance := func() string {
		b, err := st.CreditSummary(dan, credits.EarnPolicy{}, time.Now())
		return fmt.Sprintf("%s available, %s held %v", b.Available, b.Held, err)
	}
	if got := balance(); got != "23 available, 6 held <nil>" { // 30, less 1 charged, 4 held for the medium run and 2 for the ticket
		t.Fatal(got)
	}
	srv := New(e.cfg, st, Build{Version: "test"})
	t.Cleanup(func() { srv.Drain(); st.Close() })
	waitFor(t, "the amount came back", func() bool { return balance() == "27 available, 2 held <nil>" })
	hold(st, "r:new", store.HoldRelay)
	if !srv.releaseLostHolds() || balance() != "25 available, 4 held <nil>" {
		t.Error(balance())
	}
	if err := st.CreditCheck(); err != nil {
		t.Error(err)
	}
	var released int
	var body string
	if err := st.DB().QueryRow(`SELECT COUNT(*), MAX(body) FROM events WHERE type=?`, credits.EventReleased).Scan(&released, &body); err != nil || released != 1 ||
		!strings.Contains(body, `"reason":"not_served"`) || !strings.Contains(body, `"amount":4`) {
		t.Errorf("%d events, %s %v", released, body, err)
	}
}
