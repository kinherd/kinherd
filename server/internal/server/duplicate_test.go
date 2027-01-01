// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"

	"kinherd.dev/hub/server/internal/apierr"
	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
)

// Two priced requests with the same X-Request-ID at the same moment: exactly one runs and is charged, the other is
// refused (docs/CREDITS.md, "Holds"). DUPLICATE_PAIRS sets another number of pairs.
func TestSameRequestIDAtOnce(t *testing.T) {
	pairs := 300
	if n, err := strconv.Atoi(os.Getenv("DUPLICATE_PAIRS")); err == nil {
		pairs = n
	}
	for _, sealed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sealed=%v", sealed), func(t *testing.T) {
			var mu sync.Mutex
			runs := 0
			node := fakenode.Options{Seen: func(protocol.Run) { mu.Lock(); runs++; mu.Unlock() }}
			limits := func(c *config.Config) {
				c.Market.MaxEarnPerDay = 0
				c.Sealing.RatePerSec, c.Sealing.NodeRatePerSec = 0, 0
			}
			var e *env
			var key string
			var bob int64
			var run func(id string) resp
			if sealed {
				e, _ = marketCreditsEnv(t, limits)
				job, _ := e.sealedNode(e.owner("carol"), "carol.tv", node)
				e.share("carol.tv", "stub-embed")
				run = func(id string) resp {
					r, _ := e.sealedRunTo(key, "stub-embed", "carol.tv", job, 100, "X-Request-ID", id)
					return r
				}
			} else {
				e = newMarketEnv(t, limits)
				e.node("tv", node)
				e.list("tv", "stub-embed", credits.Unit, store.VisibilityMarket)
				run = func(id string) resp {
					r, _ := e.run(key, "X-Request-ID", id)
					return r
				}
			}
			bob = e.owner("bob")
			_, secret, err := e.st.CreateKey(e.cfg.KeyPepper, store.NewKey{Name: "bob-app", Owner: bob, Reach: store.ReachMarket, RatePerMin: 100000})
			if err != nil {
				t.Fatal(err)
			}
			key = secret
			e.grant(bob, strconv.Itoa(2*pairs))
			twice, other := 0, 0
			for i := range pairs {
				var two [2]resp
				var wg sync.WaitGroup
				for j := range two {
					wg.Go(func() { two[j] = run(fmt.Sprintf("bob-%06d", i)) })
				}
				wg.Wait()
				if two[0].status != 200 {
					two[0], two[1] = two[1], two[0]
				}
				switch {
				case two[0].status == 200 && two[1].status == 200:
					twice++
				case two[0].status != 200 || two[1].status != 409 || errCode(t, two[1]) != "duplicate_request":
					other++
					t.Errorf("pair %d: %d %s and %d %s", i, two[0].status, two[0].body, two[1].status, two[1].body)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			spent := credits.Micro(2*pairs)*credits.Unit - e.balance(bob)
			t.Logf("%d pairs: %d ran twice, %d ended otherwise, the node saw %d runs, %s credits spent", pairs, twice, other, runs, spent)
			if twice > 0 || runs != pairs || spent != credits.Micro(pairs)*credits.Unit {
				t.Errorf("%d pairs ran and were charged twice", twice)
			}
			if sealed {
				e.creditsOK()
			} else {
				e.ledgerOK()
			}
		})
	}
}

// When the attempts of a request id cannot be read, the run is refused: it might have been charged already.
func TestRequestIDUnreadable(t *testing.T) {
	e := newMarketEnv(t, nil)
	b, ri := buyer{p: &auth.Principal{KeyID: 7}}, &reqInfo{id: "x"}
	if ref, _, f := e.srv.holdRef(b, ri); f != nil || ref != "r:7:x" {
		t.Fatalf("first attempt: %q %v", ref, f)
	}
	e.st.Close()
	if ref, _, f := e.srv.holdRef(b, ri); f == nil || f.Code != apierr.Unavailable {
		t.Fatalf("unreadable: %q %v", ref, f)
	}
}
