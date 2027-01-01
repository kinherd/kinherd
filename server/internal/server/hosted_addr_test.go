// SPDX-License-Identifier: Apache-2.0

package server

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"kinherd.dev/hub/server/internal/config"
	"kinherd.dev/hub/server/internal/fakenode"
	"kinherd.dev/hub/server/internal/protocol"
	"kinherd.dev/hub/server/internal/store"
	"kinherd.dev/hub/server/ticket"
)

// Hosted mode stores shortened client addresses everywhere, also where a row does not come from the request that is
// being answered: direct uses a node reports, moderation, the repair of the trust chain, revocation lists and the waitlist.
func TestHostedStoresShortAddresses(t *testing.T) {
	priv, trusted := publisher(t)
	e := newEnv(t, func(c *config.Config) {
		c.Hosted, c.Audit = true, config.HostedDefaults().Audit
		trusted(c)
	})
	out := make(chan any, 1)
	e.directNode("phone", "", fakenode.Options{Outbox: out, Direct: &protocol.Direct{Endpoints: []string{"https://192.168.100.2:9443"}, CertSha256: certA,
		Subnets: []string{"192.168.100.0/24"}}})
	_, ans := e.route(e.key("app", "client", []string{"*"}, 0), `{"model":"stub-embed","client":{"addrs":["192.168.100.78"]}}`)
	tickets := directNodes(ans)
	if len(tickets) != 1 {
		t.Fatalf("candidates %+v", ans)
	}
	p, _, _, _ := ticket.Parse(ans.Candidates[0].Ticket)
	out <- protocol.DirectUsage{Type: protocol.TypeDirectUse, Items: []protocol.DirectUsageItem{{Jti: p.Jti, Model: "stub-embed", Status: 200, MS: 4, IP: "203.0.113.77"}}}

	b := login(t, e)
	_, page, _ := b.get("/admin/registry")
	if st, body, _ := b.post("/admin/registry/nodes/exclude", url.Values{"csrf": {csrfOf(t, page)}, "node": {"phone"}, "owner": {"1"}}); st != http.StatusSeeOther {
		t.Fatalf("exclude: %d %s", st, body)
	}
	if r := e.do("POST", "/public/v1/waitlist", "", []byte(`{"email":"a@example.org","consent":true}`), "Content-Type", "application/json"); r.status != http.StatusAccepted {
		t.Fatalf("waitlist: %d %s", r.status, r.body)
	}

	if err := e.st.AddTrustUpdate(store.TrustUpdate{Serial: 1, Doc: "{corrupt"}); err != nil {
		t.Fatal(err)
	}
	e.srv.refreshTrust()
	if r := e.do("POST", "/v1/admin/trust/repair", adminKey, []byte(`{"fromSerial":1}`)); r.status != 200 {
		t.Fatalf("repair: %d %s", r.status, r.body)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if r := e.do("POST", "/v1/admin/revocations", adminKey, revDoc(t, priv, 1, now, now.Add(time.Hour), nil, nil)); r.status != 201 {
		t.Fatalf("revocations: %d %s", r.status, r.body)
	}

	got := map[string]string{}
	waitFor(t, "the audit rows", func() bool {
		e.st.Flush()
		rows, _, _ := e.st.AuditPage(100, 0, "", "")
		for _, x := range rows {
			if x.Source == store.SourceDirect {
				got["direct"] = x.IP
			} else if x.Method == "MODERATE" || x.Method == "TRUST-REPAIR" || x.Method == "REVOCATIONS" {
				got[x.Method] = x.IP
			}
		}
		return len(got) == 4
	})
	wl, err := e.st.Waitlist(10)
	if err != nil || len(wl) != 1 {
		t.Fatal(wl, err)
	}
	got["waitlist"] = wl[0].IP
	for what, want := range map[string]string{"direct": "203.0.113.0/24", "MODERATE": "127.0.0.0/24", "TRUST-REPAIR": "127.0.0.0/24",
		"REVOCATIONS": "127.0.0.0/24", "waitlist": "127.0.0.0/24"} {
		if got[what] != want {
			t.Errorf("%s stored %q, want %q", what, got[what], want)
		}
	}
}
