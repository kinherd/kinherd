// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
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
	"kinherd.dev/hub/node-linux/internal/setup"
)

func TestHubArgAndPairedWith(t *testing.T) {
	for in, want := range map[string]string{"": "", "ai.example.org": "https://ai.example.org", "192.168.1.10:8443": "https://192.168.1.10:8443",
		"http://192.168.1.10:8080": "http://192.168.1.10:8080", "https://ai.example.org/": "https://ai.example.org/"} {
		if got := hubArg(in); got != want {
			t.Errorf("hubArg(%q) = %q, want %q", in, got, want)
		}
	}
	c := &config.Credentials{Hub: "https://192.168.1.10:8443", WSURL: "wss://ai.example.org/v1/nodes/connect",
		Pin: hub.Pin{Pair: "https://192.168.1.10:8443", Link: "https://ai.example.org"}}
	if !pairedWith(c, "https://ai.example.org") || !pairedWith(c, "https://192.168.1.10:8443/") || pairedWith(c, "https://other.example.org") || pairedWith(c, "nonsense") {
		t.Fatal("pairedWith")
	}
}

func TestPick(t *testing.T) {
	found := []setup.Candidate{{Path: "a"}, {Path: "b"}, {Path: "c"}}
	cases := map[string]string{"": "b", "n": "", "none": "", "1": "a", "3, 1 3": "c a"}
	for in, want := range cases {
		got, err := pick(found, in, 2)
		if err != nil {
			t.Fatal(in, err)
		}
		var names []string
		for _, c := range got {
			names = append(names, c.Path)
		}
		if strings.Join(names, " ") != want {
			t.Errorf("pick(%q) = %v, want %s", in, names, want)
		}
	}
	if got, _ := pick(found, "", 0); got != nil {
		t.Fatal("Enter without a default adds nothing")
	}
	if _, err := pick(found, "4", 0); err == nil {
		t.Fatal("out of range accepted")
	}
}

// up twice with --yes: the first adds the model that fits, the second changes nothing.
func TestUpIsIdempotent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AIGW_NODE_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("LLAMA_CACHE", "")
	t.Setenv("HF_HOME", "")
	t.Setenv("HF_HUB_CACHE", "")
	p := paths()
	if err := config.SaveCredentials(p, &config.Credentials{Hub: "https://hub.test", WSURL: "wss://hub.test/v1/nodes/connect", HubName: "hub", NodeName: "box", Token: "t"}); err != nil {
		t.Fatal(err)
	}
	user := `{"policy":{"requireAC":true,"requireIdle":true,"idleMinutes":45,"maxOtherCPUPercent":25,"maxTempC":90,"checkSeconds":2}}`
	_ = config.WriteSecret(filepath.Join(p.Config, "config.json"), []byte(user))
	model := filepath.Join(p.Data, "gguf", "Tiny-Chat-Q4_K_M.gguf")
	_ = os.MkdirAll(filepath.Dir(model), 0o700)
	f, _ := os.Create(model)
	_ = f.Truncate(setup.MinModelBytes + 1)
	f.Close()
	bin := filepath.Join(home, "llama-server")
	_ = os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)

	quiet(t, func() error { return cmdUp([]string{"--yes", "--llama-server", bin, "--no-service", "--no-wait"}) })
	s, err := config.LoadSettings(p)
	if err != nil || len(s.LLM) != 1 || s.LLM[0].ID != "tiny-chat-q4_k_m" || s.LLM[0].Binary != bin || s.LLM[0].Model != model || s.Policy.IdleMinutes != 45 {
		t.Fatalf("after up: %+v %v", s, err)
	}
	first, _ := os.ReadFile(filepath.Join(p.Config, "config.json"))
	quiet(t, func() error { return cmdUp([]string{"--yes", "--llama-server", bin, "--no-service", "--no-wait"}) })
	quiet(t, func() error {
		return cmdUp([]string{"--model", model, "--llama-server", bin, "--no-service", "--no-wait"})
	})
	again, _ := os.ReadFile(filepath.Join(p.Config, "config.json"))
	if string(first) != string(again) {
		t.Fatalf("second up changed config.json:\n%s\n%s", first, again)
	}
	if b, _ := filepath.Glob(filepath.Join(p.Config, "config.json.bak-*")); len(b) != 1 {
		t.Fatalf("backups %v, want exactly the one from the first change", b)
	}
}

