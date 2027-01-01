// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/fakenode"
)

// Every 412 says how to seal. Only a hosted hub gives hosted mode as the reason.
func TestSealingRequiredText(t *testing.T) {
	market, _ := marketCreditsEnv(t, nil)
	bob, carol := market.owner("bob"), market.owner("carol")
	market.sealedNode(carol, "carol.tv", fakenode.Options{})
	market.share("carol.tv", "stub-embed")
	market.grant(bob, "5")
	hosted := hostedEnv(t)
	hosted.node("tv", fakenode.Options{})
	for _, c := range []struct {
		name   string
		e      *env
		key    string
		hosted bool
	}{
		{"credits hub", market, market.ownerKey("bob-app", "client", bob), false},
		{"hosted hub", hosted, hosted.key("mac", "client", nil, 0), true},
	} {
		r := c.e.do("POST", "/v1/models/stub-embed/run", c.key, jpegBytes(t), "Content-Type", "image/jpeg")
		text := string(r.body)
		if r.status != http.StatusPreconditionFailed || !strings.Contains(text, "/v1/sealing/keys") || strings.Contains(text, "hosted mode") != c.hosted {
			t.Errorf("%s: %d %s", c.name, r.status, text)
		}
	}
}
