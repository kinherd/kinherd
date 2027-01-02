// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/config"
)

// The approval link a node prints (/admin/pair?code=...) shows the request with Approve and Deny, no second lookup.
func TestAdminPairLinkLooksUpCode(t *testing.T) {
	e := newEnv(t, nil)
	d := startDevice(t, e)
	b := login(t, e)
	st, body, _ := b.get("/admin/pair?code=" + d.UserCode)
	if st != 200 || !strings.Contains(body, "/approve") || !strings.Contains(body, d.UserCode[:4]+"-"+d.UserCode[4:]) {
		t.Fatalf("pair link: %d %s", st, body)
	}
	if strings.Contains(body, "<dt>RAM</dt>") {
		t.Fatalf("empty RAM row shown")
	}
	if st, body, _ := b.get("/admin/pair?code=ZZZZZZZZ"); st != 404 || !strings.Contains(body, "No pending request") {
		t.Fatalf("unknown code: %d", st)
	}
}

// Admin shell: skip link, labelled landmarks, and no marketplace pages while the marketplace is off.
func TestAdminShellNavigation(t *testing.T) {
	e := newEnv(t, nil)
	b := login(t, e)
	_, body, _ := b.get("/admin/nodes")
	for _, want := range []string{`href="#main"`, `<main id="main">`, `aria-label="Admin sections"`, "/admin/devices/add"} {
		if !strings.Contains(body, want) {
			t.Errorf("admin page lacks %q", want)
		}
	}
	for _, gone := range []string{"/admin/earnings", "/admin/wallet", "/admin/owners", "/admin/prices"} {
		if strings.Contains(body, `href="`+gone+`"`) {
			t.Errorf("marketplace link %s shown while the marketplace is off", gone)
		}
	}
	on := newEnv(t, func(c *config.Config) { c.Market.Enabled = true })
	_, body, _ = login(t, on).get("/admin/nodes")
	if !strings.Contains(body, `href="/admin/earnings"`) {
		t.Errorf("marketplace links missing with the marketplace on")
	}
}

func TestAdminAddDeviceSteps(t *testing.T) {
	pin := strings.Repeat("cd", 32)
	for _, c := range []struct {
		name      string
		base      string
		lan, mdns bool
		release   bool
		noMac     bool // the release has no node for the Mac
		want, not []string
	}{
		{"no release", "https://ai.example.org", false, false, false, false, []string{"no release to hand out", "kinherd-node pair https://ai.example.org", "has none to download"}, []string{"install.sh", "releases/latest"}},
		{"release", "https://ai.example.org", false, false, true, false, []string{"curl -fsSL https://ai.example.org/install.sh | sh<", `href="/downloads/latest/app-litert2-release.apk"`},
			[]string{"only on the hub", "no release", "-fsSLk"}},
		{"home network", "", true, true, true, false, []string{"Terminal</strong> and run:\n      <pre class=\"cmd\"><code>curl -fsSLk https://192.168.20.20:8443/install.sh | sh -s -- --cert-sha256 " + pin, "Installs version 0.1.0", "by themselves", "--fingerprint", "connects to <code>https://192.168.20.20:8443<"}, []string{"works only on the hub", "kinherd-node pair http", "Build the node"}},
		{"home network without mDNS", "", true, false, true, true, []string{"kinherd-node pair https://192.168.20.20:8443 --cert-sha256 " + pin + "\n"}, []string{"by themselves", "--fingerprint", "leave the address out"}},
		{"home network, no release", "", true, true, false, false, []string{"<code>kinherd-node pair https://192.168.20.20:8443 --cert-sha256 " + pin + "</code>"}, []string{"kinherd-node pair http://"}},
		{"this computer only", "", false, false, true, false, []string{"This line works only on the hub"}, []string{"-fsSLk"}},
	} {
		e, priv := releaseEnv(t, func(cfg *config.Config) {
			cfg.PublicBase, cfg.LAN.MDNS = c.base, c.mdns
			if c.lan {
				cfg.LAN.URLs, cfg.LAN.CertSha256 = []string{"wss://192.168.20.20:8443/v1/nodes/connect"}, pin
			}
		})
		if c.release {
			var without []string
			if c.noMac {
				without = []string{macNode}
			}
			if r := e.do("POST", "/v1/admin/releases/node-v0.1.0", adminKey, releaseTar(t, priv, "node-v0.1.0", "0.1.0", false, without...)); r.status != 201 {
				t.Fatalf("upload: %d %s", r.status, r.body)
			}
		}
		_, body, _ := login(t, e).get("/admin/devices/add")
		for _, want := range append(c.want, "Add a Linux computer", "Add a Mac", "kinherd-node up") {
			if !strings.Contains(body, want) {
				t.Errorf("%s: lacks %q", c.name, want)
			}
		}
		for _, not := range append(c.not, "POST /v1/nodes/pair", "Linux or Mac") {
			if strings.Contains(body, not) {
				t.Errorf("%s: shows %q", c.name, not)
			}
		}
	}
}