// However up finds the node not started or out of date, it names one command, and what its option does for a first start.
func TestUpNamesTheCommandToStartTheNode(t *testing.T) {
	p := pairedHome(t)
	t.Setenv("PATH", "") // no service manager
	if err := os.MkdirAll(p.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	up := func(args ...string) string {
		t.Helper()
		return captureStdout(t, func() {
			if err := cmdUp(args); err != nil {
				t.Errorf("up %v: %v", args, err)
			}
		})
	}
	const command, does = "kinherd-node run --always", "with --always it also answers on battery and while the computer is in use"
	check := func(out, begins string, first bool) {
		t.Helper()
		if !strings.Contains(out, begins) || !strings.Contains(out, command) || strings.Contains(out, does) != first ||
			strings.Count(out, "kinherd-node run") != strings.Count(out, command) {
			t.Errorf("want %q with %q: %s", begins, command, out)
		}
	}
	check(up("--no-wait"), "the node is not started as a service", true)
	check(up("--no-service"), "the node is not running", true)
	check(fmt.Sprint(cmdInstall(nil)), "run the node yourself", true)

	model, bin := filepath.Join(p.Data, "a.gguf"), filepath.Join(p.Data, "llama-server")
	if err := errors.Join(os.MkdirAll(p.Data, 0o700), os.WriteFile(model, []byte("x"), 0o600), os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755),
		config.WriteJSON(filepath.Join(p.State, "status.json"), node.Status{PID: os.Getpid(), UpdatedAt: time.Now(), StartedAt: time.Now()})); err != nil {
		t.Fatal(err)
	}
	check(up("--model", model, "--llama-server", bin, "--no-service"), "The running node does not know a yet", false)
}

func TestUpNeedsPairingAndPairIsIdempotent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AIGW_NODE_HOME", home)
	if err := cmdUp([]string{"--no-service", "--no-wait"}); err == nil || !strings.Contains(err.Error(), "pair") {
		t.Fatalf("up before pairing: %v", err)
	}
	p := paths()
	creds := &config.Credentials{Hub: "https://hub.test", WSURL: "wss://hub.test/v1/nodes/connect", HubName: "hub", NodeName: "box", Token: "secret"}
	_ = config.SaveCredentials(p, creds)
	before, _ := os.ReadFile(filepath.Join(p.Config, "credentials.json"))
	// no network: an existing pairing with that hub (or with no hub named) is kept
	for _, args := range [][]string{{}, {"hub.test"}, {"https://hub.test", "--name", "x"}, {"--hub", "https://hub.test"}} {
		quiet(t, func() error { return cmdPair(args) })
	}
	after, _ := os.ReadFile(filepath.Join(p.Config, "credentials.json"))
	if string(before) != string(after) {
		t.Fatal("pair changed the credentials")
	}
}

func TestChooseModelsExplicit(t *testing.T) {
	dir := t.TempDir()
	m := filepath.Join(dir, "a.gguf")
	_ = os.WriteFile(m, []byte("x"), 0o600)
	txt := filepath.Join(dir, "a.txt")
	_ = os.WriteFile(txt, []byte("x"), 0o600)
	mach := setup.Machine{RAMMB: 8192}
	got, err := chooseModels(os.Stdin, io.Discard, setup.Env{}, mach, nil, []string{m}, false)
	if err != nil || len(got) != 1 || got[0].Path != m {
		t.Fatalf("%v %v", got, err)
	}
	got, err = chooseModels(os.Stdin, io.Discard, setup.Env{}, mach, []llm.Config{{ID: "a", Model: m}}, []string{m}, false)
	if err != nil || len(got) != 0 {
		t.Fatalf("an already configured file was chosen again: %v %v", got, err)
	}
	if _, err := chooseModels(os.Stdin, io.Discard, setup.Env{}, mach, nil, []string{txt}, false); err == nil {
		t.Fatal("a non-gguf file was accepted")
	}
	if _, err := chooseModels(os.Stdin, io.Discard, setup.Env{}, mach, nil, []string{filepath.Join(dir, "missing.gguf")}, false); err == nil {
		t.Fatal("a missing file was accepted")
	}
}

