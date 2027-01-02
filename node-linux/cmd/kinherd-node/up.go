// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/probe"
	"kinherd.dev/hub/node-linux/internal/setup"
)

// runByHand is how to start a node without the service, and what its option does (see cmdRun).
const runByHand = "kinherd-node run --always (with --always it also answers on battery and while the computer is in use)"

// cmdUp is the third of the three setup commands (pair, install, up): it adds chat models it finds (llama-server
// and GGUF files) to config.json, backing the file up first, makes sure the service runs the new configuration,
// and waits until the hub has the node online, then prints what it serves.
func cmdUp(args []string) error {
	fs := flag.NewFlagSet("up", flag.ExitOnError)
	yes := fs.Bool("yes", false, "no questions: add the largest GGUF model that fits this machine's RAM (only when no chat model is configured yet)")
	var models multi
	fs.Var(&models, "model", "add this GGUF file as a chat model (repeatable; implies no questions)")
	server := fs.String("llama-server", "", "the llama-server executable (default: found on $PATH or in the usual places)")
	noService := fs.Bool("no-service", false, "change config.json only; do not install, start or restart the service")
	noWait := fs.Bool("no-wait", false, "do not wait for the node to come online")
	timeout := fs.Duration("timeout", 5*time.Minute, "how long to wait for the node to come online and load its chat models")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (a model file goes after --model)", fs.Arg(0))
	}

	p := paths()
	creds, err := config.LoadCredentials(p)
	if err != nil {
		return err
	}
	if creds == nil {
		return errors.New("not paired yet: run `kinherd-node pair [HUB]` first, then `kinherd-node install`")
	}
	set, err := config.LoadSettings(p)
	if err != nil {
		return err
	}
	for _, c := range set.LLM {
		if err := c.Check(); err != nil {
			return fmt.Errorf("config.json: %w (fix it before `kinherd-node up` adds anything)", err)
		}
	}
	home, _ := os.UserHomeDir()
	env := setup.LiveEnv(home, p.Data, goruntime.GOOS)
	facts := probe.DeviceFacts(collect(context.Background(), p, set, 0), []string{"cpu"})
	m := setup.Machine{RAMMB: machineRAMMB(int(facts.RAMMB)), GOOS: goruntime.GOOS, GOARCH: goruntime.GOARCH}

	chosen, err := chooseModels(os.Stdin, os.Stdout, env, m, set.LLM, models, *yes)
	if err != nil {
		return err
	}
	var added []llm.Config
	if len(chosen) > 0 {
		bin := *server
		if bin == "" {
			bin = env.FindLlamaServer()
		}
		if bin == "" {
			return errors.New("llama-server not found (looked on $PATH and in " + strings.Join(env.LlamaServerCandidates(), ", ") + "); " + llamaHint() + ", or pass --llama-server PATH")
		}
		if a, err := filepath.Abs(bin); err == nil {
			bin = a
		}
		taken := map[string]bool{}
		for _, c := range set.LLM {
			taken[c.ID] = true
		}
		var proposals []llm.Config
		for _, c := range chosen {
			cfg := m.Propose(c, bin, taken)
			taken[cfg.ID] = true
			fmt.Printf("hashing %s and llama-server to pin them (docs/LLM.md, \"Pinning\")…\n", filepath.Base(cfg.Model))
			if err := setup.Pin(&cfg, filepath.Join(p.State, llm.PinFileName)); err != nil {
				return err
			}
			proposals = append(proposals, cfg)
		}
		var backup string
		added, backup, err = config.AddLLM(p, proposals, time.Now())
		if err != nil {
			return err
		}
		if backup != "" {
			fmt.Printf("backed up config.json to %s\n", backup)
		}
		for _, c := range added {
			fmt.Printf("added chat model %q: %s (llama-server %s, %d slot(s) with %d tokens of context each, ~%d MB)\n", c.ID, c.Model, c.Binary, c.Parallel, c.ContextSize/c.Parallel, c.MemoryMB)
		}
		if len(added) > 0 {
			fmt.Println("edit ~/.config/aigw-node/config.json \"llm\" to change them (docs/LLM.md)")
		}
	}
	set, _ = config.LoadSettings(p)
	var want []string
	for _, c := range set.LLM {
		want = append(want, c.ID)
	}
	if w := memoryWarning(m, set.LLM); w != "" {
		fmt.Println(w)
	}

	paired, _ := time.Parse(time.RFC3339, creds.PairedAt) // zero: unknown
	old, running := readStatus(p)
	stale := running && old.StartedAt.Before(paired) // it still runs with the pairing before this one
	before := time.Now()
	started := false // the service (re)started the node just now
	if !*noService {
		if err := serviceAvailable(); err != nil {
			fmt.Printf("%v: the node is not started as a service. Run it yourself: %s\n", err, runByHand)
		} else if started, err = installService(false, len(added) > 0 || stale); err != nil {
			return err
		}
	}
	if st, running := readStatus(p); running && !started && !stale { // a stale one starts itself again
		if ids := setup.NotConfigured(st, want); len(ids) > 0 {
			fmt.Printf("The running node does not know %s yet, it reads config.json when it starts. Stop it with Ctrl-C and start it again with the options it had, such as: kinherd-node run --always. If it runs as a service: kinherd-node install --restart\n", strings.Join(ids, ", "))
			return nil
		}
	}
	if *noWait {
		return nil
	}
	if _, running := readStatus(p); !running && *noService {
		fmt.Println("the node is not running; not waiting. Start it with kinherd-node install, or yourself: " + runByHand)
		return nil
	}
	since := waitSince(started, before)
	if stale && !started {
		since = paired
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	fmt.Printf("waiting for %s to report the node online (up to %s; Ctrl-C stops waiting, the node keeps running)…\n", creds.HubName, *timeout)
	r, werr := setup.Wait(ctx, func() (node.Status, bool) { return readStatus(p) }, since, want, time.Second, func(s string) { fmt.Println("  " + s) })
	printReport(os.Stdout, creds, r)
	if werr != nil {
		return fmt.Errorf("%w; `kinherd-node status` shows more", werr)
	}
	if len(r.Failed) > 0 {
		return errors.New("a chat model did not start; `kinherd-node status` and the node's log show why")
	}
	return nil
}

