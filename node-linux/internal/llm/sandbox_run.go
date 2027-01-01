// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"bytes"
	"context"
	"debug/elf"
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
// toolDirs directory, owned by root and not writable by others, nor by its group unless that is root's private
// group (groupWrite); "" when there is none. Tests replace it.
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
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o002 != 0 || fi.Mode().Perm()&0o111 == 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 {
		return false
	}
	ok, _ = groupWrite(fi.Mode().Perm(), 0, int(st.Gid), p)
	return ok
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
	paths := append(append(append(append([]string{p.Bin, p.Dir, envFile}, p.ReadDirs...), p.ReadFiles...), p.Write...), p.Root...)
	for _, l := range p.ReadLinks {
		paths = append(paths, l[0], l[1])
	}
	if bad := systemdUnsafe(paths...); bad != "" {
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
	return keepGPU(append(append(r, "/dev/kfd"), m...)) // not /dev/nvidia-caps: MIG configuration and monitoring
}

// keepGPU are the device nodes of d a sandbox may have: no directories, no display mode setting
// (nvidia-modeset), no UVM debugging interface (nvidia-uvm-tools).
func keepGPU(d []string) []string {
	return slices.DeleteFunc(d, func(d string) bool {
		// no display mode setting, no UVM debugging interface
		if b := filepath.Base(d); b == "nvidia-modeset" || b == "nvidia-uvm-tools" {
			return true
		}
		fi, err := os.Stat(d)
		return err != nil || fi.IsDir()
	})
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
	pc := exec.CommandContext(pctx, bw, bwrapArgv(probe)...)
	pc.ExtraFiles = rewound()
	if out, err := pc.CombinedOutput(); err != nil {
		closeFilter()
		return nil, fmt.Errorf("does not start: %v: %s", err, strings.TrimSpace(string(out)))
	}
	_, inScope := userManager(ctx)
	active, missing := bwrapStatus(p, inScope == nil)
	return &sandboxed{status: SandboxStatus{Kind: KindBwrap, Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{bw}, bwrapArgv(p)...), bin: p.Bin, plan: p, files: rewound(), clean: closeFilter}, nil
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
	socks, abstract, relative := socketsReachable(proc+"/root", p.Socket)
	files, unfinished := socketFiles(proc+"/root", p.Socket, walkedDirs(p))
	all := append(slices.Clone(socks), files...)
	slices.Sort(all)
	for _, k := range slices.Compact(all) {
		gap(k+" (a socket) is reachable by llama-server", true)
	}
	for _, d := range unfinished { // what the walk did not see may hold a socket
		gap("the walk for socket files in "+d+" did not finish (8 levels, 20000 entries)", true)
	}
	if relative > 0 { // any local user can bind one: not a reason to stop a model, but said
		gap(fmt.Sprintf("%d sockets of the host were bound by a relative name and cannot be checked", relative), false)
	}
	complete := len(unfinished) == 0
	if len(socks)+len(files) == 0 && complete && relative == 0 {
		active = append(active, "no socket of the host's "+netUnix+" in its root, and no socket file in "+strings.Join(walkedDirs(p), " ")+" (checked)")
	}
	missingBound := 0
	for _, r := range p.Root { // what the allow-list binds is there (a tmpfs did not cover it)
		if _, err := os.Lstat(proc + "/root" + r); err != nil {
			gap(r+" (bound for llama-server) is not in its root", true)
			missingBound++
		}
	}
	if extra, err := usrLocalExtra(proc+"/root", boundPaths(p)); err != nil {
		gap("/usr/local in its root cannot be walked: "+err.Error(), true)
	} else if len(extra) > 0 {
		gap("/usr/local holds more than the paths bound there: "+strings.Join(extra, " "), true)
	} else if missingBound == 0 {
		active = append(active, "the bound loader files are there, /usr/local holds nothing else (checked)")
	}
	if ents, err := os.ReadDir(proc + "/root"); err != nil {
		gap("its root cannot be listed: "+err.Error(), true)
	} else {
		want := rootEntries(p)
		var extra []string
		for _, e := range ents {
			if !want[e.Name()] {
				extra = append(extra, "/"+e.Name())
			}
		}
		if len(extra) > 0 {
			gap("its root has entries outside the allow-list: "+strings.Join(extra, " "), true)
		} else {
			active = append(active, "root: only the allow-list's top-level entries (checked)")
		}
	}
	if !sb.Socket && abstract > 0 { // a shared network namespace reaches the host's abstract sockets
		gap(fmt.Sprintf("%d abstract unix sockets of the host are reachable (TCP mode shares the network namespace)", abstract), false)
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

// netUnix is the node's list of unix sockets (its network namespace's, the host's for a node on the host).
var netUnix = "/proc/self/net/unix"

// socketsReachable are the path sockets in netUnix that exist as sockets in the file system seen at root
// (/proc/<pid>/root), by their names as bound and as they resolve now, other than own; the number of abstract (@)
// sockets in it; and the number bound by a relative name (which cannot be checked).
func socketsReachable(root, own string) (found []string, abstract, relative int) {
	b, err := os.ReadFile(netUnix)
	if err != nil {
		return []string{netUnix + " cannot be read: " + err.Error()}, 0, 0
	}
	seen := map[string]bool{}
	for i, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if i == 0 || len(f) < 8 {
			continue
		}
		path := strings.Join(f[7:], " ")
		switch {
		case strings.HasPrefix(path, "@"):
			abstract++
		case !strings.HasPrefix(path, "/"):
			relative++
		case path == own || seen[path]:
		default:
			seen[path] = true
			names := []string{path}
			if r, err := filepath.EvalSymlinks(path); err == nil && r != path && r != own {
				names = append(names, r) // bound through a symlink: where it is now
			}
			for _, n := range names {
				if fi, err := os.Lstat(root + n); err == nil && fi.Mode()&os.ModeSocket != 0 {
					found = append(found, n)
				}
			}
		}
	}
	slices.Sort(found)
	return slices.Compact(found), abstract, relative
}

// socketFiles walks dirs (in the file system seen at root) for socket files other than own, at most 8 levels and
// 20000 entries; unfinished are the dirs whose walk could not finish.
func socketFiles(root, own string, dirs []string) (found, unfinished []string) {
	n := 0
	for _, d := range dirs {
		base := root + d
		done := true
		err := filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				if path == base && errors.Is(err, os.ErrNotExist) {
					return nil // not in its root
				}
				done = false
				return nil
			}
			if n++; n > 20000 {
				done = false
				return filepath.SkipAll
			}
			rel := strings.TrimPrefix(path, root)
			if e.IsDir() && strings.Count(strings.TrimPrefix(rel, d), "/") > 8 {
				done = false
				return filepath.SkipDir
			}
			if e.Type()&os.ModeSocket != 0 && rel != own {
				found = append(found, rel)
			}
			return nil
		})
		if err != nil || !done {
			unfinished = append(unfinished, d)
		}
	}
	return found, unfinished
}

