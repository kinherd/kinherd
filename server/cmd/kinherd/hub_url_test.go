// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"strings"
	"testing"
)

func TestCheckAdminURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://hub.example":         true,
		"https://192.0.2.10:8443":     true,
		"http://localhost:8080":       true,
		"http://LOCALHOST:8080":       true,
		"http://127.0.0.1:8080":       true,
		"http://127.4.5.6:8080":       true,
		"http://[::1]:8080":           true,
		"http://192.0.2.10:8080":      false,
		"http://hub.example":          false,
		"http://localhost.example:80": false,
		"http://127.0.0.1.example:80": false,
		"ftp://hub.example":           false,
		"hub.example:8080":            false,
		"":                            false,
	} {
		err := checkAdminURL(raw)
		if (err == nil) != ok {
			t.Errorf("checkAdminURL(%q) = %v, want ok=%v", raw, err, ok)
		}
	}
	if err := checkAdminURL("http://192.0.2.10:8080"); err == nil || !strings.Contains(err.Error(), "use https://192.0.2.10:8080") {
		t.Errorf("message must name the fix: %v", err)
	}
}

func TestHubFlagsRefusesPlainHTTPForAdminKey(t *testing.T) {
	t.Setenv("AIGW_ADMIN_KEY", strings.Repeat("k", 40))
	t.Setenv("AIGW_ADMIN_KEY_FILE", "")
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	client := hubFlags(fs)
	if err := fs.Parse([]string{"-hub", "http://192.0.2.10:8080"}); err != nil {
		t.Fatal(err)
	}
	if c, err := client(); err == nil {
		t.Fatalf("plain http to a LAN host accepted: %+v", c.base)
	}
}
