// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
)

// --publisher on a paired node: fine for a key it trusts, an error with the command for one it does not. The pairing
// stays as it is either way.
func TestPairPublisherOnPairedNode(t *testing.T) {
	p := pairedHome(t, "aaaa000000000001")
	file := filepath.Join(p.Config, "credentials.json")
	before, _ := os.ReadFile(file)
	quiet(t, func() error { return cmdPair([]string{"--publisher", "AAAA000000000001"}) })
	var err error
	captureStdout(t, func() { err = cmdPair([]string{"hub.test", "--publisher", "bbbb000000000002"}) })
	want := "kinherd-node pair https://hub.test --again --publisher aaaa000000000001 --publisher bbbb000000000002"
	if err == nil || !strings.Contains(err.Error(), "key(s) bbbb000000000002 are not trusted") || !strings.Contains(err.Error(), want) ||
		!strings.Contains(err.Error(), "must then approve this machine again") {
		t.Fatalf("untrusted key: %v", err)
	}
	if after, _ := os.ReadFile(file); string(before) != string(after) {
		t.Fatal("the pairing changed")
	}
}

// The command `pair` prints for a new pairing passes the checks a new pairing makes.
func TestPairAgainCommand(t *testing.T) {
	cert := strings.Repeat("ab", 32)
	for want, c := range map[string]config.Credentials{
		"kinherd-node pair http://192.168.1.10:8095 --again": {Hub: "http://192.168.1.10:8095",
			Pin: hub.Pin{Pair: "https://192.168.1.10:8095", Link: "https://192.168.1.10:8095"}},
		"kinherd-node pair https://192.168.1.10:8443 --cert-sha256 " + cert + " --again": {Hub: "https://192.168.1.10:8443",
			Pin: hub.Pin{Pair: "https://192.168.1.10:8443", Link: "https://192.168.1.10:8443", CertSHA256: cert}},
		"kinherd-node pair https://ai.example.org --again": {Hub: "https://192.168.1.10:8443", // found on the LAN
			Pin: hub.Pin{Pair: "https://192.168.1.10:8443", Link: "https://ai.example.org"}},
	} {
		got := pairAgain(&c)
		if got != want {
			t.Errorf("%s\nwant %s", got, want)
		}
		if err := c.Pin.CheckRepoint(strings.Fields(got)[2], c.Pin.CertSHA256); err != nil {
			t.Error(err)
		}
	}
}
