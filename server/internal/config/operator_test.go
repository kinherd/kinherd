// SPDX-License-Identifier: Apache-2.0

package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// events.webhook.allowPrivate admits an http URL on a private address for the events webhook alone; the alert
// webhooks keep their SSRF guard.
func TestEventsWebhookAllowPrivate(t *testing.T) {
	dir := t.TempDir()
	sec := filepath.Join(dir, "hook")
	os.WriteFile(sec, []byte("plain-secret-of-at-least-24-bytes\n"), 0o600)
	env := map[string]string{"AIGW_EVENTS_WEBHOOK_URL": "http://10.20.0.5:8096/hook", "AIGW_EVENTS_WEBHOOK_SECRET_FILE": sec}
	if _, err := Load("", envMap(env)); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("http without a switch: %v", err)
	}
	env["AIGW_EVENTS_WEBHOOK_ALLOW_PRIVATE"] = "true"
	c, err := Load("", envMap(env))
	if err != nil || !c.Events.Webhook.AllowPrivate || c.Alerts.AllowPrivateWebhooks {
		t.Fatalf("events switch: %v %+v %+v", err, c.Events.Webhook, c.Alerts)
	}
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("events:\n  webhook: {url: \"http://billing:8096/hook\", allowPrivate: true, secretFile: \""+sec+"\"}\n"), 0o600)
	if c, err := Load(p, envMap(nil)); err != nil || !c.Events.Webhook.AllowPrivate || c.Alerts.AllowPrivateWebhooks {
		t.Fatalf("yaml: %v %+v", err, c.Events.Webhook)
	}
}

func TestAdminAllowFrom(t *testing.T) {
	c, err := Load("", envMap(map[string]string{"AIGW_ADMIN_ALLOW_FROM": "10.231.3.0/28, 192.0.2.7"}))
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Prefix{netip.MustParsePrefix("10.231.3.0/28"), netip.MustParsePrefix("192.0.2.7/32")}
	if len(c.Admin.AllowPrefixes) != 2 || c.Admin.AllowPrefixes[0] != want[0] || c.Admin.AllowPrefixes[1] != want[1] {
		t.Fatalf("prefixes %v", c.Admin.AllowPrefixes)
	}
	if _, err := Load("", envMap(map[string]string{"AIGW_ADMIN_ALLOW_FROM": "10.0.0.0/33"})); err == nil || !strings.Contains(err.Error(), "admin.allowFrom") {
		t.Fatalf("bad prefix: %v", err)
	}
	if c := Default(); len(c.Admin.AllowFrom) != 0 {
		t.Fatalf("default %v", c.Admin.AllowFrom)
	}
}

func TestOperatorKeys(t *testing.T) {
	dir := t.TempDir()
	write := func(name, v string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(v+"\n"), 0o600)
		return p
	}
	k1 := write("k1", strings.Repeat("a", 40))
	k2 := write("k2", strings.Repeat("b", 40))
	short := write("short", "too-short")
	admin := strings.Repeat("c", 40)
	adm := write("adm", admin)
	c, err := Load("", envMap(map[string]string{"AIGW_ADMIN_KEY": admin,
		"AIGW_OPERATOR_KEYS": "signup=accounts:invites+events:read@" + k1 + ", billing=usage:read@" + k2}))
	if err != nil || len(c.OperatorKeys) != 2 || c.OperatorKeys[0].Name != "signup" || len(c.OperatorKeys[0].Scopes) != 2 ||
		c.OperatorKeys[0].Scopes[1] != "events:read" || c.OperatorKeys[1].Key != strings.Repeat("b", 40) {
		t.Fatalf("env: %v %+v", err, c.OperatorKeys)
	}
	if _, err := Load("", envMap(map[string]string{"AIGW_OPERATOR_KEYS": "signup:events:read:" + k1})); err == nil {
		t.Fatal("malformed entry accepted")
	}
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("operatorKeys:\n  - {name: signup, keyFile: \""+k1+"\", scopes: [accounts:invites, events:read]}\n  - {name: billing, keyFile: \""+k2+"\", scopes: [usage:read]}\n"), 0o600)
	c, err = Load(p, envMap(map[string]string{"AIGW_ADMIN_KEY": admin}))
	if err != nil || len(c.OperatorKeys) != 2 || c.OperatorKeys[0].Key != strings.Repeat("a", 40) || c.OperatorKeys[1].Scopes[0] != "usage:read" {
		t.Fatalf("yaml: %v %+v", err, c.OperatorKeys)
	}
	for name, yaml := range map[string]string{
		"unknown scope": "{name: x, keyFile: \"" + k1 + "\", scopes: [keys:write]}",
		"no scope":      "{name: x, keyFile: \"" + k1 + "\", scopes: []}",
		"short key":     "{name: x, keyFile: \"" + short + "\", scopes: [events:read]}",
		"admin key":     "{name: x, keyFile: \"" + adm + "\", scopes: [events:read]}",
		"no file":       "{name: x, keyFile: \"" + filepath.Join(dir, "none") + "\", scopes: [events:read]}",
		"bad name":      "{name: X_Y, keyFile: \"" + k1 + "\", scopes: [events:read]}",
	} {
		os.WriteFile(p, []byte("operatorKeys:\n  - "+yaml+"\n"), 0o600)
		if _, err := Load(p, envMap(map[string]string{"AIGW_ADMIN_KEY": admin})); err == nil || !strings.Contains(err.Error(), "operatorKeys") {
			t.Errorf("%s: %v", name, err)
		}
	}
	os.WriteFile(p, []byte("operatorKeys:\n  - {name: a, keyFile: \""+k1+"\", scopes: [events:read]}\n  - {name: b, keyFile: \""+k1+"\", scopes: [events:read]}\n"), 0o600)
	if _, err := Load(p, envMap(nil)); err == nil || !strings.Contains(err.Error(), "another operator key") {
		t.Errorf("shared key: %v", err)
	}
}
