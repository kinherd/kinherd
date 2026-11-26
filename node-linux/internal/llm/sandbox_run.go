// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// sandboxed is how one llama-server start runs: the command (llama-server itself or a sandbox wrapper around
// it), how to find llama-server's process and stop it, and what contains it.
type sandboxed struct {
	status SandboxStatus
	argv   []string // the command line to run; argv[0] is an absolute path
	unit   string   // systemd: the transient service
	bin    string
	clean  func()
}

// sandboxGOOS is runtime.GOOS; tests replace it.
var sandboxGOOS = runtime.GOOS

// toolDirs are the only places the node runs sandbox programs from (never $PATH).
var toolDirs = []string{"/usr/bin", "/bin"}

// sandboxTools is where a sandbox program (systemd-run, systemctl, bwrap, sandbox-exec, true, env) is: in a
// toolDirs directory, owned by root and not writable by group or others; "" when there is none. Tests replace it.
var sandboxTools = func(name string) string {
	for _, d := range toolDirs {
		p := filepath.Join(d, name)
		if trustedTool(p) {
			return p
		}
	}
	return ""
}

func trustedTool(p string) bool {
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o022 != 0 || fi.Mode().Perm()&0o111 == 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}

// sandbox picks how to run p under the model's sandbox mode. Linux: a transient systemd user service when a
// user manager of systemd 257 or later answers and the properties work (checked by starting `true` with them);
// else bubblewrap when it works, in a systemd scope of its own when a user manager runs; else none (also in a
// scope, for the memory cap). macOS: sandbox-exec with the profile, checked by running `true` under it. The
// environment file of the systemd service and the macOS profile are written to base (the state directory,
// never visible to llama-server). With "require" and no sandbox, or on Linux a TCP llama-server (it keeps the
// host network), it returns a *RefusedError; with "auto" it returns KindNone and says why in Missing.
func (s *Server) sandbox(ctx context.Context, p sandboxPlan, env []string, base string) (*sandboxed, error) {
	mode := s.sandboxMode()
	none := &sandboxed{status: SandboxStatus{Mode: mode, Kind: KindNone, Socket: p.Socket != ""}, argv: append([]string{p.Bin}, p.Args...),
		bin: p.Bin, clean: func() {}}
	if mode == SandboxOff {
		none.status.Missing = []string{"sandbox off (config.json)"}
		return s.inScope(ctx, p, none), nil
	}
	if mode == SandboxRequire && sandboxGOOS == "linux" && p.Socket == "" {
		return nil, refused("llm %s: sandbox \"require\": this llama-server has no unix socket support, so it would listen on "+
			"TCP with the host network; use a llama.cpp build that takes --host PATH.sock (docs/LLM.md, \"Sandbox\")", s.ID)
	}
	var why []string
	switch sandboxGOOS {
	case "linux":
		um, err := userManager(ctx)
		switch {
		case err != nil:
			why = append(why, "systemd: "+err.Error())
		case um.version < systemdMinVersion:
			why = append(why, fmt.Sprintf("systemd: %d is older than %d (no PrivatePIDs=: the engine would see the node's processes)", um.version, systemdMinVersion))
		default:
			sb, err := s.systemdSandbox(ctx, p, env, filepath.Join(base, "llm-"+s.ID+".env"), um)
			if err == nil {
				sb.status.Mode = mode
				return sb, nil
			}
			why = append(why, "systemd: "+err.Error())
		}
		sb, err := bwrapSandbox(ctx, p)
		if err == nil {
			sb.status.Mode = mode
			return s.inScope(ctx, p, sb), nil
		}
		why = append(why, "bwrap: "+err.Error())
	case "darwin":
		sb, err := sandboxExec(ctx, p, filepath.Join(base, "llm-"+s.ID+".sb"))
		if err == nil {
			sb.status.Mode = mode
			return sb, nil
		}
		why = append(why, "sandbox-exec: "+err.Error())
	default:
		why = append(why, "no sandbox on "+sandboxGOOS)
	}
	if mode == SandboxRequire {
		return nil, refused("llm %s: sandbox \"require\" but none works: %s", s.ID, strings.Join(why, "; "))
	}
	none.status.Missing = append([]string{"not sandboxed: llama-server runs with all of your files and the network"}, why...)
	return s.inScope(ctx, p, none), nil
}

