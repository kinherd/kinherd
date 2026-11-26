// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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
	plan   sandboxPlan
	scoped bool       // in a transient scope of its own (memory cap)
	files  []*os.File // extra files for the command (fd 3, 4, …): bwrap's seccomp filter
	clean  func()
}

// launchEnv is the environment of sb's command: llama-server's env, plus the user bus when systemd-run starts it
// (a service gets env from its file; a scope passes it on, and the scope's env tool removes the bus again).
func launchEnv(sb *sandboxed, env []string) []string {
	if filepath.Base(sb.argv[0]) == "systemd-run" {
		return append(slices.Clone(env), userBusEnv()...)
	}
	return env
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
	none := &sandboxed{status: SandboxStatus{Mode: mode, Kind: KindNone, Socket: p.Socket != ""}, argv: engineArgv(p),
		bin: p.Bin, plan: p, clean: func() {}}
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
		sb, err := bwrapSandbox(ctx, p, base)
		if err == nil && mode == SandboxRequire && (!sb.plan.Seccomp || !sb.plan.NoUserns) {
			sb.clean()
			err = errors.New("no system call filter or no way to forbid user namespaces (bwrap 0.8+ needed), which \"require\" needs")
		}
		if err == nil {
			sb.status.Mode = mode
			sb = s.inScope(ctx, p, sb)
			if mode == SandboxRequire && !sb.scoped {
				sb.clean()
				return nil, refused("llm %s: sandbox \"require\": no systemd user manager, so llama-server would have no memory cap of its own", s.ID)
			}
			return sb, nil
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
	sb.argv, sb.scoped = append([]string{run}, scopeArgv(p, unit, envTool, sb.argv)...), true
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
	probe.Bin, probe.Args, probe.Helper = tr, nil, ""
	probeUnit := "kinherd-llm-probe-" + s.ID + ".service"
	err := probeRun(ctx, append(childEnv(os.Environ()), userBusEnv()...), append([]string{um.run}, systemdRunArgv(probe, probeUnit, envFile, unset, props)...)...)
	stopUnit(um.ctl, probeUnit)
	if err != nil {
		os.Remove(envFile)
		return nil, fmt.Errorf("the sandboxed service does not start: %v", err)
	}
	return &sandboxed{status: SandboxStatus{Kind: KindSystemd, Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{um.run}, systemdRunArgv(p, unit, envFile, unset, props)...), unit: unit, bin: p.Bin, plan: p, scoped: true,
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
	// /var: daemon sockets such as LXD's and incus's in /var/lib, /var/snap, a real /var/run (the node's state and
	// models there come back through binds)
	for _, d := range []string{"/mnt", "/media", "/srv", "/run/media", "/var"} {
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

// gpuDevices are the GPU device nodes a sandbox keeps in its private /dev, those that exist.
func gpuDevices() []string {
	r, _ := filepath.Glob("/dev/dri/renderD*") // render nodes only: no display (card*) control
	m, _ := filepath.Glob("/dev/nvidia*")
	d := append(append(r, "/dev/kfd"), m...)
	return slices.DeleteFunc(d, func(d string) bool { fi, err := os.Stat(d); return err != nil || fi.IsDir() })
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

func bwrapSandbox(ctx context.Context, p sandboxPlan, base string) (*sandboxed, error) {
	bw, tr := sandboxTools("bwrap"), sandboxTools("true")
	if bw == "" {
		return nil, errors.New("not installed (in /usr/bin, root-owned)")
	}
	if tr == "" {
		return nil, errors.New("no /usr/bin/true for the start check")
	}
	out, _ := exec.CommandContext(ctx, bw, "--version").Output()
	p.NoUserns = bwrapAtLeast(string(out), 0, 8)
	var filter *os.File
	if prog, ok := seccompProgram(p.Socket == "", p.CPUOnly); ok {
		f, err := os.CreateTemp(base, ".llm-seccomp-")
		if err != nil {
			return nil, err
		}
		os.Remove(f.Name()) // the open file is enough
		if _, err := f.Write(prog); err != nil {
			f.Close()
			return nil, err
		}
		filter, p.Seccomp = f, true
	}
	rewound := func() []*os.File {
		if filter == nil {
			return nil
		}
		_, _ = filter.Seek(0, 0)
		return []*os.File{filter}
	}
	closeFilter := func() {
		if filter != nil {
			filter.Close()
		}
	}
	probe := p
	probe.Bin, probe.Args, probe.Helper = tr, nil, ""
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	pc := exec.CommandContext(pctx, bw, bwrapArgv(probe, homeDirs(), exists)...)
	pc.ExtraFiles = rewound()
	if out, err := pc.CombinedOutput(); err != nil {
		closeFilter()
		return nil, fmt.Errorf("does not start: %v: %s", err, strings.TrimSpace(string(out)))
	}
	_, inScope := userManager(ctx)
	active, missing := bwrapStatus(p, inScope == nil)
	return &sandboxed{status: SandboxStatus{Kind: KindBwrap, Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{bw}, bwrapArgv(p, homeDirs(), exists)...), bin: p.Bin, plan: p, files: rewound(), clean: closeFilter}, nil
}

// bwrapAtLeast reports whether `bwrap --version` output names version major.minor or later.
func bwrapAtLeast(version string, major, minor int) bool {
	f := strings.Fields(version)
	if len(f) < 2 {
		return false
	}
	var a, b int
	if _, err := fmt.Sscanf(f[1], "%d.%d", &a, &b); err != nil {
		return false
	}
	return a > major || (a == major && b >= minor)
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
		argv: append([]string{se, "-f", profileFile, p.Bin}, p.Args...), bin: p.Bin, plan: p, clean: func() { os.Remove(profileFile) }}, nil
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
// root file system is read-only, its /dev holds only the API devices and the GPU nodes, its /dev/shm and
// /dev/mqueue are not the host's, and the files in hidden (the node's files, entries of the home and hidden
// directories, /run's sockets) are not visible in its mount namespace. It returns the protections confirmed and
// those found missing; failed are the missing ones that "require" refuses: every gap the check finds, except a
// shared network namespace for a TCP llama-server (which "require" refuses before the start).
func verifyLinux(pid int, sb SandboxStatus, p sandboxPlan, hidden []string) (active, missing, failed []string) {
	proc := fmt.Sprintf("/proc/%d", pid)
	gap := func(m string, fatal bool) {
		missing = append(missing, m)
		if fatal {
			failed = append(failed, m)
		}
	}
	for _, n := range nsNames {
		mine, err1 := os.Readlink("/proc/self/ns/" + n)
		its, err2 := os.Readlink(proc + "/ns/" + n)
		switch {
		case err1 != nil || err2 != nil:
			gap(fmt.Sprintf("own %s namespace: cannot be checked (%v)", n, errors.Join(err1, err2)), true)
		case mine != its:
			label := "own " + n + " namespace (checked)"
			if n == "net" {
				label = "no network: own network namespace (checked)"
			}
			active = append(active, label)
		default:
			gap("own "+n+" namespace: not separate from the node's", n != "net" || sb.Socket)
		}
	}
	b, err := os.ReadFile(proc + "/status")
	f := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok {
			f[k] = strings.TrimSpace(v)
		}
	}
	if err != nil {
		gap("flags: "+proc+"/status cannot be read: "+err.Error(), true)
	}
	for _, x := range []struct{ key, want, label string }{{"NoNewPrivs", "1", "no new privileges"},
		{"Seccomp", "2", "system call filter"}, {"CapEff", "0000000000000000", "no capabilities"}} {
		switch {
		case err != nil:
		case f[x.key] == x.want:
			active = append(active, x.label+" (checked)")
		default:
			gap(fmt.Sprintf("%s: %s is %q", x.label, x.key, f[x.key]), true)
		}
	}
	if rootReadOnly(proc + "/mountinfo") {
		active = append(active, "file system read-only (checked)")
	} else {
		gap("file system read-only: its root is mounted writable", true)
	}
	// /dev: nothing of the host's but the API devices and the GPU nodes; private shm and mqueue
	devOK := true
	if ents, err := os.ReadDir("/dev"); err == nil {
		for _, e := range ents {
			d := "/dev/" + e.Name()
			if apiDevices[e.Name()] || slices.ContainsFunc(p.Devices, func(g string) bool { return within(d, g) || within(g, d) }) {
				continue
			}
			if _, err := os.Lstat(proc + "/root" + d); err == nil {
				gap(d+" is visible to llama-server", true)
				devOK = false
			}
		}
	}
	if pts, _ := filepath.Glob("/dev/pts/[0-9]*"); len(pts) > 0 {
		for _, t := range pts {
			if _, err := os.Lstat(proc + "/root" + t); err == nil {
				gap(t+" (a terminal) is visible to llama-server", true)
				devOK = false
			}
		}
	}
	if devOK {
		active = append(active, "devices: only the API devices and the GPU nodes (checked)")
	}
	for _, d := range []string{"/dev/shm", "/dev/mqueue"} {
		host, err := os.Stat(d)
		if err != nil {
			continue
		}
		if its, err := os.Stat(proc + "/root" + d); err == nil && os.SameFile(host, its) {
			gap(d+" is the host's", true)
		} else if err == nil {
			active = append(active, "private "+d+" (checked)")
		}
	}
	if socks := socketsVisible(proc+"/root", p.Socket); len(socks) > 0 {
		for _, k := range socks {
			gap(k+" (a socket) is reachable by llama-server", true)
		}
	} else {
		active = append(active, "no other sockets in "+strings.Join(socketRoots, " ")+" (checked)")
	}
	visible := 0
	for _, h := range hidden {
		if _, err := os.Lstat(proc + "/root" + h); err == nil {
			gap(h+" is visible to llama-server", true)
			visible++
		}
	}
	if visible == 0 && len(hidden) > 0 {
		active = append(active, "home directory, /run and the node's files hidden (checked)")
	}
	return active, missing, failed
}

// socketRoots are where daemons keep unix sockets; socketsVisible walks them in llama-server's mount namespace.
var socketRoots = []string{"/var", "/run", "/tmp", "/etc", "/opt", "/usr/local", "/srv", "/mnt", "/media", "/home", "/root", "/dev"}

// socketsVisible are the unix sockets below socketRoots in the file system seen at root (/proc/<pid>/root),
// other than own, at most 8 levels deep and 50000 entries (an error past that is a found "socket" too: the walk
// could not finish).
func socketsVisible(root, own string) []string {
	var found []string
	n := 0
	for _, r := range socketRoots {
		base := root + r
		_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil // unreadable or gone: nothing llama-server can use either
			}
			if n++; n > 50000 {
				found = append(found, base+": too many entries to check")
				return filepath.SkipAll
			}
			rel := strings.TrimPrefix(path, root)
			if d.IsDir() && strings.Count(rel, "/") > 8 {
				return filepath.SkipDir
			}
			if d.Type()&os.ModeSocket != 0 && rel != own {
				found = append(found, rel)
			}
			if len(found) >= 8 {
				return filepath.SkipAll
			}
			return nil
		})
	}
	return found
}

// apiDevices are the /dev entries every sandbox may have (systemd's PrivateDevices=, bwrap's --dev).
var apiDevices = map[string]bool{"null": true, "zero": true, "full": true, "random": true, "urandom": true, "tty": true,
	"ptmx": true, "pts": true, "shm": true, "mqueue": true, "fd": true, "stdin": true, "stdout": true, "stderr": true,
	"core": true, "hugepages": true, "log": true, "char": true}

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

// hiddenProbes are paths a sandboxed llama-server must not see: the node's files (pins, the API key, the env
// file) and a few files of each of its directories (nodeDirs: config.json, the identity, …), entries of the home
// directory and of every hidden directory that are not on the way to a path it may see, /run/user/<uid>, and
// /run's system sockets (D-Bus, systemd, docker).
func hiddenProbes(nodeFiles, nodeDirs []string, p sandboxPlan) []string {
	seen := append(append(append(append(slices.Clone(p.ReadFiles), p.ReadDirs...), p.Write...), p.Dir), p.Devices...)
	seen = slices.DeleteFunc(seen, func(s string) bool { return s == "" })
	onPath := func(h string) bool {
		return slices.ContainsFunc(seen, func(s string) bool { return within(s, h) || within(h, s) })
	}
	var out []string
	add := func(f string) {
		if f != "" && exists(f) && !onPath(f) && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	for _, f := range nodeFiles {
		add(f)
	}
	entries := func(dir string, n int) {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if n == 0 {
				return
			}
			if h := filepath.Join(dir, e.Name()); !onPath(h) {
				add(h)
				n--
			}
		}
	}
	for _, d := range nodeDirs {
		entries(d, 4)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if real, err := filepath.EvalSymlinks(home); err == nil {
			entries(real, 3)
		}
	}
	for _, h := range p.Hide {
		entries(h, 2)
	}
	add(fmt.Sprintf("/run/user/%d", os.Getuid()))
	for _, f := range []string{"/run/dbus", "/run/systemd", "/run/docker.sock", "/var/run/docker.sock", "/var/snap/lxd"} {
		add(f)
	}
	return out
}

// ---- a llama-server left by a node that was killed ----

// runFile records a running llama-server that no systemd unit or scope holds (pid, executable, start time, a
// temporary directory) in the state directory, so the next start can stop one a killed node left behind (macOS
// and unsandboxed or bwrap-only Linux have no parent-death signal for it). Units and scopes are stopped by name.
func runFile(base, id string) string { return filepath.Join(base, "llm-"+id+".run") }

func writeRunFile(base, id string, pid int, bin, tmp string) {
	_ = WritePrivate(runFile(base, id), []byte(fmt.Sprintf("%d\n%s\n%s\n%s\n", pid, bin, tmp, startStamp(pid))))
}

// startStamp identifies process pid's start: its start time (Linux: /proc/<pid>/stat field 22 and the boot id;
// macOS: ps lstart). A reused pid has another one.
func startStamp(pid int) string {
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		i := bytes.LastIndexByte(b, ')')
		f := strings.Fields(string(b[i+1:]))
		boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if len(f) > 19 {
			return f[19] + "@" + strings.TrimSpace(string(boot))
		}
		return ""
	}
	if sandboxGOOS != "darwin" {
		return ""
	}
	out, err := exec.Command("/bin/ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

// stopLeftover stops the llama-server a previous node recorded, only when the record names bin (the llama-server
// this start runs, as pinned) and that process still runs it with the recorded start time (and boot id), and
// removes its temporary directory. It never stops anything by name.
func stopLeftover(base, id, bin string) {
	b, err := os.ReadFile(runFile(base, id))
	if err != nil {
		return
	}
	defer os.Remove(runFile(base, id))
	l := strings.Split(string(b), "\n")
	if len(l) < 4 {
		return
	}
	pid, _ := strconv.Atoi(l[0])
	if pid > 1 && bin != "" && l[1] == bin && l[3] != "" && runsExecutable(pid, bin) && startStamp(pid) == l[3] {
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

// restartError stops llama-server so it starts again (with backoff) under a new plan.
type restartError struct{ error }

// execHelper is the start helper (this program, `kinherd-node llm-exec`), as a real path; "" when it cannot be
// found. Tests replace it.
var execHelper = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return ""
	}
	return exe
}

// dialEngine connects to llama-server's socket once its process is known (want): the socket must be one of this
// user's, not a symlink (llama-server can write its directory), dialled through the directory it is in (dir, an
// open file of it, when the system can: Linux), and the process at the other end must be llama-server's own.
func dialEngine(ctx context.Context, d *net.Dialer, sock string, dir *os.File, want int) (net.Conn, error) {
	if want <= 0 {
		return nil, errors.New("llama-server's process is not known yet")
	}
	fi, err := os.Lstat(sock)
	if err != nil {
		return nil, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); fi.Mode()&os.ModeSocket == 0 || !ok || int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("%s is not llama-server's socket", sock)
	}
	path := sock
	if dir != nil && sandboxGOOS == "linux" { // the directory as opened, whatever its path names now
		path = fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), filepath.Base(sock))
	}
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	pid, uid, err := peerPID(c)
	switch {
	case err != nil:
		c.Close()
		return nil, fmt.Errorf("the peer of %s: %v", sock, err)
	case pid != want || uid != os.Getuid():
		c.Close()
		return nil, fmt.Errorf("%s is served by process %d (uid %d), not llama-server (%d)", sock, pid, uid, want)
	}
	return c, nil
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
