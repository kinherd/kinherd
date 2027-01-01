// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"kinherd.dev/hub/node-linux/internal/config"
	"kinherd.dev/hub/node-linux/internal/hub"
	"kinherd.dev/hub/node-linux/internal/node"
	"kinherd.dev/hub/node-linux/internal/runtime"
	"kinherd.dev/hub/node-linux/internal/trust"
	"kinherd.dev/hub/node-linux/internal/update"
)

// newUpdater is the node's updater on goos, or nil (with the reason) when this install cannot update itself.
func newUpdater(goos string, p config.Paths, s config.Settings, creds *config.Credentials, log *slog.Logger) (*update.Updater, string) {
	if creds == nil {
		return nil, "not paired"
	}
	if goos != "linux" {
		return nil, "releases have no node for " + goos + ": build the new version from source"
	}
	own := *creds // the running node changes its copy
	creds = &own
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return nil, "cannot find the running binary: " + err.Error()
	}
	if syscall.Access(filepath.Dir(exe), 2 /* W_OK */) != nil {
		return nil, filepath.Dir(exe) + " is not writable by this user (installed by a package manager?): update it the way it was installed"
	}
	lib := ""
	if home, err := os.UserHomeDir(); err == nil && s.TFLiteLibrary == "" && os.Getenv("AIGW_TFLITE_LIB") == "" {
		if l := filepath.Join(home, ".local", "lib", "aigw-node", update.LibName); fileExists(l) {
			lib = l
		}
	}
	return &update.Updater{StateDir: p.State, Exe: exe, Lib: lib, Version: Version, Channel: s.Channel(), Platform: goos + "-" + goruntime.GOARCH, Log: log,
		Keys: func() *trust.Keyring {
			k, err := trust.NewKeyring(node.LoadTrust(p, creds, log).Keys)
			if err != nil {
				return nil
			}
			return k
		},
		Sources: func() []update.Source {
			c := creds
			if fresh, err := config.LoadCredentials(p); err == nil && fresh != nil {
				c = fresh // the LAN endpoints the last welcome advertised
			}
			return update.Sources(c.LAN, c.WSURL, c.Hub, c.Pin.CertSHA256)
		}}, ""
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func randDur(n int64) int64 {
	if n <= 0 {
		return 0
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.LittleEndian.Uint64(b[:]) % uint64(n))
}

// reexec replaces this process with the installed binary (the new version after an update, the same one after a
// failed trial), keeping the arguments and environment; under systemd the unit's main PID stays the same.
func reexec(exe string, log *slog.Logger) {
	log.Info("restarting", "binary", exe)
	err := syscall.Exec(exe, append([]string{exe}, os.Args[1:]...), os.Environ())
	log.Error("restart failed; exiting so the service manager restarts the node", "err", err)
	os.Exit(1)
}

type readyUpdate struct {
	staged         *update.Staged
	requireModel   bool
	requireRuntime bool
}

// applyUpdate is called with the node stopped: trial run of the new version, then swap and restart into it; on
// a failed trial the version is marked bad and this (old) binary restarts. It does not return, except when a stop
// (SIGTERM, interrupt) interrupts the trial: then nothing is marked and it returns so the node exits.
func applyUpdate(ctx context.Context, up *update.Updater, r readyUpdate, args []string, log *slog.Logger) {
	v := r.staged.Manifest.Version
	log.Info("update: trial run of the new version", "version", v, "requireModel", r.requireModel, "requireRuntime", r.requireRuntime)
	if err := up.Trial(ctx, r.staged, update.TrialOptions{Args: args, RequireModel: r.requireModel, RequireRuntime: r.requireRuntime}); err != nil {
		if errors.Is(err, update.ErrTrialInterrupted) {
			log.Warn("update: the trial was interrupted by a stop; the update is tried again after the next start", "version", v)
			return
		}
		log.Error("update: the new version failed its trial; staying on this one", "version", v, "err", err)
		up.MarkBad(v, err.Error())
		reexec(up.Exe, log)
	}
	if err := up.Install(r.staged); err != nil {
		log.Error("update: install failed; staying on this version", "version", v, "err", err)
		reexec(up.Exe, log)
	}
	log.Info("update: installed; restarting into it", "version", v, "previous", Version)
	reexec(up.Exe, log)
}

// trialWatch ends a trial run: exit 0 once connected (with a model / the runtime when required), 3 at the deadline.
func trialWatch(ctx context.Context, n *node.Node, deadline time.Duration, needModel, needRuntime bool, log *slog.Logger) {
	end := time.Now().Add(deadline)
	why := ""
	for time.Now().Before(end) && ctx.Err() == nil {
		st := n.Status()
		loaded := 0
		for _, m := range st.Models {
			if m.State == "loaded" {
				loaded++
			}
		}
		_, rterr := runtime.Info()
		switch {
		case st.Link.State != hub.StateConnected:
			why = "not connected to the hub (" + string(st.Link.State) + " " + st.Link.LastError + ")"
		case needRuntime && rterr != nil:
			why = "no inference runtime: " + rterr.Error()
		case needModel && loaded == 0:
			why = "no model loaded"
		default:
			log.Info("update trial: healthy", "version", Version, "models", loaded)
			fmt.Fprintln(os.Stderr, "UPDATE TRIAL OK")
			os.Exit(0)
		}
		time.Sleep(time.Second)
	}
	fmt.Fprintln(os.Stderr, "update trial failed:", why)
	os.Exit(3)
}

