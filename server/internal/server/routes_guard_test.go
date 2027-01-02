// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/auth"
	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/store"
)

// routeKinds are the columns of testdata/routes.txt: every kind of key api() tells apart. The operator key has every
// operator scope, the pending key belongs to a node that waits for approval.
var routeKinds = []string{"none", "client", "node", "pending", "operator", "admin"}

var routePaths = []string{"/v1/nodes/pair", "/v1/nodes/pair/device", "/v1/nodes/pair/device/token", "/v1/estimate",
	"/health", "/metrics", "/v1/models", "/v1/models/", "/v1/models/stub-embed", "/v1/models/stub-embed/run", "/v1/models/none", "/v1/models/none/run",
	"/v1/embed", "/v1/nodes", "/v1/nodes/", "/v1/peers", "/v1/peers/", "/v1/nodes/refresh", "/v1/peers/refresh", "/v1/nodes/register", "/v1/nodes/connect",
	"/v1/nodes/tv/probe", "/v1/nodes/tv/estimate", "/v1/registry", "/v1/registry/", "/v1/registry/devices", "/v1/registry/models", "/v1/registry/results",
	"/v1/registry/probes", "/v1/route", "/v1/sealing/keys", "/v1/listings", "/v1/wallet", "/v1/earnings", "/v1/spend",
	"/v1/credits", "/v1/credits/history", "/v1/credits/daily", "/v1/credits/reports", "/v1/credits/stop", "/v1/teams", "/v1/budget", "/v1/provision/requests",
	"/v1/publishers", "/v1/trust", "/v1/revocations", "/v1/recipes/match", "/v1/packages", "/v1/packages/none/1/manifest.json",
	"/v1/admin/probes", "/v1/admin/events", "/v1/admin/keys", "/v1/admin/none", "/v1/none",
	"/openai/v1/models", "/openai/v1/models/none", "/openai/v1/embeddings", "/openai/v1/chat/completions", "/openai/v1/responses", "/openai/v1/none",
	"/anthropic/v1/models", "/anthropic/v1/messages", "/anthropic/v1/messages/count_tokens", "/anthropic/v1/none"}

// Who may call what: the status (and error code) of every API path for every method and kind of key, without a body.
// A changed cell is a changed permission or answer. When it is meant, copy the new line from the output to the table.
func TestRouteTable(t *testing.T) {
	want, err := os.ReadFile("testdata/routes.txt")
	if err != nil {
		t.Error(err)
	}
	var scopes []string
	for s := range auth.OperatorScopes {
		scopes = append(scopes, s)
	}
	e := newEnv(t, func(c *config.Config) {
		c.OperatorKeys = []config.OperatorKey{{Name: "all", Key: opKey, Scopes: scopes}}
		c.DefaultRatePerMinute = 10000
	})
	e.node("tv", fakenode.Options{})
	fixed := map[string]string{"client": e.key("app", "client", nil, 0), "pending": pairWithCode(t, e, "waiting").NodeToken, "operator": opKey, "admin": adminKey}
	n := 0
	key := func(kind string) string {
		if kind == "node" { // a new one each time: unpair revokes it
			n++
			return e.key(fmt.Sprint("node-", n), store.KindNode, nil, 0)
		}
		return fixed[kind]
	}
	got := []string{"# " + strings.Join(routeKinds, " | ")}
	for _, path := range append(slices.Clone(routePaths), nodeUnpairPath) { // last: it ends the pending node
		for _, method := range []string{"GET", "PUT", "DELETE", "POST"} {
			var cells []string
			for _, kind := range routeKinds {
				from := fmt.Sprintf("198.51.100.%d", len(got)%250) // the pairing endpoints have a limit per address
				r := e.do(method, path, key(kind), nil, "X-Forwarded-For", from)
				cell := fmt.Sprint(r.status)
				if r.status >= 400 {
					cell += " " + errCode(t, r)
				}
				cells = append(cells, cell)
			}
			if len(slices.Compact(slices.Clone(cells))) == 1 {
				cells = cells[:1] // the same for everybody
			}
			got = append(got, method+" "+path+": "+strings.Join(cells, " | "))
		}
	}
	old := strings.Split(strings.TrimSpace(string(want)), "\n")
	for _, l := range old {
		if !slices.Contains(got, l) {
			t.Errorf("was %s", l)
		}
	}
	for _, l := range got {
		if !slices.Contains(old, l) {
			t.Errorf("now %s", l)
		}
	}
}
