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

// sandboxTools are where the sandbox programs are; tests replace them ("" = not installed).
var sandboxTools = func(name string) string {
	if name == "sandbox-exec" {
		if _, err := os.Stat("/usr/bin/sandbox-exec"); err == nil {
			return "/usr/bin/sandbox-exec"
		}
		return ""
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return p
}

// sandbox picks how to run p under the model's sandbox mode: on Linux a transient systemd user service when a
// user manager answers and the properties work (checked by starting `true` with them), else bubblewrap when it
// works, else none; on macOS sandbox-exec. envFile is where the systemd service's environment is written (in
// the node's state directory, not visible to llama-server). With "require" and no sandbox it returns a
// *RefusedError; with "auto" it returns KindNone and says why in Missing.
func (s *Server) sandbox(ctx context.Context, p sandboxPlan, env []string, envFile string) (*sandboxed, error) {
	mode := s.sandboxMode()
	none := &sandboxed{status: SandboxStatus{Mode: mode, Kind: KindNone, Socket: p.Socket != ""}, argv: append([]string{p.Bin}, p.Args...),
		bin: p.Bin, clean: func() {}}
	if mode == SandboxOff {
		none.status.Missing = []string{"sandbox off (config.json)"}
		return none, nil
	}
	var why []string
	switch sandboxGOOS {
	case "linux":
		sb, err := s.systemdSandbox(ctx, p, env, envFile)
		if err == nil {
			return sb, nil
		}
		why = append(why, "systemd: "+err.Error())
		sb, err = bwrapSandbox(ctx, p)
		if err == nil {
			sb.status.Mode = mode
			return sb, nil
		}
		why = append(why, "bwrap: "+err.Error())
	case "darwin":
		sb, err := sandboxExec(ctx, p)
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
	return none, nil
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

func (s *Server) systemdSandbox(ctx context.Context, p sandboxPlan, env []string, envFile string) (*sandboxed, error) {
	run, ctl := sandboxTools("systemd-run"), sandboxTools("systemctl")
	if run == "" || ctl == "" {
		return nil, errors.New("systemd-run not installed")
	}
	if bad := systemdUnsafe(append(append(append([]string{p.Bin, p.Dir, envFile}, p.ReadDirs...), p.ReadFiles...), p.Write...)...); bad != "" {
		return nil, fmt.Errorf("path %q would need quoting in a unit setting", bad)
	}
	for _, a := range p.Args {
		if strings.ContainsAny(a, "%$") {
			return nil, fmt.Errorf("argument %q has '%%' or '$', which systemd would expand", a)
		}
	}
	menv, err := exec.CommandContext(ctx, ctl, "--user", "show-environment").Output() // the user bus from the node's environment
	if err != nil {
		return nil, fmt.Errorf("no systemd user manager (%v)", err)
	}
	v, err := systemdVersion(ctx, run)
	if err != nil {
		return nil, err
	}
	if v < systemdMinVersion {
		return nil, fmt.Errorf("systemd %d is older than %d", v, systemdMinVersion)
	}
	limits, bind := nodeCgroupLimits()
	props, active, missing := systemdProps(p, v, limits)
	if bind != "" { // the node runs as its service: stopping it stops llama-server
		props = append(props, "BindsTo="+bind)
	}
	content, dropped := envFileContent(env)
	if err := WritePrivate(envFile, []byte(content)); err != nil {
		return nil, err
	}
	for _, k := range dropped {
		missing = append(missing, "environment variable "+k+" left out (cannot be written for systemd)")
	}
	unset := managerOnlyEnv(string(menv), env)
	unit := systemdUnit(s.ID)
	stopUnit(ctl, unit) // one left from a node that did not stop it
	probe := p
	if t, err := exec.LookPath("true"); err == nil {
		probe.Bin, probe.Args = t, nil
	}
	if err := probeRun(ctx, append(childEnv(os.Environ()), userBusEnv()...), append([]string{run}, systemdRunArgv(probe, "kinherd-llm-probe-"+s.ID+".service", envFile, unset, props)...)...); err != nil {
		os.Remove(envFile)
		return nil, fmt.Errorf("the sandboxed service does not start: %v", err)
	}
	active = append(active, "memory and CPU limits of its own unit")
	if v < 257 {
		missing = append(missing, "own process namespace (PrivatePIDs=): needs systemd 257")
	}
	return &sandboxed{status: SandboxStatus{Kind: KindSystemd, Mode: s.sandboxMode(), Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{run}, systemdRunArgv(p, unit, envFile, unset, props)...), unit: unit, bin: p.Bin,
		clean: func() { stopUnit(ctl, unit); os.Remove(envFile) }}, nil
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
		if ok && k != "" && !keep[k] && !strings.ContainsAny(k, " \t'\"\\") {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func stopUnit(ctl, unit string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, ctl, "--user", "stop", unit).Run()
	_ = exec.CommandContext(ctx, ctl, "--user", "reset-failed", unit).Run()
}

// nodeCgroupLimits are the memory limits of the node's own cgroup as unit properties (llama-server's unit is
// not inside the node's), and the node's service when it runs as a user service.
func nodeCgroupLimits() (props []string, service string) {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, ""
	}
	var path string
	for _, l := range strings.Split(string(b), "\n") {
		if p, ok := strings.CutPrefix(l, "0::"); ok {
			path = p
		}
	}
	if path == "" {
		return nil, ""
	}
	dir := filepath.Join("/sys/fs/cgroup", path)
	for _, x := range []struct{ file, prop string }{{"memory.high", "MemoryHigh"}, {"memory.max", "MemoryMax"}, {"memory.swap.max", "MemorySwapMax"}} {
		v, err := os.ReadFile(filepath.Join(dir, x.file))
		if s := strings.TrimSpace(string(v)); err == nil && s != "" && s != "max" {
			if _, err := strconv.ParseUint(s, 10, 64); err == nil {
				props = append(props, x.prop+"="+s)
			}
		}
	}
	if base := filepath.Base(path); strings.Contains(path, "/user@") && strings.HasSuffix(base, ".service") && systemdUnsafe(base) == "" {
		service = base
	}
	return props, service
}

// ---- bubblewrap ----

// homeDirs are the home directories a bwrap sandbox hides (it hides /run, with /run/user, too).
func homeDirs() []string { return []string{"/home", "/root"} }

// hiddenDirs are the other directories that usually hold users' files and that a Linux sandbox hides, those that
// exist: /mnt, /media, /srv, /run/media, and $HOME when it is not in /home or /root.
func hiddenDirs() []string {
	if sandboxGOOS != "linux" {
		return nil
	}
	var h []string
	for _, d := range []string{"/mnt", "/media", "/srv", "/run/media"} {
		if exists(d) {
			h = append(h, d)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" && !within(home, "/home") && !within(home, "/root") && exists(home) {
		h = append(h, filepath.Clean(home))
	}
	return h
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
	bw := sandboxTools("bwrap")
	if bw == "" {
		return nil, errors.New("not installed")
	}
	probe := p
	if t, err := exec.LookPath("true"); err == nil {
		probe.Bin, probe.Args = t, nil
	}
	if err := probeRun(ctx, nil, append([]string{bw}, bwrapArgv(probe, homeDirs(), exists)...)...); err != nil {
		return nil, fmt.Errorf("does not start: %v", err)
	}
	active, missing := bwrapStatus(p)
	return &sandboxed{status: SandboxStatus{Kind: KindBwrap, Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{bw}, bwrapArgv(p, homeDirs(), exists)...), bin: p.Bin, clean: func() {}}, nil
}

// ---- macOS ----

func sandboxExec(ctx context.Context, p sandboxPlan) (*sandboxed, error) {
	se := sandboxTools("sandbox-exec")
	if se == "" {
		return nil, errors.New("not installed")
	}
	if t, err := exec.LookPath("true"); err == nil {
		if err := probeRun(ctx, nil, se, "-p", "(version 1)(allow default)", t); err != nil {
			return nil, fmt.Errorf("does not work: %v", err)
		}
	}
	active, missing := sandboxExecStatus(p)
	return &sandboxed{status: SandboxStatus{Kind: KindSandboxExec, Socket: p.Socket != "", Active: active, Missing: missing},
		argv: append([]string{se, "-p", sbplProfile(p), p.Bin}, p.Args...), bin: p.Bin, clean: func() {}}, nil
}

// ---- the running process ----

// pid is llama-server's process id: the wrapper's for sandbox-exec (it execs llama-server) and no sandbox, the
// unit's main process for systemd, and for bwrap the descendant of the wrapper that runs the binary. 0 while it
// is not found yet.
func (sb *sandboxed) pid(cmd *exec.Cmd) int {
	switch sb.status.Kind {
	case KindSystemd:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, sandboxTools("systemctl"), "--user", "show", "-p", "MainPID", "--value", sb.unit).Output()
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
		return n
	case KindBwrap:
		return descendantRunning(cmd.Process.Pid, sb.bin)
	default:
		return cmd.Process.Pid
	}
}

// stop asks llama-server to stop (SIGTERM).
func (sb *sandboxed) stop(cmd *exec.Cmd, pid int) error {
	switch {
	case sb.status.Kind == KindSystemd:
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, sandboxTools("systemctl"), "--user", "kill", "--signal=SIGTERM", sb.unit).Run()
	case sb.status.Kind == KindBwrap && pid > 0:
		return syscall.Kill(pid, syscall.SIGTERM)
	default:
		return cmd.Process.Signal(syscall.SIGTERM)
	}
}

// descendantRunning is the process below root (at most four levels) whose executable is bin, or 0.
func descendantRunning(root int, bin string) int {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	parent := map[int]int{}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		i := bytes.LastIndexByte(b, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(string(b[i+1:]))
		if len(f) > 1 {
			parent[pid], _ = strconv.Atoi(f[1])
		}
	}
	want, err := os.Stat(bin)
	if err != nil {
		return 0
	}
	for pid := range parent {
		up, depth := parent[pid], 0
		for up != root && up > 1 && depth < 4 {
			up, depth = parent[up], depth+1
		}
		if up != root {
			continue
		}
		if fi, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid)); err == nil && os.SameFile(fi, want) {
			return pid
		}
	}
	return 0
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