// inScope runs sb (bwrap or no sandbox) in a transient scope of the user manager, when one answers, so the
// engine has its own memory cap rather than the node's.
func (s *Server) inScope(ctx context.Context, p sandboxPlan, sb *sandboxed) *sandboxed {
	if sandboxGOOS != "linux" {
		return sb
	}
	if _, err := userManager(ctx); err != nil {
		if sb.status.Kind == KindNone {
			sb.status.Missing = append(sb.status.Missing, "memory cap: no user manager, so llama-server stays in the node's cgroup")
		}
		return sb
	}
	run, envTool := sandboxTools("systemd-run"), sandboxTools("env")
	if envTool == "" {
		return sb
	}
	unit := "kinherd-llm-" + s.ID + ".scope"
	stopUnit(sandboxTools("systemctl"), unit)
	sb.argv = append([]string{run}, scopeArgv(p, unit, envTool, sb.argv)...)
	if sb.status.Kind == KindNone {
		sb.status.Active = append(sb.status.Active, fmt.Sprintf("memory cap %d MB of its own scope (set)", p.MemoryMB))
	} else {
		sb.status.Missing = slices.DeleteFunc(sb.status.Missing, func(m string) bool { return strings.HasPrefix(m, "memory cap:") })
		if !slices.ContainsFunc(sb.status.Active, func(a string) bool { return strings.HasPrefix(a, "memory cap") }) {
			sb.status.Active = append(sb.status.Active, fmt.Sprintf("memory cap %d MB of its own scope (set)", p.MemoryMB))
		}
	}
	return sb
}

// probeRun runs a sandbox probe and returns its error with the first lines of its output.
func probeRun(ctx context.Context, env []string, argv ...string) error {
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, argv[0], argv[1:]...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg != "" {
			return fmt.Errorf("%v: %s", err, msg)
		}
		return err
	}
	return nil
}

// ---- systemd ----

// systemdUnit is the transient unit name of model id (ids are unit-name safe).
func systemdUnit(id string) string { return "kinherd-llm-" + id + ".service" }

type manager struct {
	run, ctl string
	version  int
	env      string // `systemctl --user show-environment`
}

// userManager is the systemd user manager, when one answers; tests replace it.
var userManager = systemdUserManager

func systemdUserManager(ctx context.Context) (*manager, error) {
	run, ctl := sandboxTools("systemd-run"), sandboxTools("systemctl")
	if run == "" || ctl == "" {
		return nil, errors.New("systemd-run not installed (in /usr/bin, root-owned)")
	}
	cmd := exec.CommandContext(ctx, ctl, "--user", "show-environment")
	cmd.Env = append(childEnv(os.Environ()), userBusEnv()...)
	menv, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("no systemd user manager (%v)", err)
	}
	v, err := systemdVersion(ctx, run)
	if err != nil {
		return nil, err
	}
	return &manager{run: run, ctl: ctl, version: v, env: string(menv)}, nil
}

func (s *Server) systemdSandbox(ctx context.Context, p sandboxPlan, env []string, envFile string, um *manager) (*sandboxed, error) {
	if bad := systemdUnsafe(append(append(append(append([]string{p.Bin, p.Dir, envFile}, p.ReadDirs...), p.ReadFiles...), p.Write...), p.Hide...)...); bad != "" {
		return nil, fmt.Errorf("path %q would need quoting in a unit setting", bad)
	}
	for _, a := range p.Args {
		if strings.ContainsAny(a, "%$") {
			return nil, fmt.Errorf("argument %q has '%%' or '$', which systemd would expand", a)
		}
	}
	props, active, missing := systemdProps(p, um.version)
	content, dropped := envFileContent(env)
	if err := WritePrivate(envFile, []byte(content)); err != nil {
		return nil, err
	}
	for _, k := range dropped {
		missing = append(missing, "environment variable "+k+" left out (cannot be written for systemd)")
	}
	unset := managerOnlyEnv(um.env, env)
	unit := systemdUnit(s.ID)
	stopUnit(um.ctl, unit) // one left from a node that did not stop it
	tr := sandboxTools("true")
	if tr == "" {
		os.Remove(envFile)
		return nil, errors.New("no /usr/bin/true for the start check")
	}
	probe := p
	probe.Bin, probe.Args = tr, nil
	probeUnit := "kinherd-llm-probe-" + s.ID + ".service"
	err := probeRun(ctx, append(childEnv(os.Environ()), userBusEnv()...), append([]string{um.run}, systemdRunArgv(probe, probeUnit, envFile, unset, props)...)...)
	stopUnit(um.ctl, probeUnit)
	if err != nil {
		os.Remove(envFile)
		return nil, fmt.Errorf("the sandboxed service does not start: %v", err)
	}
	return &sandboxed{status: SandboxStatus{Kind: KindSystemd, Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{um.run}, systemdRunArgv(p, unit, envFile, unset, props)...), unit: unit, bin: p.Bin,
		clean: func() { stopUnit(um.ctl, unit); os.Remove(envFile) }}, nil
}

