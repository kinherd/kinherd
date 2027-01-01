// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envMap(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadYAMLAndEnv(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	secret := filepath.Join(dir, "pepper")
	os.WriteFile(secret, []byte("pepper-from-file\n"), 0o600)
	os.WriteFile(p, []byte(`
name: home
listen: ":9000"
trustedProxies: ["10.0.0.0/8", "192.168.1.1"]
openai:
  providers:
    - {name: up, baseURL: "https://api.example.com/v1/", apiKeyEnv: UP_KEY}
  models:
    small: {provider: up, model: gpt-x}
`), 0o600)
	c, err := Load(p, envMap(map[string]string{"AIGW_LISTEN": ":7000", "UP_KEY": "k", "AIGW_KEY_PEPPER_FILE": secret, "METRICS_ADDR": ":9102"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "home" || c.Listen != ":7000" || len(c.TrustedPrefixes) != 2 || c.KeyPepper != "pepper-from-file" || c.MetricsAddr != ":9102" {
		t.Fatalf("bad config %+v", c)
	}
	if c.OpenAI.Providers[0].APIKey != "k" || c.OpenAI.Providers[0].BaseURL != "https://api.example.com/v1" {
		t.Fatalf("provider %+v", c.OpenAI.Providers[0])
	}
}

func TestUnknownKeyAndRanges(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("nmae: typo\n"), 0o600)
	if _, err := Load(p, envMap(nil)); err == nil || !strings.Contains(err.Error(), "nmae") {
		t.Fatalf("want unknown-field error, got %v", err)
	}
	_, err := Load("", envMap(map[string]string{"AIGW_MAX_BODY_MB": "500", "AIGW_TRUSTED_PROXIES": "nope", "AIGW_ADMIN_KEY": "short"}))
	for _, want := range []string{"maxBodyMB", "trustedProxies[0]", "adminKey"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %s in %v", want, err)
		}
	}
}

// Every wrong variable is named in one start, next to the values that are out of range.
func TestAllWrongVariablesAtOnce(t *testing.T) {
	env := map[string]string{"AIGW_HOSTED": "maybe", "AIGW_MAX_BODY_MB": "ten", "AIGW_COOKIE_SECURE": "perhaps", "AIGW_MDNS": "loud",
		"AIGW_MARKETPLACE": "soon", "AIGW_MARKET_MAX_PRICE": "much", "AIGW_OPERATOR_KEYS": "ops", "AIGW_DIRECT_MAX_NODES": "99"}
	_, err := Load("", envMap(env))
	if err == nil {
		t.Fatal("wrong values accepted")
	}
	for k := range env {
		if k == "AIGW_DIRECT_MAX_NODES" {
			k = "direct.maxNodes: must be 1..16 (got 99)"
		}
		if !strings.Contains(err.Error(), k) {
			t.Errorf("%s is missing in:\n%v", k, err)
		}
	}
	if strings.Contains(err.Error(), "maxBodyMB") {
		t.Errorf("one wrong value reported twice:\n%v", err)
	}
}

