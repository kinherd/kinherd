// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

func TestLANURLs(t *testing.T) {
	got, err := LANURLs([]string{" wss://192.168.20.20:8443 ", "https://hub.lan/", "", "wss://[fd00::1]:8443/v1/nodes/connect"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"wss://192.168.20.20:8443/v1/nodes/connect", "wss://hub.lan/v1/nodes/connect", "wss://[fd00::1]:8443/v1/nodes/connect"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{"ws://192.168.20.20:8080", "http://192.168.20.20:8080", "ftp://x", "wss://u:p@x", "wss://x?a=1", "nope"} {
		if _, err := LANURLs([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := LANURLs([]string{"wss://a", "wss://b", "wss://c", "wss://d", "wss://e"}); err == nil {
		t.Error("5 URLs accepted")
	}
}

func TestLANEnv(t *testing.T) {
	c, err := Load("", envMap(map[string]string{"AIGW_LAN_LISTEN": ":8443", "AIGW_LAN_URLS": "wss://192.168.20.20:8443,wss://hub.lan:8443",
		"AIGW_LAN_CERT_SHA256": strings.Repeat("AB:", 31) + "AB"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.LAN.Listen != ":8443" || len(c.LAN.URLs) != 2 || c.LAN.URLs[1] != "wss://hub.lan:8443/v1/nodes/connect" || c.LAN.CertSha256 != strings.Repeat("ab", 32) {
		t.Fatalf("lan %+v", c.LAN)
	}
	for _, env := range []map[string]string{
		{"AIGW_LAN_URLS": "ws://192.168.20.20:8080"}, // the token would cross the LAN in clear
		{"AIGW_LAN_LISTEN": "8443"},                  // not host:port
		{"AIGW_MDNS": "maybe"},
		{"AIGW_LAN_URLS": "wss://x", "AIGW_LAN_CERT_SHA256": "abc"},
		{"AIGW_LAN_URLS": "wss://x", "AIGW_LAN_TLS_CERT": "/c.pem"},
	} {
		if _, err := Load("", envMap(env)); err == nil || !strings.Contains(strings.ToLower(err.Error()), "lan") && !strings.Contains(err.Error(), "MDNS") {
			t.Errorf("%v: err %v", env, err)
		}
	}
}

func TestLANZeroConfigDefaults(t *testing.T) {
	c, err := Load("", envMap(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !c.LAN.ListenAuto() || c.LAN.ListenerOff() || !c.LAN.MDNS || len(c.LAN.URLs) != 0 {
		t.Fatalf("defaults: %+v", c.LAN)
	}
	c, err = Load("", envMap(map[string]string{"AIGW_LAN_LISTEN": "off", "AIGW_MDNS": "off", "AIGW_HOST_ADDRS": "192.168.1.10, nas.lan:9443", "AIGW_HOST_NAME": "deploy"}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.LAN.ListenerOff() || c.LAN.ListenAuto() || c.LAN.MDNS || c.LAN.HostName != "deploy" || strings.Join(c.LAN.HostAddrs, "|") != "192.168.1.10|nas.lan:9443" {
		t.Fatalf("overrides: %+v", c.LAN)
	}
	c, err = Load("", envMap(map[string]string{"AIGW_LAN_LISTEN": ":9443"}))
	if err != nil || c.LAN.ListenAuto() || c.LAN.ListenerOff() {
		t.Fatalf("fixed: %+v %v", c.LAN, err)
	}
}