func systemdVersion(ctx context.Context, run string) (int, error) {
	out, err := exec.CommandContext(ctx, run, "--version").Output()
	if err != nil {
		return 0, fmt.Errorf("systemd-run --version: %v", err)
	}
	f := strings.Fields(string(out))
	if len(f) < 2 || f[0] != "systemd" {
		return 0, fmt.Errorf("systemd-run --version: unexpected %q", strings.SplitN(string(out), "\n", 2)[0])
	}
	return strconv.Atoi(f[1])
}

// managerOnlyEnv are the variables of the user manager's environment (`systemctl --user show-environment`) that
// env does not set: the transient service would inherit them (LD_PRELOAD, GGML_*, … set with environment.d).
func managerOnlyEnv(show string, env []string) []string {
	keep := map[string]bool{}
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		keep[k] = true
	}
	var out []string
	sc := bufio.NewScanner(strings.NewReader(show))
	for sc.Scan() {
		k, _, ok := strings.Cut(sc.Text(), "=")
		if ok && envKey.MatchString(k) && !keep[k] {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func stopUnit(ctl, unit string) {
	if ctl == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, a := range [][]string{{"stop", unit}, {"reset-failed", unit}} {
		cmd := exec.CommandContext(ctx, ctl, append([]string{"--user"}, a...)...)
		cmd.Env = append(childEnv(os.Environ()), userBusEnv()...)
		_ = cmd.Run()
	}
}

// nodeUnit is the user manager unit the node runs in (its service, or the scope of a terminal session started
// by the user manager), or "" when it does not run in the user manager.
func nodeUnit() string {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	var path string
	for _, l := range strings.Split(string(b), "\n") {
		if p, ok := strings.CutPrefix(l, "0::"); ok {
			path = p
		}
	}
	base := filepath.Base(path)
	if strings.Contains(path, "/user@") && (strings.HasSuffix(base, ".service") || strings.HasSuffix(base, ".scope")) &&
		!strings.HasPrefix(base, "user@") && systemdUnsafe("/"+base) == "" {
		return base
	}
	return ""
}

// ---- bubblewrap ----

// homeDirs are the home directories a bwrap sandbox hides (it hides /run, with /run/user, too).
func homeDirs() []string { return []string{"/home", "/root"} }

// hiddenDirs are the other directories that usually hold users' or the node's files and that a Linux sandbox
// hides, those that exist: /mnt, /media, /srv, /run/media, $HOME when it is not in /home or /root, and the node's
// own directories (extra: its config, data and state directories) when they are not inside one of those.
func hiddenDirs(extra ...string) []string {
	if sandboxGOOS != "linux" {
		return nil
	}
	var h []string
	add := func(d string) {
		if d == "" || d == "/" || !exists(d) {
			return
		}
		d = filepath.Clean(d)
		if real, err := filepath.EvalSymlinks(d); err == nil {
			d = real
		}
		for _, o := range append(homeDirs(), h...) {
			if within(d, o) {
				return
			}
		}
		h = slices.DeleteFunc(h, func(o string) bool { return within(o, d) })
		h = append(h, d)
	}
	for _, d := range []string{"/mnt", "/media", "/srv", "/run/media"} {
		add(d)
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(home)
	}
	for _, d := range extra {
		add(d)
	}
	slices.Sort(h)
	return h
}

// gpuDevices are the GPU device nodes a bwrap sandbox keeps in its minimal /dev.
func gpuDevices() []string {
	d := []string{"/dev/dri", "/dev/kfd"}
	m, _ := filepath.Glob("/dev/nvidia*")
	return append(d, m...)
}

// userBusEnv are the variables systemd-run and systemctl need to reach the user manager.
func userBusEnv() []string {
	var e []string
	for _, k := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if v, ok := os.LookupEnv(k); ok {
			e = append(e, k+"="+v)
		}
	}
	return e
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func bwrapSandbox(ctx context.Context, p sandboxPlan) (*sandboxed, error) {
	bw, tr := sandboxTools("bwrap"), sandboxTools("true")
	if bw == "" {
		return nil, errors.New("not installed (in /usr/bin, root-owned)")
	}
	if tr == "" {
		return nil, errors.New("no /usr/bin/true for the start check")
	}
	probe := p
	probe.Bin, probe.Args = tr, nil
	if err := probeRun(ctx, nil, append([]string{bw}, bwrapArgv(probe, homeDirs(), exists)...)...); err != nil {
		return nil, fmt.Errorf("does not start: %v", err)
	}
	_, inScope := userManager(ctx)
	active, missing := bwrapStatus(p, inScope == nil)
	return &sandboxed{status: SandboxStatus{Kind: KindBwrap, Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{bw}, bwrapArgv(p, homeDirs(), exists)...), bin: p.Bin, clean: func() {}}, nil
}

// ---- macOS ----

// sandboxExec checks the profile by running /usr/bin/true under it (so an outer sandbox that refuses a nested
// one makes "auto" fall back) and returns the sandbox-exec command for p with the profile in profileFile.
func sandboxExec(ctx context.Context, p sandboxPlan, profileFile string) (*sandboxed, error) {
	se, tr := sandboxTools("sandbox-exec"), sandboxTools("true")
	if se == "" {
		return nil, errors.New("not installed")
	}
	if tr == "" {
		return nil, errors.New("no /usr/bin/true for the start check")
	}
	probe := p
	probe.Bin, probe.ReadFiles = tr, append(slices.Clone(p.ReadFiles), tr)
	if err := probeRun(ctx, nil, se, "-p", sbplProfile(probe), tr); err != nil {
		return nil, fmt.Errorf("the profile does not apply: %v", err)
	}
	if err := WritePrivate(profileFile, []byte(sbplProfile(p))); err != nil {
		return nil, err
	}
	active, missing := sandboxExecStatus(p)
	return &sandboxed{status: SandboxStatus{Kind: KindSandboxExec, Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{se, "-f", profileFile, p.Bin}, p.Args...), bin: p.Bin, clean: func() { os.Remove(profileFile) }}, nil
}

// ---- the running process ----

// pid is llama-server's process id: the wrapper's for sandbox-exec (it execs llama-server) and no sandbox, the
// unit's main process for systemd (systemd's record, which the engine cannot change), and for bwrap the
// wrapper's direct child that runs the binary (--as-pid-1: llama-server itself, not something it started). 0
// while it is not found yet.
func (sb *sandboxed) pid(cmd *exec.Cmd) int {
	switch sb.status.Kind {
	case KindSystemd:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, sandboxTools("systemctl"), "--user", "show", "-p", "MainPID", "--value", sb.unit)
		c.Env = append(childEnv(os.Environ()), userBusEnv()...)
		out, err := c.Output()
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
		if n <= 0 || !runsExecutable(n, sb.bin) { // right after the start the main process may still be systemd's own
			return 0
		}
		return n
	case KindBwrap:
		return childRunning(cmd.Process.Pid, sb.bin)
	default:
		return cmd.Process.Pid
	}
}

// stop asks llama-server to stop (SIGTERM). For bwrap only while pid is still the wrapper's child.
func (sb *sandboxed) stop(cmd *exec.Cmd, pid int) error {
	switch {
	case sb.status.Kind == KindSystemd:
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, sandboxTools("systemctl"), "--user", "kill", "--signal=SIGTERM", sb.unit)
		c.Env = append(childEnv(os.Environ()), userBusEnv()...)
		return c.Run()
	case sb.status.Kind == KindBwrap:
		if pid > 0 && parentOf(pid) == cmd.Process.Pid {
			return syscall.Kill(pid, syscall.SIGTERM)
		}
		return cmd.Process.Kill() // --die-with-parent ends the sandbox
	default:
		return cmd.Process.Signal(syscall.SIGTERM)
	}
}