func TestMemoryWarning(t *testing.T) {
	m := setup.Machine{RAMMB: 16384}
	a, b := llm.Config{ID: "a", MemoryMB: 5000}, llm.Config{ID: "b", MemoryMB: 3192}
	if w := memoryWarning(m, []llm.Config{a, b}); w != "" {
		t.Errorf("exactly half: %s", w)
	}
	b.MemoryMB++
	if w := memoryWarning(m, []llm.Config{a, b}); !strings.Contains(w, "2 configured chat models need about 8193 MB") || !strings.Contains(w, "16384 MB") {
		t.Errorf("over half: %q", w)
	}
	if w := memoryWarning(m, []llm.Config{{ID: "big", MemoryMB: 9000}}); w != "" {
		t.Errorf("one model: %s", w)
	}
	if w := memoryWarning(setup.Machine{}, []llm.Config{a, b}); w != "" {
		t.Errorf("unknown RAM: %s", w)
	}
}

// `up` says so when the models already configured need too much together.
func TestUpWarnsAboutMemory(t *testing.T) {
	p := pairedHome(t)
	s := config.Defaults()
	for _, id := range []string{"a", "b"} {
		s.LLM = append(s.LLM, llm.Config{ID: id, Model: "/m/" + id + ".gguf", MemoryMB: 1 << 23})
	}
	if err := config.SaveSettings(p, s); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = cmdUp([]string{"--yes", "--no-service", "--no-wait"}) })
	if err != nil || !strings.Contains(out, "warning: the 2 configured chat models need about") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// A node that runs since before a chat model came into config.json never loads it: `up` says so and does not wait.
func TestUpAsksForARestart(t *testing.T) {
	p := pairedHome(t)
	s := config.Defaults()
	s.LLM = []llm.Config{{ID: "old", Model: "/m/old.gguf"}, {ID: "new", Model: "/m/new.gguf"}}
	if err := config.SaveSettings(p, s); err != nil {
		t.Fatal(err)
	}
	st := node.Status{PID: os.Getppid(), Version: Version, StartedAt: time.Now().Add(-time.Hour), UpdatedAt: time.Now(), Link: hub.LinkStatus{State: hub.StateConnected},
		Policy: guest.Decision{Serving: true, Reason: "serving"}, LLM: []llm.Status{{ID: "old", State: llm.StateLoaded}}}
	up := func() (string, error) {
		if err := config.WriteJSON(filepath.Join(p.State, "status.json"), st); err != nil {
			t.Fatal(err)
		}
		var err error
		out := captureStdout(t, func() { err = cmdUp([]string{"--yes", "--no-service", "--timeout", "1s"}) })
		return out, err
	}
	if out, err := up(); err != nil || !strings.Contains(out, "does not know new yet") || strings.Contains(out, "waiting for") {
		t.Fatalf("%v\n%s", err, out)
	}
	st.LLM = append(st.LLM, llm.Status{ID: "new", State: llm.StateLoaded}) // after the restart
	if out, err := up(); err != nil || strings.Contains(out, "does not know") || !strings.Contains(out, "Serving: new (chat), old (chat)") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// quiet runs f with stdout discarded and fails the test on an error.
func quiet(t *testing.T, f func() error) {
	t.Helper()
	old := os.Stdout
	null, _ := os.Open(os.DevNull)
	if os.Getenv("UPTEST_VERBOSE") == "" {
		os.Stdout = null
	}
	err := f()
	os.Stdout = old
	null.Close()
	if err != nil {
		t.Fatal(err)
	}
}
