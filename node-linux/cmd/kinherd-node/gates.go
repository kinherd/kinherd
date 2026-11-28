// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/gates"
	"kinherd.dev/hub/node-linux/internal/llm"
	"kinherd.dev/hub/node-linux/internal/probe"
)

// cmdGates runs the six chat recipe gates against an OpenAI-compatible endpoint and prints the proof record
// (docs/RECIPES.md, "Chat recipe gates"). It exits 1 when a gate fails.
func cmdGates(args []string) error {
	fs := flag.NewFlagSet("gates", flag.ExitOnError)
	base := fs.String("url", "http://127.0.0.1:8080/v1", "OpenAI-compatible API base: llama-server's /v1 or a hub's /openai/v1, "+
		"or unix:SOCKET for a llama-server on a unix socket (default with -llm: the node's own llama-server)")
	model := fs.String("model", "", "model id as /models lists it (default: the -llm id)")
	keyFile := fs.String("key-file", "", "file with the API key (default: with -llm the key of the node's own llama-server, else $OPENAI_API_KEY)")
	llmID := fs.String("llm", "", "a chat model of this node's config.json: its id, context per slot and rendered launch")
	ctxSize := fs.Int("ctx", 0, "tokens one request may use (default: the -llm model's contextSize / parallel, else 4096)")
	minTPS := fs.Float64("min-tps", 5, "speed floor in generated tokens per second")
	recipeRef := fs.String("recipe", "", "the recipe tested, ID@VERSION")
	launch := fs.String("launch-sha256", "", "SHA-256 of the rendered launch (default: computed from the -llm model)")
	logFile := fs.String("log", "", "llama-server's log of this run; its SHA-256 goes in the record")
	backend := fs.String("backend", "", "backend name for the record (llama.cpp-metal, llama.cpp-cuda, …)")
	noDevice := fs.Bool("no-device", false, "leave this machine's device facts out of the record")
	wait := fs.Duration("wait", 0, "keep retrying the load gate this long while the model loads")
	timeout := fs.Duration("timeout", 5*time.Minute, "time limit per request")
	out := fs.String("o", "", "also write the record to this file")
	taskFile := fs.String("task", "", "the recipe's task gate fixture (JSON Lines; docs/RECIPES.md, \"Task gate\"): runs it as a seventh gate")
	taskSHA := fs.String("task-sha256", "", "the fixture's pinned SHA-256 (required with -task)")
	taskMin := fs.String("task-min", "", "the task gate's floors, suite=fraction,… (required with -task)")
	taskKwargs := fs.String("task-template-kwargs", "", `chat_template_kwargs for the task gate's requests, a JSON object ({"enable_thinking":false})`)
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	o := gates.Options{BaseURL: *base, Model: *model, ContextSize: *ctxSize, MinTPS: *minTPS, LoadWait: *wait, Timeout: *timeout}
	if *taskFile != "" {
		if !isHex64(*taskSHA) || *taskMin == "" {
			return errors.New("-task needs -task-sha256 (64 lower-case hex digits) and -task-min")
		}
		t, err := gates.LoadTask(*taskFile, *taskSHA, *taskMin, *taskKwargs)
		if err != nil {
			return err
		}
		o.Task = t
	} else if *taskSHA != "" || *taskMin != "" || *taskKwargs != "" {
		return errors.New("-task-sha256, -task-min and -task-template-kwargs need -task")
	}
	var launchArgv []string
	sandbox := "" // the node's llama-server's sandbox, when the node runs this model
	var sbChecked bool
	var sbMissing []string
	statusID := "" // the -llm model as the running node's status lists it
	enginePID := 0 // its llama-server's process, the only peer its unix socket may have
	var pins llm.Pins
	var cfg llm.Config // the -llm model
	llmKey := ""       // the API key file of the node's own llama-server for this model
	if *llmID != "" {
		s, err := config.LoadSettings(paths())
		if err != nil {
			return err
		}
		c, ok := findLLM(s.LLM, *llmID)
		if !ok {
			return fmt.Errorf("config.json has no chat model %q", *llmID)
		}
		if o.Model == "" {
			o.Model = c.ID
		}
		if o.ContextSize == 0 {
			o.ContextSize = perSlotContext(c)
		}
		launchArgv, cfg = c.LaunchArgv(), c
		if c.URL == "" { // the digests of the files as they are now, checked against their pins (none are taken here)
			bin, err := c.ResolveBinary()
			if err != nil {
				return err
			}
			if pins, err = llm.VerifyReadOnly(c, bin, filepath.Join(paths().State, llm.PinFileName)); err != nil {
				return fmt.Errorf("chat model %s: %w", c.ID, err)
			}
			llmKey = llm.KeyFile(paths().State, c.ID)
		}
		urlSet := false
		fs.Visit(func(f *flag.Flag) { urlSet = urlSet || f.Name == "url" })
		if st, live := readStatus(paths()); live { // the node's own llama-server: its address and sandbox
			for _, m := range st.LLM {
				if m.ID != c.ID || m.URL == "" {
					continue
				}
				if !urlSet {
					o.BaseURL = m.URL
				}
				if m.Sandbox != nil && (o.BaseURL == m.URL || strings.TrimSuffix(o.BaseURL, "/v1") == m.URL) {
					sandbox, sbChecked, sbMissing = m.Sandbox.Kind, m.Sandbox.Checked, m.Sandbox.Missing
				}
				if o.BaseURL == m.URL || strings.TrimSuffix(o.BaseURL, "/v1") == m.URL { // the run is against this engine
					statusID, enginePID = m.ID, m.EnginePID
				}
			}
		}
	}
	if sock, ok := strings.CutPrefix(o.BaseURL, "unix:"); ok { // llama-server on a unix socket
		sock = strings.TrimSuffix(sock, "/v1")
		own := statusID != "" // the node's own llama-server: only its process may answer on the socket
		o.Client = &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialSocket(ctx, sock, own, enginePID)
		}}}
		o.BaseURL = "http://llama-server.socket/v1"
	}
	if o.Model == "" {
		return errors.New("give -model (or -llm)")
	}
	switch {
	case *keyFile != "":
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return err
		}
		o.APIKey = strings.TrimSpace(string(b))
	case llmKey != "": // the node's own llama-server: its key, never $OPENAI_API_KEY
		b, err := os.ReadFile(llmKey)
		if err != nil {
			return fmt.Errorf("the API key of the node's llama-server for %s (%v): is the node serving it? Give -key-file for another server", *llmID, err)
		}
		o.APIKey = strings.TrimSpace(string(b))
	default:
		o.APIKey = os.Getenv("OPENAI_API_KEY")
	}
	recipeID, recipeVer, err := parseRecipeRef(*recipeRef)
	if err != nil {
		return err
	}
	if *launch != "" && !isHex64(*launch) {
		return errors.New("-launch-sha256: 64 lower-case hex digits")
	}
	logSum := ""
	if *logFile != "" {
		f, err := os.Open(*logFile)
		if err != nil {
			return err
		}
		logSum, err = gates.FileSHA256(f)
		f.Close()
		if err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rec := gates.Run(ctx, o)
	rec.Recipe, rec.RecipeVersion, rec.Backend, rec.LogSHA256 = recipeID, recipeVer, *backend, logSum
	rec.Harness = "kinherd-node " + Version
	switch {
	case *launch != "":
		rec.LaunchSHA256 = *launch
	case launchArgv != nil:
		rec.LaunchSHA256 = gates.LaunchSHA256(launchArgv)
	}
	fromStatus(rec, sandbox, sbChecked, sbMissing, func() []string { // read now: the output of the run itself
		if statusID == "" {
			return nil
		}
		st, live := readStatus(paths())
		if !live {
			return nil
		}
		for _, m := range st.LLM {
			if m.ID == statusID {
				return m.LastOutput
			}
		}
		return nil
	})
	rec.ModelSHA256, rec.MMProjSHA256, rec.BinarySHA256, rec.LibrarySHA256 = pins.Model, pins.MMProj, pins.Binary, pins.Libraries
	rec.DraftSHA256, rec.LoraSHA256 = pins.Draft, pins.Lora
	if launchArgv != nil {
		rec.SpecType, rec.Env, rec.Runtime = cfg.SpecType(), cfg.EnvPairs(), cfg.Runtime
	}
	if !*noDevice {
		p := paths()
		s, _ := config.LoadSettings(p)
		rec.Device = probe.DeviceFacts(collect(ctx, p, s, 0), []string{"cpu"})
	}
	for _, g := range rec.Gates {
		mark := "pass"
		switch {
		case g.Skipped:
			mark = "skip"
		case !g.Pass:
			mark = "FAIL"
		}
		fmt.Fprintf(os.Stderr, "%-9s %s  %6d ms  %s\n", g.Gate, mark, g.Ms, g.Detail)
	}
	if *out != "" {
		if err := config.WriteJSON(*out, rec); err != nil {
			return err
		}
	}
	if err := printJSON(os.Stdout, rec); err != nil {
		return err
	}
	if !rec.OK() {
		return fmt.Errorf("gates failed: %s", strings.Join(rec.Failed, ", "))
	}
	return nil
}

