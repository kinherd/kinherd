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
	e := newEnv(t, nil)
	_, body, _ := login(t, e).get("/admin/devices/add")
	if !strings.Contains(body, "install.sh | sh") || strings.Contains(body, "POST /v1/nodes/pair") {
		t.Fatalf("add device copy: %s", body)
	}
}
