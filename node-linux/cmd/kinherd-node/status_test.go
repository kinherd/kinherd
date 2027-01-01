// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/guest"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/trust"
)

// pairedHome is a throw-away node home with a pairing.
func pairedHome(t *testing.T, keys ...string) config.Paths {
	t.Helper()
	home := t.TempDir()
	t.Setenv("AIGW_NODE_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	p := paths()
	c := &config.Credentials{Hub: "https://hub.test", WSURL: "wss://hub.test/v1/nodes/connect", HubName: "hub", NodeName: "box", Token: "t",
		Pin: hub.Pin{Pair: "https://hub.test", Link: "https://hub.test"}}
	for _, k := range keys {
		c.Publishers = append(c.Publishers, trust.Key{KeyID: k})
	}
	if err := config.SaveCredentials(p, c); err != nil {
		t.Fatal(err)
	}
	return p
}

func status(t *testing.T) string {
	t.Helper()
	return captureStdout(t, func() {
		if err := cmdStatus(nil); err != nil {
			t.Errorf("status: %v", err)
		}
	})
}

func TestStatusSaysCPUIsNotVisible(t *testing.T) {
	p := pairedHome(t)
	for _, hidden := range []bool{true, false} {
		st := node.Status{PID: os.Getpid(), UpdatedAt: time.Now(), Policy: guest.Decision{Serving: true, Reason: "serving", CPUHidden: hidden}}
		if err := config.WriteJSON(filepath.Join(p.State, "status.json"), st); err != nil {
			t.Fatal(err)
		}
		if out := status(t); strings.Contains(out, "CPU load is not visible on this system") != hidden {
			t.Errorf("hidden %v:\n%s", hidden, out)
		}
	}
}