// fromStatus puts what the record takes from the node's status into rec, with the home directory as "~" (the
// record leaves the machine; the status keeps the paths): the sandbox, and after a failed speed gate the last
// lines of llama-server's output (tail).
func fromStatus(rec *gates.Record, sandbox string, checked bool, missing []string, tail func() []string) {
	rec.Sandbox, rec.SandboxChecked, rec.SandboxMissing = sandbox, checked, llm.RedactLines(missing, 1024)
	if rec.SpeedFailed() {
		rec.EngineTail = llm.RedactLines(lastN(tail(), 8), 200)
	}
}

func lastN(l []string, n int) []string {
	if len(l) > n {
		return l[len(l)-n:]
	}
	return l
}

func findLLM(list []llm.Config, id string) (llm.Config, bool) {
	for _, c := range list {
		if c.ID == id {
			return c, true
		}
	}
	return llm.Config{}, false
}

// perSlotContext is what one request may use: llama-server splits --ctx-size between the --parallel slots.
func perSlotContext(c llm.Config) int {
	ctx := c.ContextSize
	if ctx == 0 {
		ctx = 4096
	}
	return ctx / max(c.Parallel, 1)
}

// parseRecipeRef parses "ID@VERSION" ("" is no recipe).
func parseRecipeRef(s string) (string, int, error) {
	if s == "" {
		return "", 0, nil
	}
	id, v, ok := strings.Cut(s, "@")
	n, err := strconv.Atoi(v)
	if !ok || id == "" || err != nil || n < 1 {
		return "", 0, fmt.Errorf("-recipe %q: want ID@VERSION, e.g. linux-qwen2.5-1.5b@1", s)
	}
	return id, n, nil
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f') {
			return false
		}
	}
	return true
}

// dialSocket dials llama-server's unix socket at sock, a socket of this user only (the API key goes nowhere else).
// With engine (the node's own llama-server), the process at the other end must also be the one the node's status
// names (want), as the node itself checks on every dial.
func dialSocket(ctx context.Context, sock string, engine bool, want int) (net.Conn, error) {
	if err := ownSocket(sock); err != nil {
		return nil, err
	}
	if engine && want <= 0 {
		return nil, fmt.Errorf("the node's status does not name llama-server's process for %s yet: is the model loaded?", sock)
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", sock)
	if err != nil || !engine {
		return c, err
	}
	pid, uid, err := llm.PeerPID(c)
	switch {
	case err != nil:
		c.Close()
		return nil, fmt.Errorf("the peer of %s: %v", sock, err)
	case pid != want || uid != os.Getuid():
		c.Close()
		return nil, fmt.Errorf("%s is served by process %d (uid %d), not the node's llama-server (%d)", sock, pid, uid, want)
	}
	return c, nil
}

// ownSocket refuses anything at path that is not a unix socket owned by the current user (a symlink included).
func ownSocket(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); fi.Mode()&os.ModeSocket == 0 || !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is not a unix socket of this user", path)
	}
	return nil
}