func TestCloudflarePrefixes(t *testing.T) {
	c, err := Load("", envMap(nil))
	if err != nil || c.TrustCFConnectingIP || c.CloudflareNetworks != nil {
		t.Fatalf("CF-Connecting-IP must be off by default: %v %+v", err, c.CloudflareNetworks)
	}
	c, err = Load("", envMap(map[string]string{"AIGW_TRUST_CF_CONNECTING_IP": "true"}))
	if err != nil || len(c.CloudflareNetworks) < 20 {
		t.Fatalf("default Cloudflare list not loaded: %v %d", err, len(c.CloudflareNetworks))
	}
	c, err = Load("", envMap(map[string]string{"AIGW_TRUST_CF_CONNECTING_IP": "1", "AIGW_CLOUDFLARE_PREFIXES": "198.51.100.0/24"}))
	if err != nil || len(c.CloudflareNetworks) != 1 {
		t.Fatalf("override: %v %v", err, c.CloudflareNetworks)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	c, err := Load("../../config.example.yaml", envMap(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "aigateway-hub" || c.Nodes.MaxInFlight != 2 || c.Timeouts.WriteSec != 95 {
		t.Fatalf("example differs from defaults: %+v", c)
	}
	if d := Default(); c.Nodes != d.Nodes || c.Timeouts != d.Timeouts || c.Audit != d.Audit || c.MaxBodyMB != d.MaxBodyMB {
		t.Fatal("config.example.yaml defaults drifted from Default()")
	}
}

func TestMarketConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.yaml")
	os.WriteFile(p, []byte(`
direct: {ticketUses: 20}
market:
  feePercent: 10
  modelLimits: {clip-l14-336: {min: 0.001, max: 0.5}}
  classFactors: {npu: 0.5}
`), 0o600)
	c, err := Load(p, envMap(map[string]string{"AIGW_MARKET_EUR_PER_KWH": "0.3"}))
	if err != nil {
		t.Fatal(err)
	}
	m := c.Market
	if c.Direct.TicketUses != 20 || m.FeePercent != 10 || m.EurPerKWh != 0.3 || m.ClassFactors["npu"] != 0.5 || m.ClassFactors["gpu"] != 1 || m.HoldGraceSeconds != 120 {
		t.Fatalf("%+v %+v", c.Direct, m)
	}
	if lo, hi := m.Limits("clip-l14-336"); lo != 0.001 || hi != 0.5 {
		t.Fatalf("limits %v %v", lo, hi)
	}
	if lo, hi := m.Limits("other"); lo != 0.0001 || hi != 1 {
		t.Fatalf("default limits %v %v", lo, hi)
	}
	for env, want := range map[string]string{"AIGW_DIRECT_TICKET_USES": "direct.ticketUses", "AIGW_MARKET_FEE_PERCENT": "market.feePercent",
		"AIGW_MARKET_MIN_PRICE": "minPrice"} {
		v := map[string]string{"AIGW_DIRECT_TICKET_USES": "1001", "AIGW_MARKET_FEE_PERCENT": "101", "AIGW_MARKET_MIN_PRICE": "2"}[env]
		if _, err := Load("", envMap(map[string]string{env: v})); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s=%s: %v", env, v, err)
		}
	}
}

// NaN passes every range check (each comparison is false) and infinity those without an upper bound.
func TestNumbersMustBeFinite(t *testing.T) {
	dir := t.TempDir()
	for key, yaml := range map[string]string{
		"market.feePercent":          "market: {feePercent: %s}",
		"market.minPrice":            "market: {minPrice: %s}",
		"market.maxPrice":            "market: {maxPrice: %s}",
		"market.modelLimits[m].min":  "market: {modelLimits: {m: {min: %s}}}",
		"market.modelLimits[m].max":  "market: {modelLimits: {m: {max: %s}}}",
		"market.creditsPerSecond":    "market: {creditsPerSecond: %s}",
		"market.classFactors.npu":    "market: {classFactors: {npu: %s}}",
		"market.classFactors.custom": "market: {classFactors: {custom: %s}}",
		"market.watts.gpu":           "market: {watts: {gpu: %s}}",
		"market.eurPerKWh":           "market: {eurPerKWh: %s}",
		"market.creditsPerEuro":      "market: {creditsPerEuro: %s}",
		"market.maxEarnPerDay":       "market: {maxEarnPerDay: %s}",
	} {
		for _, v := range []string{".nan", ".inf"} {
			p := filepath.Join(dir, "c.yaml")
			os.WriteFile(p, []byte(strings.Replace(yaml, "%s", v, 1)), 0o600)
			if _, err := Load(p, envMap(nil)); err == nil || !strings.Contains(err.Error(), key+": not a finite number") {
				t.Errorf("%s %s: %v", key, v, err)
			}
		}
	}
	if _, err := Load("", envMap(map[string]string{"AIGW_MARKET_FEE_PERCENT": "NaN"})); err == nil || !strings.Contains(err.Error(), "market.feePercent") {
		t.Errorf("AIGW_MARKET_FEE_PERCENT=NaN: %v", err)
	}
}

// A site-only host serves the website alone, so the hub's own address cannot be one.
func TestSiteOnlyHostIsNotThePublicHost(t *testing.T) {
	for base, refused := range map[string]bool{
		"https://hub.example.org":       true,
		"https://HUB.example.org.:8443": true,
		"https://example.org":           false,
		"":                              false,
	} {
		_, err := Load("", envMap(map[string]string{"PUBLIC_BASE": base, "AIGW_SITE_ONLY_HOSTS": "www.example.org, Hub.Example.org"}))
		if got := err != nil && strings.Contains(err.Error(), "web.siteOnlyHosts"); got != refused {
			t.Errorf("publicBase %q: %v", base, err)
		}
	}
}

func TestMarketplaceFlag(t *testing.T) {
	if c, err := Load("", envMap(nil)); err != nil || c.Market.Enabled {
		t.Fatalf("default must be off: %v %v", err, c.Market.Enabled)
	}
	for v, want := range map[string]bool{"on": true, "ON": true, "off": false, "true": true, "0": false} {
		c, err := Load("", envMap(map[string]string{"AIGW_MARKETPLACE": v}))
		if err != nil || c.Market.Enabled != want {
			t.Fatalf("%s: %v %v", v, err, c.Market.Enabled)
		}
	}
	if _, err := Load("", envMap(map[string]string{"AIGW_MARKETPLACE": "maybe"})); err == nil || !strings.Contains(err.Error(), "AIGW_MARKETPLACE") {
		t.Fatalf("bad value accepted: %v", err)
	}
	p := filepath.Join(t.TempDir(), "m.yaml")
	os.WriteFile(p, []byte("market: {enabled: true}\n"), 0o600)
	if c, err := Load(p, envMap(map[string]string{"AIGW_MARKETPLACE": "off"})); err != nil || c.Market.Enabled {
		t.Fatalf("env must override yaml: %v %v", err, c.Market.Enabled)
	}
	if c, err := Load(p, envMap(nil)); err != nil || !c.Market.Enabled {
		t.Fatalf("yaml on: %v %v", err, c.Market.Enabled)
	}
}

func TestGroupsProvisionFlag(t *testing.T) {
	if c, err := Load("", envMap(nil)); err != nil || c.Groups.Provision || !c.Groups.Enabled {
		t.Fatalf("defaults: %v %+v", err, c.Groups)
	}
	if c, err := Load("", envMap(map[string]string{"AIGW_GROUPS_PROVISION": "true"})); err != nil || !c.Groups.Provision {
		t.Fatalf("env on: %v %+v", err, c.Groups)
	}
	p := filepath.Join(t.TempDir(), "g.yaml")
	os.WriteFile(p, []byte("groups: {provision: true}\n"), 0o600)
	if c, err := Load(p, envMap(nil)); err != nil || !c.Groups.Provision {
		t.Fatalf("yaml on: %v %+v", err, c.Groups)
	}
}

func TestAccountsRPID(t *testing.T) {
	cases := []struct {
		publicBase, rpID, want, err string
	}{
		{"https://ai.example.com", "", "", ""},
		{"https://ai.example.com", "ai.example.com", "ai.example.com", ""},
		{"https://ai.example.com", " Example.COM. ", "example.com", ""},
		{"https://hub.home.example.co.uk", "example.co.uk", "example.co.uk", ""},
		{"https://ai.example.com:8443", "example.com", "example.com", ""},
		{"http://localhost:8080", "localhost", "localhost", ""},
		{"https://ai.example.com", "com", "", "public suffix"},
		{"https://hub.example.co.uk", "co.uk", "", "public suffix"},
		{"https://me.github.io", "github.io", "", "public suffix"},
		{"https://ai.example.com", "other.com", "", "nor a parent domain"},
		{"https://ai.example.com", "i.example.com", "", "nor a parent domain"},
		{"https://ai.example.com", "sub.ai.example.com", "", "nor a parent domain"},
		{"https://192.168.1.2", "192.168.1.2", "", "not a domain name"},
		{"https://ai.example.com", "https://example.com", "", "not a domain name"},
		{"", "example.com", "", "needs publicBase"},
	}
	for _, c := range cases {
		cfg, err := Load("", envMap(map[string]string{"AIGW_PUBLIC_BASE": c.publicBase, "AIGW_ACCOUNTS_RP_ID": c.rpID}))
		if c.err == "" {
			if err != nil || cfg.Accounts.RPID != c.want {
				t.Errorf("%s %q: %v %q", c.publicBase, c.rpID, err, cfg.Accounts.RPID)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "accounts.rpID") || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s %q: want %q, got %v", c.publicBase, c.rpID, c.err, err)
		}
	}
}

func TestEventsConfig(t *testing.T) {
	dir := t.TempDir()
	sec := filepath.Join(dir, "hook")
	os.WriteFile(sec, []byte("plain-secret-of-at-least-24-bytes\n"), 0o600)
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("events:\n  retentionDays: 7\n  webhook: {url: \"https://hooks.example.com/a\", secretFile: \""+sec+"\"}\n"), 0o600)
	c, err := Load(p, envMap(nil))
	if err != nil || c.Events.RetentionDays != 7 || c.Events.Webhook.URL != "https://hooks.example.com/a" || string(c.Events.Webhook.Secret) != "plain-secret-of-at-least-24-bytes" {
		t.Fatalf("yaml: %v %+v", err, c.Events)
	}
	c, err = Load("", envMap(map[string]string{"AIGW_EVENTS_WEBHOOK_URL": "https://hooks.example.com/b", "AIGW_EVENTS_WEBHOOK_SECRET_FILE": sec,
		"AIGW_EVENTS_RETENTION_DAYS": "90"}))
	if err != nil || c.Events.RetentionDays != 90 || c.Events.Webhook.URL != "https://hooks.example.com/b" || len(c.Events.Webhook.Secret) == 0 {
		t.Fatalf("env: %v %+v", err, c.Events)
	}
	if c := Default(); c.Events.RetentionDays != 30 || c.Events.Webhook.URL != "" {
		t.Fatalf("defaults %+v", c.Events)
	}
	if _, err := Load("", envMap(map[string]string{"AIGW_EVENTS_RETENTION_DAYS": "0"})); err == nil {
		t.Fatal("retention 0 accepted")
	}
	// http only with the development switch
	if _, err := Load("", envMap(map[string]string{"AIGW_EVENTS_WEBHOOK_URL": "http://127.0.0.1:9/x", "AIGW_EVENTS_WEBHOOK_SECRET_FILE": sec,
		"AIGW_ALERTS_ALLOW_PRIVATE_WEBHOOKS": "true"})); err != nil {
		t.Fatalf("dev switch: %v", err)
	}
}