// walkedDirs are the parts of llama-server's root that no distribution package fills: the root's directories
// outside /usr and /lib* (dedicated llama.cpp directories, sandboxReadPaths) and the scanned llama.cpp
// directories. /usr/local is not in the root (an empty tmpfs; the loader's files there come one by one).
func walkedDirs(p sandboxPlan) []string {
	var out []string
	for _, r := range append(slices.Clone(p.Root), p.ReadDirs...) {
		if fi, err := os.Stat(r); err == nil && fi.IsDir() && !slices.ContainsFunc(systemRoots, func(s string) bool { return within(r, s) && !within(r, "/usr/local") }) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// rootEntries are the top-level names llama-server's root may have: those of its allow-list and own paths, the
// API file systems, /tmp, and what systemd creates (run, var).
func rootEntries(p sandboxPlan) map[string]bool {
	ok := map[string]bool{"proc": true, "sys": true, "dev": true, "tmp": true, "run": true, "var": true}
	paths := append(append(append(append(append(slices.Clone(p.Root), p.ReadDirs...), p.ReadFiles...), p.Write...), p.Devices...), p.Dir)
	for _, l := range p.RootLinks {
		paths = append(paths, l[0])
	}
	for _, x := range paths {
		if t := strings.SplitN(strings.TrimPrefix(x, "/"), "/", 2)[0]; t != "" {
			ok[t] = true
		}
	}
	return ok
}

// apiDevices are the /dev entries every sandbox may have (systemd's PrivateDevices=, bwrap's --dev).
var apiDevices = map[string]bool{"null": true, "zero": true, "full": true, "random": true, "urandom": true, "tty": true,
	"ptmx": true, "pts": true, "shm": true, "mqueue": true, "fd": true, "stdin": true, "stdout": true, "stderr": true,
	"core": true, "hugepages": true, "log": true, "char": true}

// rootReadOnly reports whether the "/" mount in mountinfo, and /tmp, /run and /var/tmp when they are mounts of
// their own, are read-only.
func rootReadOnly(mountinfo string) bool {
	b, err := os.ReadFile(mountinfo)
	if err != nil {
		return false
	}
	ro := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") { // the last mount at a point is the one on top
		f := strings.Fields(l)
		if len(f) > 5 && slices.Contains([]string{"/", "/tmp", "/run", "/var/tmp"}, f[4]) {
			ro[f[4]] = slices.Contains(strings.Split(f[5], ","), "ro")
		}
	}
	if len(ro) == 0 || !ro["/"] {
		return false
	}
	for _, v := range ro {
		if !v {
			return false
		}
	}
	return true
}

// hiddenProbes are paths a sandboxed llama-server must not see: the node's files (pins, the API key, the env
// file) and a few files of each of its directories (nodeDirs: config.json, the identity, …), entries of the home
// directory and of every hidden directory that are not on the way to a path it may see, /run/user/<uid>, and
// /run's system sockets (D-Bus, systemd, docker).
func hiddenProbes(nodeFiles, nodeDirs []string, p sandboxPlan) []string {
	seen := append(append(append(append(slices.Clone(p.ReadFiles), p.ReadDirs...), p.Write...), p.Dir), p.Devices...)
	for _, r := range p.Root { // only the root's non-system entries (sandboxReadPaths, llama.cpp dirs) count as seen
		if !slices.ContainsFunc(systemRoots, func(sr string) bool { return within(r, sr) && !within(r, "/usr/local") }) && !slices.Contains(rootEtc, r) {
			seen = append(seen, r)
		}
	}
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
	for _, f := range nodeFiles { // always probed: the node's own files must never be in the root
		if f != "" && exists(f) && !slices.Contains(out, f) {
			out = append(out, f)
		}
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
	for _, h := range hiddenDirs(nodeDirs...) { // places with users' files and daemon sockets: none of it is in the root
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
//
// When the recorded process still runs, with its start time, but the recorded binary is not this start's (an
// upgrade while a killed node's engine kept running), it is left alone, the record kept, and the returned warning
// says so (for the status).
func stopLeftover(base, id, bin string) (warning string) {
	kept := keptFile(base, id)
	if w := stillKept(kept); w != "" { // one kept earlier: as long as it runs, say so
		warning = w
	}
	b, err := os.ReadFile(runFile(base, id))
	if err != nil {
		return warning
	}
	l := strings.Split(string(b), "\n")
	if len(l) < 4 {
		os.Remove(runFile(base, id))
		return warning
	}
	pid, _ := strconv.Atoi(l[0])
	alive := pid > 1 && l[1] != "" && l[3] != "" && runsExecutable(pid, l[1]) && startStamp(pid) == l[3]
	if alive && l[1] != bin { // kept under its own name: the next start's record does not overwrite it
		_ = os.Rename(runFile(base, id), kept)
		return stillKept(kept)
	}
	if alive {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	os.Remove(runFile(base, id))
	if tmp := l[2]; tmp != "" && strings.HasPrefix(filepath.Base(tmp), "kn-llm-") {
		os.RemoveAll(tmp)
	}
	return warning
}

// keptFile is where stopLeftover keeps the record of a previous node's llama-server it left alone.
func keptFile(base, id string) string { return filepath.Join(base, "llm-"+id+".kept.run") }

// stillKept is the warning for the kept record at path while its process still runs; the record goes away when
// it does not.
func stillKept(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	l := strings.Split(string(b), "\n")
	pid := 0
	if len(l) >= 4 {
		pid, _ = strconv.Atoi(l[0])
	}
	if pid <= 1 || !runsExecutable(pid, l[1]) || startStamp(pid) != l[3] {
		os.Remove(path)
		return ""
	}
	return fmt.Sprintf("a llama-server a previous node started still runs (pid %d, %s), and it is not this model's "+
		"llama-server: the node leaves it alone; stop it yourself (record: %s)", pid, l[1], path)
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
		fd, err := syscall.Dup(int(dir.Fd())) // its own descriptor: the node may close dir meanwhile
		if err != nil {
			return nil, err
		}
		defer syscall.Close(fd)
		path = fmt.Sprintf("/proc/self/fd/%d/%s", fd, filepath.Base(sock))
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

// PeerPID is the process id and uid of the other end of a unix socket connection (an error where the system
// cannot tell).
func PeerPID(c net.Conn) (pid, uid int, err error) { return peerPID(c) }

// takesSocket reports whether the llama-server at bin can listen on a unix socket (`--host PATH.sock`): its help
// text says so. A build with shared libraries has that text in libllama-common, so the pinned libllama* libraries
// (watch) that the binary links count too; one that only lies in the same directory does not.
func takesSocket(bin string, watch []Watch) bool {
	if socketCapable(bin) {
		return true
	}
	return slices.ContainsFunc(linkedLlamaLibs(bin), func(l string) bool {
		return strings.HasPrefix(filepath.Base(l), "libllama") &&
			slices.ContainsFunc(watch, func(w Watch) bool { return w.Path == l && !w.dir }) && socketCapable(l)
	})
}

// socketCapable is socketSupport; tests replace it.
var socketCapable = socketSupport

// socketSupport reports whether the program or library file holds llama-server's help text for unix sockets.
func socketSupport(file string) bool {
	f, err := os.Open(file)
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

// ---- the allow-list root (Linux) ----

// rootFixed are the system directories every Linux sandbox shows read-only: the installed software and the
// loader's paths (a merged /bin, /lib… is shown as its symlink).
var rootFixed = []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/lib32", "/libx32"}

// rootEtc are the few files of /etc llama-server and the GPU runtimes read: the loader's cache and
// configuration, the time zone, alternatives (library symlinks), and the GPU drivers' registries.
var rootEtc = []string{"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d", "/etc/localtime", "/etc/alternatives",
	"/etc/OpenCL", "/etc/vulkan", "/etc/glvnd", "/etc/egl", "/etc/nvidia"}

// loaderFiles are the files the loader opens for files (the pinned binary and libraries): each linked library as
// the loader finds it and its real file, and the ELF interpreter (as named and real).
func loaderFiles(files []string) []string {
	var out []string
	seen := map[string]bool{}
	var walk func(file, exe string, exeRpaths []string, depth int)
	walk = func(file, exe string, exeRpaths []string, depth int) {
		if depth > 8 || seen[file] {
			return
		}
		seen[file] = true
		if f, err := elf.Open(file); err == nil {
			for _, p := range f.Progs {
				if p.Type == elf.PT_INTERP && p.Filesz > 1 && p.Filesz < 4096 {
					b := make([]byte, p.Filesz)
					if _, err := p.ReadAt(b, 0); err == nil {
						i := strings.TrimRight(string(b), "\x00")
						out = append(out, i)
						if r, err := filepath.EvalSymlinks(i); err == nil {
							out = append(out, r)
						}
					}
				}
			}
			f.Close()
		}
		needed, rpaths, kind := dynDeps(file)
		if kind != "elf" {
			return
		}
		if depth == 0 {
			exeRpaths = rpaths
		}
		for _, n := range needed {
			found := resolveDep(n, file, exe, append(slices.Clone(rpaths), exeRpaths...), kind)
			if found == "" {
				continue
			}
			out = append(out, found)
			real, err := filepath.EvalSymlinks(found)
			if err != nil {
				continue
			}
			out = append(out, real)
			walk(real, exe, exeRpaths, depth+1)
		}
	}
	for _, f := range files {
		walk(f, f, nil, 0)
	}
	return out
}

// systemRoots are where whole directories of the loader's files may be shown: the distribution's library trees.
var systemRoots = []string{"/usr", "/lib", "/lib64", "/lib32", "/libx32"}

// rootPaths is the allow-list a Linux sandbox shows read-only besides p's own paths: binds are directories and
// files, links the fixed root's symlinks (a merged /lib) with their targets. The loader's files outside /usr and
// /lib* come one by one (their directory whole only when it holds nothing but llama.cpp's files and is not in or
// above protected: home and node directories). extra are llm[].sandboxReadPaths (checked by checkReadPaths).
// Paths inside another one are left out; nothing that does not exist is listed.
func rootPaths(p sandboxPlan, extra, protected []string) (binds []string, links [][2]string) {
	var cand []string
	for _, r := range rootFixed {
		fi, err := os.Lstat(r)
		switch {
		case err != nil:
		case fi.Mode()&os.ModeSymlink != 0:
			if t, err := os.Readlink(r); err == nil {
				links = append(links, [2]string{r, t})
			}
		case fi.IsDir():
			cand = append(cand, r)
		}
	}
	for _, e := range rootEtc {
		if exists(e) {
			cand = append(cand, e)
		}
	}
	elfFiles := []string{p.Bin}
	for _, f := range p.ReadFiles {
		if b := filepath.Base(f); strings.Contains(b, ".so") || f == p.Helper {
			elfFiles = append(elfFiles, f)
		}
	}
	cand = append(cand, loaderBinds(loaderFiles(elfFiles), protected)...)
	cand = append(cand, extra...)
	// a path through a fixed symlink (/lib/x86_64-linux-gnu) is already there as its target (/usr/lib/…)
	cand = slices.DeleteFunc(cand, func(c string) bool {
		for _, l := range links {
			if within(c, l[0]) {
				return true
			}
		}
		return !exists(c)
	})
	return outermost(cand), links
}

// outermost are paths without those inside another one; /usr/local is not inside /usr (an empty tmpfs covers it
// in the root, so what is bound there stays listed).
func outermost(paths []string) []string {
	cand := slices.Clone(paths)
	slices.Sort(cand)
	cand = slices.Compact(cand)
	var out []string
	for _, c := range cand {
		if !slices.ContainsFunc(out, func(b string) bool { return within(c, b) && !(b == "/usr" && within(c, "/usr/local")) }) {
			out = append(out, c)
		}
	}
	return out
}

// readPathsDenied are the places sandboxReadPaths may not be in or above (tests replace it).
var readPathsDenied = []string{"/dev", "/run", "/tmp", "/proc", "/sys", "/var/run", "/var/tmp", "/home", "/root"}

// checkReadPaths checks llm[].sandboxReadPaths before a start: each must exist, be its own real path (no
// symlink on the way), not be or hold /dev, /run, /tmp, /proc or /sys, not be in or above a protected directory
// (home and node directories), and pass the pin permission check (owned by you or root, not writable by others,
// nor by a group other than the owner's private group).
func checkReadPaths(paths, protected []string) error {
	for _, p := range paths {
		real, err := filepath.EvalSymlinks(p)
		switch {
		case err != nil:
			return refused("sandboxReadPaths %s: %v", p, err)
		case real != p:
			return refused("sandboxReadPaths %s: resolves to %s; give the real path", p, real)
		}
		for _, bad := range readPathsDenied {
			if within(p, bad) || within(bad, p) {
				return refused("sandboxReadPaths %s: %s cannot be shown to llama-server", p, bad)
			}
		}
		for _, h := range protected {
			if h != "" && (within(p, h) || within(h, p)) {
				return refused("sandboxReadPaths %s: in or above %s (your home or the node's files)", p, h)
			}
		}
		if _, err := checkPerms("sandboxReadPaths", "", p, "a path shown to llama-server may be writable by you or root only"); err != nil {
			return err
		}
		if sandboxGOOS == "linux" {
			m, err := mountPointsBelow(p)
			if err != nil { // fail closed: what is mounted inside is unknown
				return refused("sandboxReadPaths %s: the mount table cannot be read: %v", p, err)
			}
			if len(m) > 0 { // another file system mounted inside: not what the path seemed to hold
				return refused("sandboxReadPaths %s: has a mount point inside (%s); give the paths below it", p, strings.Join(m, " "))
			}
		}
		for d := p; ; d = filepath.Dir(d) { // a bind mount of a protected directory elsewhere is the same directory
			if fi, err := os.Stat(d); err == nil {
				for _, h := range protected {
					if hi, err := os.Stat(h); err == nil && os.SameFile(fi, hi) {
						return refused("sandboxReadPaths %s: %s is %s (your home or the node's files)", p, d, h)
					}
				}
			}
			if d == "/" {
				break
			}
		}
	}
	return nil
}

// protectedDirs are the directories no part of llama-server's root may be in or above: the home directory (as
// named and real) and the node's own directories.
func protectedDirs(nodeDirs []string) []string {
	var out []string
	add := func(d string) {
		if d == "" || d == "/" {
			return
		}
		out = append(out, filepath.Clean(d))
		if r, err := filepath.EvalSymlinks(d); err == nil && r != d {
			out = append(out, r)
		}
	}
	if h, err := os.UserHomeDir(); err == nil {
		add(h)
	}
	for _, d := range nodeDirs {
		add(d)
	}
	return out
}

// loaderBinds are what files need bound: nothing inside /usr or /lib* (the fixed root has it), elsewhere each
// file, or its directory when it holds nothing but llama.cpp's files and is not in or above protected.
func loaderBinds(files, protected []string) []string {
	near := func(d string) bool {
		return slices.ContainsFunc(protected, func(h string) bool { return h != "" && (within(d, h) || within(h, d)) })
	}
	var out []string
	for _, f := range files {
		if slices.ContainsFunc(systemRoots, func(r string) bool { return within(f, r) }) && !within(f, "/usr/local") {
			continue // the fixed root has it (/usr/local is hidden: its files come one by one)
		}
		if d := filepath.Dir(f); dedicatedDir(d) && !near(d) {
			out = append(out, d)
		} else {
			out = append(out, f)
		}
	}
	return out
}

// wholeLoaderDirs are the root's directories bound whole as llama.cpp-only (loaderBinds), not fixed, /etc or
// sandboxReadPaths entries: they are rechecked like the scanned directories.
func wholeLoaderDirs(p sandboxPlan, extra []string) []string {
	var out []string
	for _, r := range p.Root {
		if slices.Contains(rootFixed, r) || slices.Contains(rootEtc, r) || slices.Contains(extra, r) {
			continue
		}
		if fi, err := os.Stat(r); err == nil && fi.IsDir() {
			out = append(out, r)
		}
	}
	return out
}

// boundPaths are all the paths a plan binds into llama-server's root.
func boundPaths(p sandboxPlan) []string {
	// not p.Dir or p.Bin: the directory is only a mount point's parent, the binary is in ReadFiles
	out := append(append(append(append(slices.Clone(p.Root), p.ReadFiles...), p.ReadDirs...), p.Write...), p.Devices...)
	for _, l := range p.madeLinks() {
		out = append(out, l[0])
	}
	return out
}

// usrLocalExtra are the entries below root/usr/local that are neither a bound path (in root) nor a directory on
// the way to one: the empty /usr/local holds only what is bound there (loader files, a llama-server installed in
// /usr/local/bin, its plugins, the node's start helper). An error is a walk that could not read part of it.
func usrLocalExtra(root string, bound []string) ([]string, error) {
	ok := map[string]bool{"/usr/local": true}
	for _, b := range bound {
		if !within(b, "/usr/local") {
			continue
		}
		for d := b; d != "/usr" && d != "/" && d != "."; d = filepath.Dir(d) {
			ok[d] = true
		}
	}
	var extra []string
	var werr error
	base := root + "/usr/local"
	_ = filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			if !(path == base && errors.Is(err, os.ErrNotExist)) {
				werr = err
			}
			return nil
		}
		rel := "/usr/local" + strings.TrimPrefix(path, base)
		if !ok[rel] {
			extra = append(extra, rel)
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if slices.Contains(bound, rel) && e.IsDir() {
			return filepath.SkipDir // a bound directory: its own contents
		}
		if len(extra) >= 8 {
			return filepath.SkipAll
		}
		return nil
	})
	return extra, werr
}

// mountPointsBelow are the mount points of the node's mount namespace inside dir (dir itself excluded); an error
// when the mount table cannot be read (the caller refuses then).
func mountPointsBelow(dir string) ([]string, error) {
	b, err := os.ReadFile(mountInfo)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 4 {
			if m := unescapeMount(f[4]); m != dir && within(m, dir) {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// mountInfo is the node's mount table; tests replace it.
var mountInfo = "/proc/self/mountinfo"

// unescapeMount decodes mountinfo's octal escapes (\040 for a space, \011, \012, \134).
func unescapeMount(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// checkNodeDirsOutside refuses a plan whose root would show one of the node's directories: one inside /usr (as
// named or real) or inside a root path.
func checkNodeDirsOutside(nodeDirs, root []string) error {
	for _, d := range nodeDirs {
		if d == "" {
			continue
		}
		names := []string{filepath.Clean(d)}
		if r, err := filepath.EvalSymlinks(d); err == nil {
			names = append(names, r)
		}
		for _, n := range names {
			if within(n, "/usr") && !within(n, "/usr/local") {
				return refused("the node's directory %s is inside /usr, which llama-server's sandbox shows; move it (AIGW_NODE_HOME)", d)
			}
			for _, r := range root {
				if within(n, r) && !(r == "/usr" && within(n, "/usr/local")) {
					return refused("the node's directory %s is inside %s, which llama-server's sandbox shows; move it or change sandboxReadPaths", d, r)
				}
			}
		}
	}
	return nil
}