func modelsLoaded(n *node.Node) bool {
	for _, m := range n.Status().Models {
		if m.State == "loaded" {
			return true
		}
	}
	return false
}

func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	check := fs.Bool("check", false, "only check whether the hub offers a newer version")
	back := fs.Bool("rollback", false, "go back to the version before the last update; the newer one is not installed again")
	unblock := fs.Bool("unblock", false, "allow the versions again that failed or were rolled back here, then update")
	fs.Parse(args)
	p := paths()
	s, err := config.LoadSettings(p)
	if err != nil {
		return err
	}
	creds, err := config.LoadCredentials(p)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	up, why := newUpdater(goruntime.GOOS, p, s, creds, log)
	if up == nil {
		return errors.New("updates unavailable: " + why)
	}
	if *back {
		var restart func() error
		if serviceState() == "active" {
			restart = restartService
		}
		return rollback(os.Stdout, up, restart)
	}
	if *unblock {
		versions, err := up.Unblock()
		if err != nil {
			return err
		}
		fmt.Printf("Allowed again: %s\n", cmp.Or(strings.Join(versions, ", "), "no version was blocked"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c, err := up.Check(ctx)
	if errors.Is(err, update.ErrUpToDate) {
		fmt.Printf("kinherd-node %s is up to date (channel %s).\n", Version, up.Channel)
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Printf("Update available: %s → %s (release %s, signed by %s, from %s)\n", Version, c.Manifest.Version, c.Manifest.Release, c.Manifest.KeyID, c.Source.Base)
	if c.Manifest.Notes != "" {
		fmt.Printf("  %s\n", c.Manifest.Notes)
	}
	if *check {
		return nil
	}
	if st, ok := runningNode(p); ok {
		if err := syscall.Kill(st.PID, syscall.SIGUSR1); err != nil {
			return fmt.Errorf("asking the running node (pid %d) to update: %w", st.PID, err)
		}
		fmt.Printf("Asked the running node (pid %d) to update; `kinherd-node status` shows the result.\n", st.PID)
		return nil
	}
	fmt.Println("Downloading and checking…")
	staged, err := up.Prepare(ctx, c)
	if err != nil {
		if errors.Is(err, update.ErrBroken) {
			up.MarkBad(c.Manifest.Version, err.Error())
		}
		return err
	}
	_, rterr := runtime.Info()
	fmt.Println("Trial run of the new version (connects to the hub)…")
	if err := up.Trial(ctx, staged, update.TrialOptions{Args: []string{"--always"}, RequireRuntime: rterr == nil}); err != nil {
		up.MarkBad(c.Manifest.Version, err.Error())
		return err
	}
	if err := up.Install(staged); err != nil {
		return err
	}
	fmt.Printf("Updated to %s (the previous binary is kept as %s.prev). Restart the service: %s\n", c.Manifest.Version, up.Exe, restartCommand())
	return nil
}

// rollback puts the version before the last update back; restart restarts the service (nil: it does not run).
func rollback(w io.Writer, up *update.Updater, restart func() error) error {
	in := update.LoadState(up.StateDir).Installed
	if in == nil {
		return errors.New("nothing to go back to: no update was installed since the last rollback")
	}
	if err := up.Rollback("by hand"); err != nil {
		return err
	}
	fmt.Fprintf(w, "Back to %s; %s is not installed again (`kinherd-node update --unblock` allows it).\n", in.Previous, in.Version)
	if restart != nil {
		return restart()
	}
	fmt.Fprintf(w, "A node that is running keeps the newer version until you restart it (the service: %s).\n", restartCommand())
	return nil
}

func runningNode(p config.Paths) (node.Status, bool) {
	var st node.Status
	b, err := os.ReadFile(filepath.Join(p.State, "status.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		return st, false
	}
	return st, st.PID != os.Getpid() && st.Link.State != hub.StateStopped && time.Since(st.UpdatedAt) < 30*time.Second && processAlive(st.PID)
}

// printUpdateStatus prints the update lines of `status`; off says why this install cannot update itself ("": it can).
func printUpdateStatus(w io.Writer, p config.Paths, s config.Settings, off string) {
	if off != "" {
		fmt.Fprintf(w, "Updates:  off: %s\n", off)
		return
	}
	st := update.LoadState(p.State)
	auto := "on"
	if !s.AutoUpdateOn() {
		auto = "off"
	}
	line := fmt.Sprintf("Updates:  channel %s, automatic %s", s.Channel(), auto)
	if !st.LastCheck.IsZero() {
		line += ", last check " + st.LastCheck.Local().Format("2006-01-02 15:04")
	}
	fmt.Fprintln(w, line)
	if st.LastResult != "" {
		fmt.Fprintf(w, "          %s\n", st.LastResult)
	}
	for _, v := range st.Blocked() {
		if !strings.Contains(st.LastResult, v) {
			fmt.Fprintf(w, "          not installed again: %s (%s); `kinherd-node update --unblock` allows it\n", v, st.Bad[v])
		}
	}
}