// memoryWarning says when the configured chat models together need more than the half of the RAM that one model may
// take; "" when they fit, for a single model (chooseModels checks that) or when the RAM is unknown.
func memoryWarning(m setup.Machine, list []llm.Config) string {
	mb, n := setup.TotalMemoryMB(list)
	if n < 2 || m.RAMMB <= 0 || mb <= m.RAMMB/2 {
		return ""
	}
	return fmt.Sprintf("warning: the %d configured chat models need about %d MB together, more than half of this machine's %d MB RAM, and the node "+
		"loads them all at once; if the machine gets slow, remove one from config.json \"llm\" or lower its contextSize", n, mb, m.RAMMB)
}

// waitSince is the start time a node's status must have for Wait to count it: when the service (re)started the
// node just now, only the new process counts (the old one may still have written status.json); otherwise the
// node that already runs (unchanged service, or started by hand) counts whenever it started.
func waitSince(started bool, before time.Time) time.Time {
	if started {
		return before
	}
	return time.Time{}
}

func printReport(w io.Writer, creds *config.Credentials, r setup.Report) {
	if !r.Online {
		return
	}
	fmt.Fprintf(w, "Online: %s has node %q.\n", creds.HubName, creds.NodeName)
	if r.Paused != "" {
		fmt.Fprintf(w, "Paused by the guest policy: %s.", r.Paused)
		if !r.ResumeAt.IsZero() {
			fmt.Fprintf(w, " Earliest resume %s if nothing changes.", r.ResumeAt.Local().Format("15:04"))
		}
		fmt.Fprintln(w, " Models load and are offered once it serves (on AC power, machine idle; node-linux/README.md).")
	}
	if len(r.Models) > 0 {
		fmt.Fprintf(w, "Serving: %s\n", strings.Join(r.Models, ", "))
	} else if r.Paused == "" {
		fmt.Fprintln(w, "Serving: no models yet (chat models: kinherd-node up --model FILE.gguf; others come from the hub's recipes)")
	}
	for id, why := range r.Failed {
		fmt.Fprintf(w, "Chat model %s failed: %s\n", id, why)
	}
}

// readStatus is the node's status.json and whether a live node process wrote it recently.
func readStatus(p config.Paths) (node.Status, bool) {
	var st node.Status
	b, err := os.ReadFile(filepath.Join(p.State, "status.json"))
	have := err == nil && json.Unmarshal(b, &st) == nil
	return st, have && st.Link.State != hub.StateStopped && time.Since(st.UpdatedAt) < 30*time.Second && processAlive(st.PID)
}

// machineRAMMB is the probe's RAM, or on macOS (where the probe reads Linux interfaces) sysctl hw.memsize.
func machineRAMMB(probed int) int {
	if probed > 0 || goruntime.GOOS != "darwin" {
		return probed
	}
	out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return int(n >> 20)
}

