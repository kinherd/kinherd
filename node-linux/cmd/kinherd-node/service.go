// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"kinherd.dev/hub/node-linux/dist"
	"kinherd.dev/hub/node-linux/internal/config"
)

// The service: a systemd user unit on Linux, a launchd user agent on macOS. `kinherd-node install` (and its old name
// install-service) writes it, enables it and starts it; running it again only restarts the node when the unit
// changed (or restart is asked for), so it is safe to repeat.

func unitPath() string {
	if goruntime.GOOS == "darwin" {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, "Library", "LaunchAgents", dist.LaunchdLabel+".plist")
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "systemd", "user", config.ServiceName+".service")
}

func launchdLog() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Logs", config.ServiceName+".log")
}

func systemctl(args ...string) error {
	cmd := exec.Command("systemctl", append([]string{"--user"}, args...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func launchctl(args ...string) error {
	cmd := exec.Command("launchctl", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func launchdTarget() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

// restartCommand restarts the node's service by hand.
func restartCommand() string {
	if goruntime.GOOS == "darwin" {
		return "launchctl kickstart -k " + launchdTarget() + "/" + dist.LaunchdLabel
	}
	return "systemctl --user restart " + config.ServiceName
}

// restartService restarts the node's service as it is installed.
func restartService() error {
	args := strings.Fields(restartCommand())
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// serviceKind names the service manager for messages.
func serviceKind() string {
	if goruntime.GOOS == "darwin" {
		return "launchd agent"
	}
	return "systemd user unit"
}

// serviceAvailable says why this machine has no service manager the node can use (nil when it has one).
func serviceAvailable() error {
	switch goruntime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("launchctl"); err != nil {
			return errors.New("launchctl not found")
		}
		return nil
	case "linux":
		if _, err := exec.LookPath("systemctl"); err != nil {
			return errors.New("no systemd here (systemctl not found)")
		}
		if err := exec.Command("systemctl", "--user", "show-environment").Run(); err != nil {
			return errors.New("no systemd user session here (systemctl --user does not answer)")
		}
		return nil
	}
	return fmt.Errorf("no service support on %s", goruntime.GOOS)
}

// serviceInstalled reports whether a service starts the node here, the one from before the rename included.
func serviceInstalled() bool { return fileExists(unitPath()) || len(legacyServices()) > 0 }

// serviceState is "active", "inactive", "not installed" or what the service manager said.
func serviceState() string {
	if _, err := os.Stat(unitPath()); err != nil {
		if old := legacyServices(); len(old) > 0 {
			return "old service " + old[0].name + " (from before the rename; `kinherd-node install` switches to " + serviceKindName() + ")"
		}
		return "not installed"
	}
	if goruntime.GOOS == "darwin" {
		out, err := exec.Command("launchctl", "print", launchdTarget()+"/"+dist.LaunchdLabel).Output()
		switch {
		case err != nil:
			return "inactive"
		case bytes.Contains(out, []byte("state = running")):
			return "active"
		default:
			return "loaded, not running"
		}
	}
	out, _ := exec.Command("systemctl", "--user", "is-active", config.ServiceName).Output()
	if s := strings.TrimSpace(string(out)); s != "" {
		return s
	}
	return "unknown"
}

func serviceKindName() string {
	if goruntime.GOOS == "darwin" {
		return dist.LaunchdLabel
	}
	return config.ServiceName + ".service"
}

// legacyService is a service file written by a release before the rename to Kinherd.
type legacyService struct {
	path string // the unit file or plist
	name string // the systemd unit or the launchd label
}

// legacyServices finds the old service of this machine: the systemd user unit aigw-node.service, or on macOS a
// launch agent whose label ends in dist.LegacyLaunchdSuffix (matched by suffix, the old prefix is not hard-coded).
func legacyServices() []legacyService {
	if goruntime.GOOS == "darwin" {
		home, _ := os.UserHomeDir()
		files, _ := filepath.Glob(filepath.Join(home, "Library", "LaunchAgents", "*"+dist.LegacyLaunchdSuffix+".plist"))
		var out []legacyService
		for _, f := range files {
			if label := strings.TrimSuffix(filepath.Base(f), ".plist"); label != dist.LaunchdLabel {
				out = append(out, legacyService{path: f, name: label})
			}
		}
		return out
	}
	p := filepath.Join(filepath.Dir(unitPath()), config.LegacyServiceName+".service")
	if _, err := os.Stat(p); err != nil {
		return nil
	}
	return []legacyService{{path: p, name: config.LegacyServiceName + ".service"}}
}

// removeLegacyServices stops and removes the old service, so the old and the new one never run the same node at
// once (they share its directories and keys). It runs before the new service is started.
func removeLegacyServices() {
	for _, l := range legacyServices() {
		if goruntime.GOOS == "darwin" {
			svc := launchdTarget() + "/" + l.name
			_ = launchctl("bootout", svc)
			for i := 0; i < 50 && exec.Command("launchctl", "print", svc).Run() == nil; i++ {
				time.Sleep(200 * time.Millisecond)
			}
			_ = os.Remove(l.path)
		} else {
			_ = systemctl("disable", "--now", l.name)
			_ = os.Remove(l.path)
			_ = systemctl("daemon-reload")
		}
		fmt.Printf("removed the old service %s (%s); the node now runs as %s\n", l.name, l.path, serviceKindName())
	}
}

// writeIfChanged writes b to path unless it already holds exactly b.
func writeIfChanged(path string, b []byte, mode os.FileMode) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, b) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, path)
}

func nodeBinary() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}

// installService writes the service for the current config.json, enables it and, unless noStart, starts it
// (restarting it when the unit changed or restart is set). It reports whether the node was (re)started.
func installService(noStart, restart bool) (started bool, err error) {
	exe, err := nodeBinary()
	if err != nil {
		return false, err
	}
	set, err := config.LoadSettings(paths())
	if err != nil {
		return false, err
	}
	llm := len(set.LLM) > 0
	nodeMB := set.NodeMemoryMB(paths().ModelsInNode())
	removeLegacyServices()
	if goruntime.GOOS == "darwin" {
		return installLaunchd(exe, noStart, restart)
	}
	bin := exe
	if strings.ContainsAny(bin, " \t") {
		bin = `"` + bin + `"`
	}
	changed, err := writeIfChanged(unitPath(), []byte(dist.UnitFor(bin, llm, nodeMB)), 0o644)
	if err != nil {
		return false, err
	}
	if changed {
		fmt.Println("wrote", unitPath())
		if llm {
			fmt.Printf("chat models configured: the node's service is capped at %d MB (nodeMemoryMaxMB); each llama-server runs in its own unit or scope with its own cap (llm[].memoryMaxMB; docs/LLM.md)\n", nodeMB)
		}
	} else {
		fmt.Println("unchanged", unitPath())
	}
	if err := systemctl("daemon-reload"); err != nil {
		return false, fmt.Errorf("systemctl --user daemon-reload: %w (is this a systemd session?)", err)
	}
	if noStart {
		return false, systemctl("enable", config.ServiceName)
	}
	if changed || restart {
		if err := systemctl("enable", config.ServiceName); err != nil {
			return false, err
		}
		return true, systemctl("restart", config.ServiceName)
	}
	return serviceState() != "active", systemctl("enable", "--now", config.ServiceName)
}

func installLaunchd(exe string, noStart, restart bool) (bool, error) {
	_ = os.MkdirAll(filepath.Dir(launchdLog()), 0o755)
	changed, err := writeIfChanged(unitPath(), []byte(dist.LaunchAgent(exe, launchdLog())), 0o644)
	if err != nil {
		return false, err
	}
	if changed {
		fmt.Println("wrote", unitPath())
	} else {
		fmt.Println("unchanged", unitPath())
	}
	if noStart {
		fmt.Printf("start it with: launchctl bootstrap %s %s\n", launchdTarget(), unitPath())
		return false, nil
	}
	return startLaunchd(launchdTarget(), dist.LaunchdLabel, unitPath(), changed, restart, launchdOps{
		run:    launchctl,
		loaded: func(svc string) bool { return exec.Command("launchctl", "print", svc).Run() == nil },
		active: func() bool { return serviceState() == "active" },
		sleep:  time.Sleep,
	})
}

// launchdOps is what startLaunchd needs from launchctl (a fake in tests).
type launchdOps struct {
	run    func(args ...string) error
	loaded func(svc string) bool // launchctl print succeeds
	active func() bool           // the job is running
	sleep  func(time.Duration)
}

// startLaunchd starts the agent, restarting it when its plist changed or restart is set, and reports whether
// the node was (re)started. An unchanged plist is restarted in place (kickstart -k). A changed one has to be
// booted out and bootstrapped again; bootout can return before the old job is gone, and bootstrap then fails
// ("Bootstrap failed: 5: Input/output error"), so it waits for the job to go and retries bootstrap.
func startLaunchd(domain, label, plist string, changed, restart bool, op launchdOps) (bool, error) {
	svc := domain + "/" + label
	loaded := op.loaded(svc)
	switch {
	case loaded && !changed && restart:
		return true, op.run("kickstart", "-k", svc)
	case loaded && !changed:
		was := op.active()
		return !was, op.run("kickstart", svc)
	case loaded:
		_ = op.run("bootout", svc)
		for i := 0; i < 50 && op.loaded(svc); i++ {
			op.sleep(200 * time.Millisecond)
		}
	}
	var err error
	for i := 0; i < 5; i++ {
		if err = op.run("bootstrap", domain, plist); err == nil {
			return true, nil
		}
		if op.loaded(svc) { // loaded after all (a bootstrap that raced with launchd's own load)
			return true, op.run("kickstart", svc)
		}
		op.sleep(time.Second)
	}
	return false, fmt.Errorf("launchctl bootstrap %s %s: %w (the agent is not loaded; run `kinherd-node install` again, or log out and in)", domain, plist, err)
}

// removeService stops the service and deletes its file (uninstall).
func removeService() {
	removeLegacyServices()
	if _, err := os.Stat(unitPath()); err != nil {
		return
	}
	if goruntime.GOOS == "darwin" {
		_ = launchctl("bootout", launchdTarget()+"/"+dist.LaunchdLabel)
		_ = os.Remove(unitPath())
		return
	}
	_ = systemctl("disable", "--now", config.ServiceName)
	_ = os.Remove(unitPath())
	_ = systemctl("daemon-reload")
}

func printServiceHints() {
	if goruntime.GOOS == "darwin" {
		fmt.Printf("started; `kinherd-node status` shows what it does, %s its log.\n", launchdLog())
		return
	}
	fmt.Println("started; `kinherd-node status` shows what it does, `journalctl --user -u kinherd-node -f` its log.")
	fmt.Println("To keep it running while you are logged out (headless boxes): loginctl enable-linger $USER")
}

func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	noStart := fs.Bool("no-start", false, "write and enable the service, do not start it")
	restart := fs.Bool("restart", false, "restart the node even when the service file did not change (after editing config.json)")
	fs.Parse(args)
	if err := serviceAvailable(); err != nil {
		return fmt.Errorf("%w; run the node yourself: kinherd-node run (e.g. under your init system, tmux or a container entrypoint)", err)
	}
	started, err := installService(*noStart, *restart)
	if err != nil {
		return err
	}
	if !*noStart {
		if started {
			printServiceHints()
		} else {
			fmt.Println("already running; `kinherd-node install --restart` restarts it")
		}
	}
	return nil
}
