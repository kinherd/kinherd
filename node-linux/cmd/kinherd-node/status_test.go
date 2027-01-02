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
	"kinherd.dev/hub/node-linux/internal/llm"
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

// While only a chat model loads the node serves nothing yet, and the hub's pages say "Waiting until it has started".
func TestStatusOfANodeThatLoads(t *testing.T) {
	p := pairedHome(t)
	for _, c := range []struct {
		serving, loading bool
		want             string
	}{
		{true, true, "Policy:   STARTING — waiting until it has started (the chat model loads) (since "},
		{true, false, "Policy:   SERVING (since "},
		{false, false, "Policy:   PAUSED — user active (since "},
	} {
		st := node.Status{PID: os.Getpid(), UpdatedAt: time.Now(), Loading: c.loading, Policy: guest.Decision{Serving: c.serving, Reason: "user active"}}
		if err := config.WriteJSON(filepath.Join(p.State, "status.json"), st); err != nil {
			t.Fatal(err)
		}
		if out := status(t); !strings.Contains(out, c.want) {
			t.Errorf("lacks %q:\n%s", c.want, out)
		}
	}
}

func TestStatusNamesAKnownPriority(t *testing.T) {
	p := pairedHome(t)
	for prio, end := range map[string]string{"nice 19, io class idle": ", nice 19, io class idle\n", "unknown": "s\n", "": "s\n"} {
		st := node.Status{PID: os.Getpid(), StartedAt: time.Now(), UpdatedAt: time.Now(), Priority: prio}
		if err := config.WriteJSON(filepath.Join(p.State, "status.json"), st); err != nil {
			t.Fatal(err)
		}
		_, line, _ := strings.Cut(status(t), "Node:     pid ")
		if line, _, _ = strings.Cut(line, "Policy:"); !strings.HasSuffix(line, end) {
			t.Errorf("priority %q: %q", prio, line)
		}
	}
}

func TestStatusWarnsAboutSlots(t *testing.T) {
	p := pairedHome(t)
	for _, c := range []struct {
		limit int
		slots []int
		warn  bool
	}{{2, []int{2}, false}, {2, []int{4}, true}, {2, []int{2, 0}, true}, {0, []int{3}, true}, {4, []int{2, 2}, false}} {
		s := config.Defaults()
		s.MaxInFlight = c.limit
		for _, n := range c.slots {
			s.LLM = append(s.LLM, llm.Config{ID: "m", Parallel: n})
		}
		if err := config.SaveSettings(p, s); err != nil {
			t.Fatal(err)
		}
		out := status(t)
		if got := strings.Contains(out, "raise maxInFlight in config.json and nodes.maxInFlight on the hub"); got != c.warn {
			t.Errorf("%+v: warned %v\n%s", c, got, out)
		}
	}
}

// The hub's limit counts while the node runs, not config.json alone.
func TestSlotsWarningInForce(t *testing.T) {
	s := config.Defaults()
	s.MaxInFlight = 4
	s.LLM = []llm.Config{{ID: "m", Parallel: 4}}
	for inForce, warn := range map[int]bool{0: false, 4: false, 2: true} {
		if got := slotsWarning(s, inForce); (got != "") != warn {
			t.Errorf("in force %d: %q", inForce, got)
		}
	}
}

func TestStatusShowsBrokenConfig(t *testing.T) {
	p := pairedHome(t)
	if out := status(t); strings.Contains(out, "Config:") || !strings.Contains(out, "Updates:") {
		t.Fatalf("without config.json:\n%s", out)
	}
	_ = config.WriteSecret(filepath.Join(p.Config, "config.json"), []byte(`{"maxInFlight": 2,}`))
	_, want := config.LoadSettings(p)
	out := status(t)
	if want == nil || !strings.Contains(out, "Config:   error: "+want.Error()) || !strings.Contains(out, "does not start until this is fixed") ||
		!strings.Contains(out, "Node:     not running") || strings.Contains(out, "automatic recipes") {
		t.Fatalf("broken config.json (%v):\n%s", want, out)
	}
}