func llamaHint() string {
	if goruntime.GOOS == "darwin" {
		return "install llama.cpp (brew install llama.cpp)"
	}
	return "install llama.cpp (a release from github.com/ggml-org/llama.cpp into ~/.local/bin, or build llama-server; docs/LLM.md)"
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// chooseModels decides which GGUF files to add: the --model files; with --yes the largest one that fits when no
// chat model is configured yet; on a terminal the user's pick; otherwise none (it says how to add one). Files
// already in config.json are never offered again, so repeating `up` changes nothing.
func chooseModels(in *os.File, out io.Writer, env setup.Env, m setup.Machine, have []llm.Config, files []string, yes bool) ([]setup.Candidate, error) {
	configured := map[string]bool{}
	for _, c := range have {
		if c.Model != "" {
			configured[config.SamePath(c.Model)] = true
		}
	}
	if len(files) > 0 {
		var cs []setup.Candidate
		for _, f := range files {
			c, err := explicitModel(f)
			if err != nil {
				return nil, err
			}
			if configured[config.SamePath(c.Path)] {
				fmt.Fprintf(out, "%s is already configured\n", c.Path)
				continue
			}
			if !m.Fits(c.Size) {
				fmt.Fprintf(out, "warning: %s (%d MB) needs more than half of this machine's %d MB RAM; adding it because you named it\n", c.Path, c.Size>>20, m.RAMMB)
			}
			cs = append(cs, c)
		}
		return cs, nil
	}
	var found []setup.Candidate
	for _, c := range setup.FindGGUF(env.ModelDirs()) {
		if !configured[config.SamePath(c.Path)] {
			found = append(found, c)
		}
	}
	if len(found) == 0 {
		if len(have) == 0 {
			fmt.Fprintf(out, "no GGUF model found in %s.\nDownload one (e.g. a Q4_K_M quantisation of a small instruct model) into %s and run `kinherd-node up` again, or pass --model FILE.gguf.\n",
				strings.Join(env.ModelDirs(), ", "), filepath.Join(env.DataDir, "gguf"))
		}
		return nil, nil
	}
	best, ok := m.Best(found)
	if yes {
		switch {
		case len(have) > 0:
			fmt.Fprintf(out, "chat model(s) already configured; --yes adds none (more with --model FILE.gguf)\n")
			return nil, nil
		case !ok:
			fmt.Fprintf(out, "no GGUF model found fits in half of this machine's %d MB RAM; name one with --model FILE.gguf\n", m.RAMMB)
			return nil, nil
		}
		return []setup.Candidate{best}, nil
	}
	fmt.Fprintln(out, "GGUF models on this machine:")
	def := 0
	for i, c := range found {
		note := ""
		if !m.Fits(c.Size) {
			note = "  (needs more than half the RAM)"
		}
		if ok && c.Path == best.Path && len(have) == 0 {
			def = i + 1
			note = "  (recommended)"
		}
		fmt.Fprintf(out, "  %d) %s  %d MB%s\n", i+1, c.Path, c.Size>>20, note)
	}
	if !isTerminal(in) {
		fmt.Fprintln(out, "no terminal to ask: add one with `kinherd-node up --model FILE.gguf` (or --yes for the recommended one)")
		return nil, nil
	}
	prompt := "Add which? (numbers, Enter = none) "
	if def > 0 {
		prompt = fmt.Sprintf("Add which? (numbers, Enter = %d, n = none) ", def)
	}
	fmt.Fprint(out, prompt)
	line, _ := bufio.NewReader(in).ReadString('\n')
	return pick(found, line, def)
}

// pick parses the answer to "Add which?": numbers separated by spaces or commas, "" for def (0: none), "n".
func pick(found []setup.Candidate, line string, def int) ([]setup.Candidate, error) {
	line = strings.ToLower(strings.TrimSpace(line))
	switch {
	case line == "n" || line == "no" || line == "none" || (line == "" && def == 0):
		return nil, nil
	case line == "":
		return []setup.Candidate{found[def-1]}, nil
	}
	var out []setup.Candidate
	seen := map[int]bool{}
	for _, f := range strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ' ' }) {
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 || n > len(found) {
			return nil, fmt.Errorf("%q is not one of 1-%d", f, len(found))
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, found[n-1])
		}
	}
	return out, nil
}

func explicitModel(f string) (setup.Candidate, error) {
	if strings.HasPrefix(f, "~/") {
		home, _ := os.UserHomeDir()
		f = filepath.Join(home, f[2:])
	}
	a, err := filepath.Abs(f)
	if err != nil {
		return setup.Candidate{}, err
	}
	st, err := os.Stat(a)
	if err != nil {
		return setup.Candidate{}, fmt.Errorf("--model %s: %w", f, err)
	}
	if !st.Mode().IsRegular() || !strings.HasSuffix(strings.ToLower(a), ".gguf") {
		return setup.Candidate{}, fmt.Errorf("--model %s: not a .gguf file", f)
	}
	return setup.Candidate{Path: a, Size: st.Size()}, nil
}
