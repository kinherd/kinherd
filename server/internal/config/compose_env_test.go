// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// hubEnv is every environment variable Load reads with default settings.
func hubEnv(t *testing.T) map[string]bool {
	t.Helper()
	read := map[string]bool{}
	if _, err := Load("", func(k string) string { read[k] = true; return "" }); err != nil {
		t.Fatal(err)
	}
	return read
}

// composeOnly are variables the compose files themselves use (ports, image, network), not hub settings.
var composeOnly = map[string]bool{
	"AIGW_IMAGE": true, "AIGW_HTTP_PUBLISH": true, "AIGW_SUBNET": true, "AIGW_GATEWAY": true, "AIGW_LAN_PUBLISH": true,
}

var envVarRe = regexp.MustCompile(`\b((?:AIGW|PUBLIC|METRICS)_[A-Z0-9_]+)`)

// The compose files pass the whole .env to the hub, so a setting from the configuration reference that is not on
// their fixed list (AIGW_ADMIN_ALLOW_FROM, the webhook, accounts ...) still reaches it; and every variable they or
// .env.example name is one the hub reads, or one the compose files use themselves.
func TestComposeFilesPassEverySetting(t *testing.T) {
	read := hubEnv(t)
	for _, dir := range []string{"../../../deploy", "../.."} {
		compose, err := os.ReadFile(dir + "/docker-compose.yml")
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`(?m)^    env_file:\s*\.env\s*$`).Match(compose) {
			t.Errorf("%s/docker-compose.yml: the hub service has no `env_file: .env`; settings in .env that are not listed under environment: are ignored", dir)
		}
		example, err := os.ReadFile(dir + "/.env.example")
		if err != nil {
			t.Fatal(err)
		}
		for name, b := range map[string][]byte{"docker-compose.yml": compose, ".env.example": example} {
			for _, m := range envVarRe.FindAllStringSubmatch(string(b), -1) {
				v := m[1]
				if !read[v] && !composeOnly[v] && !strings.HasSuffix(v, "_") {
					t.Errorf("%s/%s names %s, which the hub does not read", dir, name, v)
				}
			}
		}
	}
	for _, v := range []string{"AIGW_ADMIN_ALLOW_FROM", "AIGW_TRUSTED_PROXIES", "AIGW_KEY_PEPPER_FILE"} {
		if !read[v] {
			t.Errorf("Load does not read %s", v)
		}
	}
}
