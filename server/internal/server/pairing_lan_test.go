// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
)

type qrContent struct {
	V          int      `json:"v"`
	Hub        string   `json:"hub"`
	Code       string   `json:"code"`
	Publishers []string `json:"publishers"`
	CertSha256 string   `json:"hubCertSha256"`
}

func createCode(t *testing.T, e *env, host string) (pairingCreated, qrContent) {
	t.Helper()
	r := e.do("POST", "/v1/admin/pairings", adminKey, []byte(`{"name":"phone"}`), "Host", host)
	if r.status != 201 {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	var pc pairingCreated
	var q qrContent
	if json.Unmarshal(r.body, &pc) != nil || json.Unmarshal([]byte(pc.QR), &q) != nil {
		t.Fatalf("answer %s", r.body)
	}
	return pc, q
}

// A default home hub (no publicBase, plain http) puts its pinned LAN listener in the QR, which the app accepts.
func TestPairingQROnPlainLANHub(t *testing.T) {
	pin := strings.Repeat("cd", 32)
	e := newEnv(t, func(c *config.Config) {
		c.PublicBase = ""
		c.LAN.URLs = []string{"wss://192.168.20.20:8443/v1/nodes/connect", "wss://10.0.0.9:8443/v1/nodes/connect"}
		c.LAN.CertSha256 = pin
	})
	// browsing on the hub machine itself: the first LAN endpoint
	pc, q := createCode(t, e, "127.0.0.1:8080")
	if q.Hub != "https://192.168.20.20:8443" || q.CertSha256 != pin || !pc.LAN || pc.Warning != "" || pc.Hub != q.Hub {
		t.Fatalf("loopback page: %+v %+v", pc, q)
	}
	// browsing by one of the LAN addresses: that one
	pc, q = createCode(t, e, "10.0.0.9:8080")
	if q.Hub != "https://10.0.0.9:8443" || q.CertSha256 != pin || !pc.LAN {
		t.Fatalf("lan page: %+v %+v", pc, q)
	}
	// the admin page says why and what else works
	b := login(t, e)
	_, page, _ := b.get("/admin/devices/add")
	st, page, _ := b.post("/admin/devices/add", url.Values{"csrf": {csrfOf(t, page)}, "name": {"tv"}, "ttl": {"15"}})
	// no warning on the pairing card (the Linux or Mac card below may say the hub has no release yet)
	card := page
	if i := strings.Index(card, "Pairing code"); i >= 0 {
		card = card[i:]
		if j := strings.Index(card, "</section>"); j >= 0 {
			card = card[:j]
		}
	}
	if st != 200 || !strings.Contains(page, "https://192.168.20.20:8443") || !strings.Contains(page, pin) ||
		!strings.Contains(page, "Find the hub on this network") || strings.Contains(card, `class="error"`) {
		t.Fatalf("add device page: %d %s", st, page)
	}
}

func TestPairingQRUnchangedWithPublicBase(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.PublicBase = "https://hub.example.org"
		c.LAN.URLs = []string{"wss://192.168.20.20:8443/v1/nodes/connect"}
		c.LAN.CertSha256 = strings.Repeat("cd", 32)
	})
	pc, q := createCode(t, e, "127.0.0.1:8080")
	if q.Hub != "https://hub.example.org" || q.CertSha256 != "" || pc.LAN || pc.Warning != "" {
		t.Fatalf("public base: %+v %+v", pc, q)
	}
}

// Without a LAN listener the QR stays as it was, and the page warns that a phone cannot use it.
func TestPairingQRWarnsWithoutHTTPS(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.PublicBase = "" })
	pc, q := createCode(t, e, "127.0.0.1:8080")
	if q.Hub != "http://127.0.0.1:8080" || pc.LAN || !strings.Contains(pc.Warning, "only this machine can reach") {
		t.Fatalf("loopback: %+v %+v", pc, q)
	}
	pc, _ = createCode(t, e, "192.168.20.20:8080")
	if !strings.Contains(pc.Warning, "pairs only over https") {
		t.Fatalf("http: %+v", pc)
	}
}

func TestPairingWarning(t *testing.T) {
	for base, want := range map[string]string{
		"https://hub.example.org":  "",
		"https://192.168.1.2:8443": "",
		"http://localhost:8080":    "only this machine",
		"https://[::1]:8443":       "only this machine",
		"http://192.168.1.2:8080":  "only over https",
		"http://hub.example.org":   "only over https",
	} {
		got := pairingWarning(base)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("pairingWarning(%q) = %q, want %q", base, got, want)
		}
	}
}
