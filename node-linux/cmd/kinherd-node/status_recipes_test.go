// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// status prints the recipe setting the node uses: "autoApplyRecipes": false in config.json wins over keys
// verified at pairing.
func TestStatusShowsEffectiveAutoRecipes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AIGW_NODE_HOME", home)
	p := paths()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	creds := config.Credentials{Hub: "https://hub.example", HubName: "hub", NodeName: "n1", WSURL: "wss://hub.example/v1/nodes/connect",
		Token: "t", KeysVerified: true, PairedAt: "2026-01-01T00:00:00Z", Publishers: []trust.Key{{PublicKey: base64.StdEncoding.EncodeToString(pub)}}}
	b, _ := json.Marshal(creds)
	if err := os.MkdirAll(p.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.Config, "credentials.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	off := false
	if err := config.SaveSettings(p, config.Settings{AutoApplyRecipes: &off}); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if err := cmdStatus(nil); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "1 publisher key(s)") || !strings.Contains(out, "automatic recipes false") {
		t.Fatalf("status with autoApplyRecipes=false:\n%s", out)
	}
}

func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() { var b bytes.Buffer; _, _ = io.Copy(&b, r); done <- b.String() }()
	defer func() { os.Stdout = old }()
	f()
	w.Close()
	os.Stdout = old
	return <-done
}