// parentOf is pid's parent process id (Linux), or 0.
func parentOf(pid int) int {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(f[1])
	return n
}

// childRunning is the direct child of parent whose executable is bin, or 0.
func childRunning(parent int, bin string) int {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	want, err := os.Stat(bin)
	if err != nil {
		return 0
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || parentOf(pid) != parent {
			continue
		}
		if fi, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid)); err == nil && os.SameFile(fi, want) {
			return pid
		}
	}
	return 0
}

// ---- the check of the running process (Linux) ----

// nsNames are the namespaces compared with the node's own.
var nsNames = []string{"user", "mnt", "pid", "net", "ipc", "uts"}

// checksRunning reports whether the sandbox of a started llama-server is checked on the running process (Linux);
// verifyRunning is that check. Tests replace both.
var (
	checksRunning = func(sb *sandboxed) bool { return sandboxGOOS == "linux" && sb.status.Kind != KindNone }
	startSandbox  = (*Server).sandbox
	verifyRunning = verifyLinux
)

// verifyLinux checks the running llama-server pid against what its sandbox should give it, from outside: its
// namespaces differ from the node's, its flags (no new privileges, a system call filter, no capabilities), its
// root file system is read-only, and the files in hidden (the node's key and pin files, entries of the home
// directory) are not visible in its mount namespace. It returns the protections confirmed and those found
// missing; failed are the missing ones that "require" refuses (namespaces, read-only root, a visible file).
func verifyLinux(pid int, sb SandboxStatus, hidden []string) (active, missing, failed []string) {
	proc := fmt.Sprintf("/proc/%d", pid)
	for _, n := range nsNames {
		mine, err1 := os.Readlink("/proc/self/ns/" + n)
		its, err2 := os.Readlink(proc + "/ns/" + n)
		switch {
		case err1 != nil || err2 != nil:
			m := fmt.Sprintf("own %s namespace: cannot be checked (%v)", n, errors.Join(err1, err2))
			missing, failed = append(missing, m), append(failed, m)
		case mine != its:
			label := "own " + n + " namespace (checked)"
			if n == "net" {
				label = "no network: own network namespace (checked)"
			}
			active = append(active, label)
		default:
			m := "own " + n + " namespace: not separate from the node's"
			missing = append(missing, m)
			if n == "user" || n == "mnt" || n == "pid" || (n == "net" && sb.Socket) {
				failed = append(failed, m)
			}
		}
	}
	if b, err := os.ReadFile(proc + "/status"); err == nil {
		f := map[string]string{}
		for _, l := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(l, ":"); ok {
				f[k] = strings.TrimSpace(v)
			}
		}
		for _, x := range []struct{ key, want, label string }{{"NoNewPrivs", "1", "no new privileges"},
			{"Seccomp", "2", "system call filter"}, {"CapEff", "0000000000000000", "no capabilities"}} {
			if f[x.key] == x.want {
				active = append(active, x.label+" (checked)")
			} else if x.key != "Seccomp" || sb.Kind == KindSystemd {
				missing = append(missing, fmt.Sprintf("%s: %s is %q", x.label, x.key, f[x.key]))
			}
		}
	}
	if rootReadOnly(proc + "/mountinfo") {
		active = append(active, "file system read-only (checked)")
	} else {
		m := "file system read-only: its root is mounted writable"
		missing, failed = append(missing, m), append(failed, m)
	}
	visible := 0
	for _, h := range hidden {
		if _, err := os.Lstat(proc + "/root" + h); err == nil {
			m := h + " is visible to llama-server"
			missing, failed = append(missing, m), append(failed, m)
			visible++
		}
	}
	if visible == 0 && len(hidden) > 0 {
		active = append(active, "home directory and the node's files hidden (checked)")
	}
	return active, missing, failed
}

