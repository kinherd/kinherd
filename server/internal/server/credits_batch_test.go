// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/credits"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/sealing"
)

// Several inputs that cost more together than the account has: the client does not start them, and nothing is charged.
func TestBatchTheBalanceDoesNotCover(t *testing.T) {
	e, l := marketCreditsEnv(t, nil)
	carol, dan := e.owner("carol"), e.owner("dan")
	e.sealedNode(carol, "carol.tv", fakenode.Options{})
	e.share("carol.tv", "stub-embed")
	e.grant(dan, "3")
	c := &sealing.Client{Hub: e.ts.URL, Key: e.ownerKey("dan-app", store.KindClient, dan), TrustOnFirstUse: true}
	run := func(n int) (answers []int, err error) {
		sizes := make([]int, n)
		for i := range sizes {
			sizes[i] = sealing.RequestSize("image/jpeg", 10)
		}
		b, err := c.Batch(t.Context(), "stub-embed", sizes...)
		if err != nil {
			return nil, err
		}
		for range n {
			a, err := b.Run(t.Context(), "image/jpeg", make([]byte, 10))
			if err != nil {
				return answers, err
			}
			answers = append(answers, a.Status)
		}
		return answers, nil
	}
	answers, err := run(4)
	var refused *sealing.KeysError
	if !errors.As(err, &refused) || refused.Status != 402 || !strings.Contains(string(refused.Body), "4 requests to stub-embed cost 4 credits together") {
		t.Errorf("4 inputs: %v %v", answers, err)
	}
	if holds, _, _ := l.counts(); holds != 0 || e.balance(dan) != 3*credits.Unit {
		t.Errorf("4 inputs: %d holds, %s left", holds, e.balance(dan))
	}
	e.grant(dan, "3")
	before := e.balance(dan)
	if answers, err = run(3); err != nil || fmt.Sprint(answers) != "[200 200 200]" || before-e.balance(dan) != 3*credits.Unit {
		t.Errorf("3 inputs: %v %v, %s left", answers, err, e.balance(dan))
	}
	e.creditsOK()
}

// The device that runs a batch goes away in the middle, and only one is left that was busy when the batch began: the batch
// goes there only when the account can pay all that is left.
func TestBatchGoesToADearerDeviceOnlyWhenItCanBePaid(t *testing.T) {
	for _, tc := range []struct {
		name, has string
		free      bool // the first device is the buyer's own
		answers   string
		left      credits.Micro
	}{
		{"too dear", "25", false, "[200 402 402 402 402]", 23},
		{"enough", "42", false, "[200 200 200 200 200]", 0},
		{"after an own one, too dear", "25", true, "[200 402 402 402 402]", 25},
		{"after an own one, enough", "40", true, "[200 200 200 200 200]", 0},
	} {
		e, _ := marketCreditsEnv(t, func(c *config.Config) { c.Market.NodeInFlight = 1 })
		e.pushTable(`{"version":"t2","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"welcomeGrant":20,"models":{"stub-embed":10}}`)
		bob, carol, dan := e.owner("bob"), e.owner("carol"), e.owner("dan")
		e.sealedNode(carol, "carol.pc", fakenode.Options{})
		e.share("carol.pc", "stub-embed")
		first := "bob.tv"
		if tc.free {
			first = "dan.tv"
			e.sealedNode(dan, first, fakenode.Options{})
		} else {
			e.sealedNode(bob, first, fakenode.Options{})
			e.list(first, "stub-embed", 2*credits.Unit, store.VisibilityMarket)
		}
		e.grant(dan, tc.has)
		c := &sealing.Client{Hub: e.ts.URL, Key: e.ownerKey("dan-app", store.KindClient, dan), Pins: map[string]string{}}
		keys, err := c.Keys(t.Context(), "stub-embed")
		if err != nil || len(keys) != 2 {
			t.Fatalf("%s: %+v %v", tc.name, keys, err)
		}
		for _, k := range keys {
			c.Pins[k.Node] = k.JobKey.Fingerprint()
		}
		e.srv.acquireInFlight("carol.pc")
		size := sealing.RequestSize("image/jpeg", 10)
		b, err := c.Batch(t.Context(), "stub-embed", size, size, size, size, size)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var answers []int
		for i := range 5 {
			a, err := b.Run(t.Context(), "image/jpeg", make([]byte, 10))
			var refused *sealing.KeysError
			switch {
			case errors.As(err, &refused):
				answers = append(answers, refused.Status)
			case err != nil:
				t.Fatalf("%s: %v", tc.name, err)
			default:
				answers = append(answers, a.Status)
			}
			if i == 0 {
				e.srv.releaseInFlight("carol.pc")
				if r := e.do("PUT", "/v1/listings", adminKey, []byte(`{"node":"`+first+`","model":"stub-embed","enabled":false}`)); r.status != 200 {
					t.Fatalf("%s: %d %s", tc.name, r.status, r.body)
				}
			}
		}
		if got := fmt.Sprint(answers); got != tc.answers || e.balance(dan) != tc.left*credits.Unit {
			t.Errorf("%s: %s, want %s; %s left, want %d", tc.name, got, tc.answers, e.balance(dan), tc.left)
		}
		e.creditsOK()
	}
}
