// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"strings"
	"testing"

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
