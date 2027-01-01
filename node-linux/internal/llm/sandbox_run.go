// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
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

// sandbox is pickSandbox, asked once more before "auto" runs llama-server without a sandbox or "require" refuses it for
// good: a check can also fail because its program was ended (a stop of the node reaches it too) or the computer was too
// busy.
func (s *Server) sandbox(ctx context.Context, p sandboxPlan, env []string, base string) (*sandboxed, error) {
	sb, err := s.pickSandbox(ctx, p, env, base)
	if s.sandboxMode() != SandboxOff && (err != nil || sb.status.Kind == KindNone) {
		if sb != nil {
			sb.clean()
		}
		sb, err = s.pickSandbox(ctx, p, env, base)
	}
	return sb, err
}

// pickSandbox picks how to run p under the model's sandbox mode. Linux: a transient systemd user service when a
// user manager of systemd 257 or later answers and the properties work (checked by starting `true` with them);
// else bubblewrap when it works, in a systemd scope of its own when a user manager runs; else none (also in a
// scope, for the memory cap). macOS: sandbox-exec with the profile, checked by running `true` under it. The
// environment file of the systemd service and the macOS profile are written to base (the state directory,
// never visible to llama-server). With "require" and no sandbox, or on Linux a TCP llama-server (it keeps the
// host network), it returns a *RefusedError; with "auto" it returns KindNone and says why in Missing.
func (s *Server) pickSandbox(ctx context.Context, p sandboxPlan, env []string, base string) (*sandboxed, error) {
	mode := s.sandboxMode()
	none := &sandboxed{status: SandboxStatus{Mode: mode, Kind: KindNone, Socket: p.Socket != ""}, argv: engineArgv(p, dieWithParent),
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
	run, ctl, envTool := sandboxTools("systemd-run"), sandboxTools("systemctl"), sandboxTools("env")
	if envTool == "" {
		return sb
	}
	name, clean := unitName(s.ID), sb.clean
	stopUnits(ctl, name)                                // one left from a node that did not stop it
	sb.clean = func() { stopUnits(ctl, name); clean() } // with what llama-server left in it
	sb.argv, sb.scoped = append([]string{run}, scopeArgv(p, name+".scope", envTool, sb.argv)...), true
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

// unitName is the name of model id's transient units, less .service or .scope (ids are unit-name safe).
func unitName(id string) string { return "kinherd-llm-" + id }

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
	name := unitName(s.ID)
	stopUnits(um.ctl, name) // one left from a node that did not stop it
	tr := sandboxTools("true")
	if tr == "" {
		os.Remove(envFile)
		return nil, errors.New("no /usr/bin/true for the start check")
	}
	probe := p
	probe.Bin, probe.Args, probe.Helper = tr, nil, ""
	probeName := unitName("probe-" + s.ID)
	err := probeRun(ctx, append(childEnv(os.Environ()), userBusEnv()...), append([]string{um.run}, systemdRunArgv(probe, um.run, probeName, envFile, unset, props)...)...)
	stopUnits(um.ctl, probeName)
	if err != nil {
		os.Remove(envFile)
		return nil, fmt.Errorf("the sandboxed service does not start: %v", err)
	}
	return &sandboxed{status: SandboxStatus{Kind: KindSystemd, Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{um.run}, systemdRunArgv(p, um.run, name, envFile, unset, props)...), unit: name + ".service", bin: p.Bin, plan: p, scoped: true,
		clean: func() { stopUnits(um.ctl, name); os.Remove(envFile) }}, nil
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

// stopUnits stops the service and the scope called name, those that there are, and waits until they are gone.
func stopUnits(ctl, name string) {
	if ctl == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, verb := range []string{"stop", "reset-failed"} {
		cmd := exec.CommandContext(ctx, ctl, "--user", verb, name+".service", name+".scope")
		cmd.Env = append(childEnv(os.Environ()), userBusEnv()...)
		_ = cmd.Run()
	}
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
