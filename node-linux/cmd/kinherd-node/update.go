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

// selfUpdates reports whether the node puts a new version in place itself. A Mac only looks for one: install.sh, run again,
// replaces it there.
func selfUpdates(goos string) bool { return goos != "darwin" }

// installLine is the line that installs the newest release of the node's hub: the one the hub shows for a new computer.
func installLine(creds *config.Credentials, channel string) string {
	script := strings.TrimRight(hubAddress(creds), "/") + "/install.sh"
	if channel != "stable" {
		script = "'" + script + "?channel=" + channel + "'"
	}
	if pin := creds.Pin.CertSHA256; pin != "" { // the hub's own certificate, which curl cannot check
		return "curl -fsSLk " + script + " | sh -s -- --cert-sha256 " + pin
	}
	return "curl -fsSL " + script + " | sh"
}

// installNotes is what else the person who runs installLine has to know, one sentence each.
func installNotes(creds *config.Credentials) []string {
	var notes []string
	if creds.Pin.CertSHA256 != "" {
		notes = append(notes, "curl cannot check this hub's own certificate: run the line only on a network you trust.")
	}
	if !serviceInstalled() {
		notes = append(notes, "No service starts the node here: after the line, stop the node that runs and start it again with the options it had, such as: kinherd-node run --always")
	}
	return notes
}

// followReleases looks for newer versions while the node runs. Where the node updates itself, ready gets each one that is
// downloaded and checked; on a Mac nothing is downloaded.
func followReleases(ctx context.Context, goos string, up *update.Updater, o update.LoopOptions, ready func(*update.Staged)) {
	if selfUpdates(goos) {
		up.Loop(ctx, o, ready)
		return
	}
	watchReleases(ctx, up, o.First, o.Every, up.Log)
}

// watchReleases looks for a newer version and notes it for `status` (on a Mac, which does not install it).
func watchReleases(ctx context.Context, up *update.Updater, first, every time.Duration, log *slog.Logger) {
	if every <= 0 {
		every = 6 * time.Hour
	}
	for wait := first; ; wait = every + time.Duration(randDur(int64(every/10))) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		switch c, err := up.Check(ctx); {
		case err == nil:
			log.Info("a newer version is there; `kinherd-node status` shows the line that installs it", "version", c.Manifest.Version)
		case !errors.Is(err, update.ErrUpToDate):
			log.Warn("update check failed", "err", err)
		}
	}
}