// rootReadOnly reports whether the "/" mount in mountinfo is read-only.
func rootReadOnly(mountinfo string) bool {
	b, err := os.ReadFile(mountinfo)
	if err != nil {
		return false
	}
	ro := false
	for _, l := range strings.Split(string(b), "\n") { // the last "/" mount is the one on top
		f := strings.Fields(l)
		if len(f) > 5 && f[4] == "/" {
			ro = slices.Contains(strings.Split(f[5], ","), "ro")
		}
	}
	return ro
}

// hiddenProbes are paths a sandboxed llama-server must not see: the node's files (pins, the API key) and a few
// entries of the home directory that are not on the way to a path it may see.
func hiddenProbes(nodeFiles []string, p sandboxPlan) []string {
	var out []string
	for _, f := range nodeFiles {
		if f != "" && exists(f) {
			out = append(out, f)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return out
	}
	home, _ = filepath.EvalSymlinks(home)
	ents, _ := os.ReadDir(home)
	seen := append(append(append(slices.Clone(p.ReadFiles), p.ReadDirs...), p.Write...), p.Dir)
	n := 0
	for _, e := range ents {
		h := filepath.Join(home, e.Name())
		if n >= 3 || slices.ContainsFunc(seen, func(s string) bool { return within(s, h) }) {
			continue
		}
		out, n = append(out, h), n+1
	}
	return out
}

// ---- a llama-server left by a node that was killed ----

// runFile records the running llama-server (pid, executable, a temporary directory) in the state directory, so
// the next start can stop one a killed node left behind (macOS and unsandboxed Linux have no parent-death signal).
func runFile(base, id string) string { return filepath.Join(base, "llm-"+id+".run") }

func writeRunFile(base, id string, pid int, bin, tmp string) {
	_ = WritePrivate(runFile(base, id), []byte(fmt.Sprintf("%d\n%s\n%s\n", pid, bin, tmp)))
}

// stopLeftover stops the llama-server a previous node recorded, when that process still runs the recorded
// executable, and removes its temporary directory.
func stopLeftover(base, id string) {
	b, err := os.ReadFile(runFile(base, id))
	if err != nil {
		return
	}
	defer os.Remove(runFile(base, id))
	l := strings.Split(string(b), "\n")
	if len(l) < 3 {
		return
	}
	pid, _ := strconv.Atoi(l[0])
	if pid > 1 && l[1] != "" && runsExecutable(pid, l[1]) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	if tmp := l[2]; tmp != "" && strings.HasPrefix(filepath.Base(tmp), "kn-llm-") {
		os.RemoveAll(tmp)
	}
}

// runsExecutable reports whether process pid runs the file bin.
func runsExecutable(pid int, bin string) bool {
	want, err := os.Stat(bin)
	if err != nil {
		return false
	}
	if fi, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		return os.SameFile(fi, want)
	}
	if sandboxGOOS != "darwin" {
		return false
	}
	out, err := exec.Command("/bin/ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	fi, err := os.Stat(strings.TrimSpace(string(out)))
	return err == nil && os.SameFile(fi, want)
}

// socketCapable is socketSupport; tests replace it.
var socketCapable = socketSupport

// socketSupport reports whether the llama-server binary at bin can listen on a unix socket (`--host
// PATH.sock`): its help text says so.
func socketSupport(bin string) bool {
	f, err := os.Open(bin)
	if err != nil {
		return false
	}
	defer f.Close()
	return containsStream(f, []byte("UNIX socket"))
}

func containsStream(r io.Reader, needle []byte) bool {
	buf := make([]byte, 1<<20)
	var tail []byte
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := append(tail, buf[:n]...)
			if bytes.Contains(chunk, needle) {
				return true
			}
			if k := len(needle) - 1; len(chunk) > k {
				tail = append([]byte(nil), chunk[len(chunk)-k:]...)
			} else {
				tail = chunk
			}
		}
		if err != nil {
			return false
		}
	}
}
