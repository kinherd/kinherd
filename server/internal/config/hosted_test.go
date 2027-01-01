// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBrandName(t *testing.T) {
	if c, err := Load("", envMap(nil)); err != nil || c.BrandName != "Kinherd" {
		t.Fatalf("default brand: %v %q", err, c.BrandName)
	}
	c, err := Load("", envMap(map[string]string{"AIGW_HOSTED": "1", "AIGW_BRAND_NAME": " Example Cloud "}))
	if err != nil || c.BrandName != "Example Cloud" {
		t.Fatalf("env brand: %v %q", err, c.BrandName)
	}
	if _, err := Load("", envMap(map[string]string{"AIGW_BRAND_NAME": strings.Repeat("x", 41)})); err == nil {
		t.Fatal("an over-long brand name was accepted")
	}
}

func TestHostedDefaults(t *testing.T) {
	c, err := Load("", envMap(map[string]string{"AIGW_HOSTED": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Hosted || !c.LAN.ListenerOff() || c.LAN.MDNS || c.Market.Enabled || c.Audit.JSONLPath != "" {
		t.Fatalf("hosted defaults: %+v %+v", c.LAN, c.Market.Enabled)
	}
	if c.Audit.RetentionDays != 14 || c.Audit.UsageDays != 396 || c.Audit.AccountEventsDays != 365 {
		t.Fatalf("hosted retention: %+v", c.Audit)
	}
	// Off by default; the environment wins over the file.
	if c, err := Load("", envMap(nil)); err != nil || c.Hosted || c.LAN.ListenerOff() || !c.LAN.MDNS || c.Audit.RetentionDays != 30 {
		t.Fatalf("self-hosted defaults changed: %v %+v", err, c.Audit)
	}
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("hosted: true\naudit:\n  retentionDays: 7\n"), 0o600)
	c, err = Load(p, envMap(nil))
	if err != nil || !c.Hosted || c.Audit.RetentionDays != 7 || !c.LAN.ListenerOff() {
		t.Fatalf("hosted from the file: %v %+v", err, c.Audit)
	}
	if c, err := Load(p, envMap(map[string]string{"AIGW_HOSTED": "false"})); err != nil || c.Hosted {
		t.Fatalf("AIGW_HOSTED=false: %v %v", err, c.Hosted)
	}
	if _, err := Load("", envMap(map[string]string{"AIGW_HOSTED": "maybe"})); err == nil {
		t.Fatal("a bad AIGW_HOSTED was accepted")
	}
}

func TestHostedRefusesIncompatibleSettings(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"AIGW_LAN_LISTEN": ":8443"}, "lan.listen"},
		{map[string]string{"AIGW_LAN_LISTEN": "auto"}, "lan.listen"},
		{map[string]string{"AIGW_MDNS": "on"}, "lan.mdns"},
		{map[string]string{"AIGW_MARKETPLACE": "on"}, "the marketplace needs market.priceTable"},
		{map[string]string{"AIGW_AUDIT_JSONL": "/tmp/a.jsonl"}, "audit.jsonlPath"},
		{map[string]string{"AIGW_AUDIT_RETENTION_DAYS": "0"}, "audit.retentionDays"},
		{map[string]string{"AIGW_USAGE_RETENTION_DAYS": "0"}, "audit.usageDays"},
		{map[string]string{"AIGW_LAN_URLS": "wss://192.168.1.2:8443"}, "lan.urls"},
	} {
		tc.env["AIGW_HOSTED"] = "true"
		_, err := Load("", envMap(tc.env))
		if err == nil || !strings.Contains(err.Error(), "hosted: "+tc.want) {
			t.Errorf("%v: want a hosted %s error, got %v", tc.env, tc.want, err)
		}
	}
	// The credits market (docs/CREDITS.md) is the one market a hosted hub may run: with a price table, sealed only.
	c, err := Load("", envMap(map[string]string{"AIGW_HOSTED": "true", "AIGW_MARKETPLACE": "on", "AIGW_MARKET_PRICE_TABLE": "1"}))
	if err != nil || !c.Market.Enabled || !c.Market.PriceTable {
		t.Fatalf("hosted credits market: %v", err)
	}
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("hosted: true\nopenai:\n  providers:\n    - {name: up, baseURL: \"https://api.example.com/v1\", allowAccounts: true}\n"), 0o600)
	if _, err := Load(p, envMap(nil)); err == nil || !strings.Contains(err.Error(), "allowAccounts") {
		t.Fatalf("provider for accounts: %v", err)
	}
}

func TestAccountsFooterLinks(t *testing.T) {
	c, err := Load("", envMap(map[string]string{"AIGW_ACCOUNTS_FOOTER_LINKS": "Kinherd Cloud=https://kinherd.example, Privacy=https://kinherd.example/privacy.html"}))
	if err != nil || len(c.Accounts.FooterLinks) != 2 || c.Accounts.FooterLinks[1] != (FooterLink{"Privacy", "https://kinherd.example/privacy.html"}) {
		t.Fatalf("valid: %v %+v", err, c.Accounts.FooterLinks)
	}
	for _, bad := range []string{"Privacy=http://insecure.example", "=https://no-label.example", "Home", "A=https://a.example,B=https://b.example,C=https://c.example,D=https://d.example,E=https://e.example,F=https://f.example,G=https://g.example"} {
		if _, err := Load("", envMap(map[string]string{"AIGW_ACCOUNTS_FOOTER_LINKS": bad})); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestAccountsSignupURL(t *testing.T) {
	c, err := Load("", envMap(map[string]string{"AIGW_ACCOUNTS_SIGNUP_URL": " https://cloud.example.com/signup "}))
	if err != nil || c.Accounts.SignupURL != "https://cloud.example.com/signup" {
		t.Fatalf("valid: %v %q", err, c.Accounts.SignupURL)
	}
	if _, err := Load("", envMap(map[string]string{"AIGW_ACCOUNTS_SIGNUP_URL": "http://insecure.example.com"})); err == nil {
		t.Fatal("a plain http sign-up URL was accepted")
	}
}