// newUpdater is the node's updater on goos, or nil (with the reason) when there are no updates for this install.
func newUpdater(goos string, p config.Paths, s config.Settings, creds *config.Credentials, log *slog.Logger) (*update.Updater, string) {
	if creds == nil {
		return nil, "not paired"
	}
	if goos != "linux" && goos != "darwin" {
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
	if selfUpdates(goos) && syscall.Access(filepath.Dir(exe), 2 /* W_OK */) != nil {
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
	requireKeys    bool // the running node had its sealing keys open
}

// applyUpdate is called with the node stopped: trial run of the new version, then swap and restart into it; on
// a failed trial the version is marked bad and this (old) binary restarts. It does not return, except when a stop
// (SIGTERM, interrupt) interrupts the trial: then nothing is marked and it returns so the node exits.
func applyUpdate(ctx context.Context, up *update.Updater, r readyUpdate, args []string, log *slog.Logger) {
	v := r.staged.Manifest.Version
	log.Info("update: trial run of the new version", "version", v, "requireModel", r.requireModel, "requireRuntime", r.requireRuntime,
		"requireKeys", r.requireKeys)
	if err := up.Trial(ctx, r.staged, update.TrialOptions{Args: args, RequireModel: r.requireModel, RequireRuntime: r.requireRuntime,
		RequireKeys: r.requireKeys}); err != nil {
		if errors.Is(err, update.ErrTrialInterrupted) {
			log.Warn("update: the trial was interrupted by a stop; the update is tried again after the next start", "version", v)
			return
		}
		log.Error("update: the new version failed its trial; staying on this one", "version", v, "err", err)
		up.TrialFailed(v, err) // marked bad, or retried later when it could not reach the hub
		reexec(up.Exe, log)
	}
	if err := up.Install(r.staged); err != nil {
		log.Error("update: install failed; staying on this version", "version", v, "err", err)
		reexec(up.Exe, log)
	}
	log.Info("update: installed; restarting into it", "version", v, "previous", Version)
	reexec(up.Exe, log)
}

// trialNeeds is what the running node had, so the trial must show it too.
type trialNeeds struct{ model, runtime, keys bool }

// trialWatch ends a trial run: exit 0 once trialCheck finds it healthy; at once with exit 3 when the sealing keys
// did not open although the running version had them open (a defect of the new version: marked bad, not retried);
// at the deadline trialExit's code: update.TrialExitUnreachable when the hub could not be reached at all, 3 for any
// other failure.
func trialWatch(ctx context.Context, n *node.Node, deadline time.Duration, need trialNeeds, log *slog.Logger) {
	end := time.Now().Add(deadline)
	why := ""
	var link hub.LinkStatus
	for time.Now().Before(end) && ctx.Err() == nil {
		st := n.Status()
		_, rterr := runtime.Info()
		link = st.Link
		w, fatal := trialCheck(st, n.SealingKeys(), rterr, need)
		if fatal {
			fmt.Fprintln(os.Stderr, "update trial failed:", w)
			os.Exit(3)
		}
		if w == "" {
			log.Info("update trial: healthy", "version", Version, "models", loadedModels(st), "sealingKeys", n.SealingKeys())
			fmt.Fprintln(os.Stderr, "UPDATE TRIAL OK")
			os.Exit(0)
		}
		why = w
		time.Sleep(time.Second)
	}
	fmt.Fprintln(os.Stderr, "update trial failed:", why)
	os.Exit(trialExit(link))
}

// trialNeedsKeys: the running node asked this trial to open its sealing keys (update.TrialKeysEnv).
func trialNeedsKeys() bool { return os.Getenv(update.TrialKeysEnv) == "1" }

// keysRequired: a running node whose keys are in this SealingKeys state asks its update trial to open them too.
func keysRequired(state string) bool { return state == node.KeysOpen }

// trialCheck is one look at a trial run: "" when it is healthy, else why not. fatal: waiting cannot help, the
// sealing keys did not open because of this version (keys is node.SealingKeys). Keys that could not be opened
// because of the machine (node.KeysUnprovable: lock held elsewhere, full or read-only disk, no permission) prove
// nothing either way: the trial then passes on its other checks, as it did before it required keys, so a full disk
// never marks a release bad.
func trialCheck(st node.Status, keys string, rterr error, need trialNeeds) (why string, fatal bool) {
	if need.keys && strings.HasPrefix(keys, node.KeysUnprovable) {
		need.keys = false
	}
	switch {
	case need.keys && keys != "" && keys != node.KeysOpen:
		return "sealing keys did not open (the running version had them open): " + keys, true
	case st.Link.State != hub.StateConnected:
		return "not connected to the hub (" + string(st.Link.State) + " " + st.Link.LastError + ")", false
	case need.runtime && rterr != nil:
		return "no inference runtime: " + rterr.Error(), false
	case need.model && loadedModels(st) == 0:
		return "no model loaded", false
	case need.keys && keys == "":
		return "sealing keys not opened yet", false
	}
	return "", false
}

func loadedModels(st node.Status) int {
	loaded := 0
	for _, m := range st.Models {
		if m.State == "loaded" {
			loaded++
		}
	}
	return loaded
}

// trialExit is a failed trial's exit code. Only a trial that never reached the hub (hub.LinkStatus.ReachedHub
// false: on the public URL a TCP connect that never completed, DNS, refused, unreachable, or a gateway answer
// 502/503/504, 520-524 or 530; and no LAN address that answered over TLS with the right pin) and failed for that
// reason gets update.TrialExitUnreachable, which the updater may retry later; anything else (TLS, pin, handshake,
// protocol, no model or runtime) is 3, and the version is marked bad at once.
func trialExit(link hub.LinkStatus) int {
	if link.State != hub.StateConnected && !link.ReachedHub && link.LastError != "" {
		return update.TrialExitUnreachable
	}
	return 3
}

func modelsLoaded(n *node.Node) bool {
	for _, m := range n.Status().Models {
		if m.State == "loaded" {
			return true
		}
	}
	return false
}

func cmdUpdate(args []string) error { return updateOn(goruntime.GOOS, args) }

func updateOn(goos string, args []string) error {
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
	up, why := newUpdater(goos, p, s, creds, log)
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
	if !selfUpdates(goos) {
		fmt.Printf("A Mac does not update itself. This line installs it and keeps the pairing and the settings:\n  %s\n", installLine(creds, up.Channel))
		for _, note := range installNotes(creds) {
			fmt.Println(note)
		}
		return nil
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
	if err := trialFailed(up, c.Manifest.Version, up.Trial(ctx, staged, update.TrialOptions{Args: []string{"--always"}, RequireRuntime: rterr == nil})); err != nil {
		return err
	}
	if err := up.Install(staged); err != nil {
		return err
	}
	fmt.Printf("Updated to %s (the previous binary is kept as %s.prev). Restart the service: %s\n", c.Manifest.Version, up.Exe, restartCommand())
	return nil
}

// rollback puts the version before the last update back; restart restarts the service (nil: it does not run).
// What it prints must work with the older binary, which may not have --unblock.
func rollback(w io.Writer, up *update.Updater, restart func() error) error {
	in := update.LoadState(up.StateDir).Installed
	if in == nil {
		return errors.New("nothing to go back to: no update was installed since the last rollback")
	}
	if err := up.Rollback("by hand"); err != nil {
		return err
	}
	fmt.Fprintf(w, "Back to %s; %s is not installed again by itself. To get it back, run the hub's install.sh; or wait for a newer release.\n", in.Previous, in.Version)
	if restart != nil {
		return restart()
	}
	fmt.Fprintf(w, "A node that is running keeps the newer version until you restart it (the service: %s).\n", restartCommand())
	return nil
}

// trialFailed records the outcome of a hand-run update trial: a failed trial marks the version bad, but a trial
// that Ctrl-C or SIGTERM interrupted marks nothing (as applyUpdate), so the release is offered again.
func trialFailed(up *update.Updater, version string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, update.ErrTrialInterrupted) {
		fmt.Println("Trial interrupted; nothing changed. Run `kinherd-node update` again to retry.")
		return err
	}
	up.TrialFailed(version, err)
	return err
}

func runningNode(p config.Paths) (node.Status, bool) {
	var st node.Status
	b, err := os.ReadFile(filepath.Join(p.State, "status.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		return st, false
	}
	return st, st.PID != os.Getpid() && st.Link.State != hub.StateStopped && time.Since(st.UpdatedAt) < 30*time.Second && processAlive(st.PID)
}

// printUpdateStatus prints the update lines of `status`; off says why there are no updates for this install ("": there are).
func printUpdateStatus(w io.Writer, goos string, p config.Paths, s config.Settings, creds *config.Credentials, off string) {
	if off != "" {
		fmt.Fprintf(w, "Updates:  off: %s\n", off)
		return
	}
	st := update.LoadState(p.State)
	if !selfUpdates(goos) {
		if creds != nil {
			printMacUpdates(w, st, installLine(creds, s.Channel()), installNotes(creds))
		}
		return
	}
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

// printMacUpdates prints what a Mac knows about newer versions, and the line that installs one with its notes.
func printMacUpdates(w io.Writer, st update.State, line string, notes []string) {
	switch {
	case st.Available != "" && update.Compare(st.Available, Version) > 0:
		fmt.Fprintf(w, "Updates:  version %s is there. A Mac does not update itself; this line installs it:\n          %s\n", st.Available, line)
		for _, note := range notes {
			fmt.Fprintf(w, "          %s\n", note)
		}
	case st.LastCheck.IsZero():
		fmt.Fprintln(w, "Updates:  not looked yet; `kinherd-node update` looks for a newer version")
	case strings.HasPrefix(st.LastResult, "check failed"):
		fmt.Fprintf(w, "Updates:  %s (%s)\n", st.LastResult, st.LastCheck.Local().Format("2006-01-02 15:04"))
	default:
		fmt.Fprintf(w, "Updates:  no newer version, last check %s\n", st.LastCheck.Local().Format("2006-01-02 15:04"))
	}
}
