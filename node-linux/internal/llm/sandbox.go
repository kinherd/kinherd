// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Sandbox modes (llm[].sandbox in config.json; docs/LLM.md, "Sandbox").
const (
	SandboxAuto    = "auto"    // the best sandbox available; without one llama-server runs unsandboxed, with a warning
	SandboxRequire = "require" // refuse to start llama-server without a sandbox that was checked to work
	SandboxOff     = "off"     // never sandbox
)

// Sandbox kinds: what contains a running llama-server.
const (
	KindSystemd     = "systemd"      // a transient systemd user service with sandboxing properties (Linux, systemd 257+)
	KindBwrap       = "bwrap"        // bubblewrap (Linux), in a systemd scope of its own when a user manager runs
	KindSandboxExec = "sandbox-exec" // a generated Seatbelt profile (macOS)
	KindNone        = "none"         // not sandboxed
)

// SandboxStatus says how the running llama-server is contained (status.json, `kinherd-node status`).
type SandboxStatus struct {
	Mode string `json:"mode"`
	Kind string `json:"kind"`
	// Socket is true when llama-server listens on a unix socket in its own directory instead of a TCP port.
	Socket bool `json:"socket,omitempty"`
	// Active are the protections in place: "(checked)" ones were confirmed on the running process, "(set)" ones
	// are configured but cannot be confirmed from outside. Missing are those that are not in place, with the reason.
	Active  []string `json:"active,omitempty"`
	Missing []string `json:"missing,omitempty"`
	// Checked is true once the running process was checked (Linux: its namespaces, flags and mounts); Failed are
	// the gaps that check found that "require" refuses (and that make the model serve only its owner).
	Checked bool     `json:"checked,omitempty"`
	Failed  []string `json:"failed,omitempty"`
}

func (c Config) sandboxMode() string {
	if c.Sandbox == "" {
		return SandboxAuto
	}
	return c.Sandbox
}

// engineMemoryMB is the memory cap of llama-server's own unit or scope: memoryMaxMB, else min(6144, the
// machine's memory - the node's cap - 1024 MB for everything else), at least 512; with memoryMB (what the model
// needs, weights and KV cache) at least memoryMB and the prompt cache + their headroom (memoryHeadroomMB), so a
// large model is not capped below its size (the cap also charges its mapped page cache), but never above the
// machine's memory.
func (c Config) engineMemoryMB(nodeMB int) int {
	if c.MemoryMaxMB > 0 {
		return c.MemoryMaxMB
	}
	return c.defaultCapMB(memTotalMB(), nodeMB)
}

// defaultCapMB is the default cap for a machine with totalMB of memory (0: unknown): never above totalMB.
func (c Config) defaultCapMB(totalMB, nodeMB int) int {
	d := defaultEngineMB(totalMB, nodeMB)
	if c.MemoryMB > 0 {
		need := c.MemoryMB + promptCacheMB
		d = max(d, need+memoryHeadroomMB(need))
		if totalMB > 0 {
			d = min(d, totalMB)
		}
	}
	return d
}

// promptCacheMB bounds llama-server's cache of earlier conversations in memory (its own default is 8192 MB): enough
// for one long conversation. The node sets it in llama-server's environment: a build that does not know it ignores
// it, and --cache-ram in args wins. It is not part of memoryMB.
const promptCacheMB = 1024

// memoryHeadroomMB is what the default cap adds to needMB: a quarter of it, at least 1024 MB, so MemoryHigh (5/6
// of the cap) stays above it and the model's pages are not reclaimed while it runs.
func memoryHeadroomMB(needMB int) int { return max(1024, needMB/4) }

func defaultEngineMB(totalMB, nodeMB int) int {
	if totalMB <= 0 {
		return 6144
	}
	return max(512, min(6144, totalMB-max(nodeMB, 512)-1024))
}

// memTotalMB is MemTotal from /proc/meminfo (0 when unknown).
func memTotalMB() int {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "MemTotal:"); ok {
			var kb int
			fmt.Sscanf(strings.TrimSpace(v), "%d", &kb)
			return kb / 1024
		}
	}
	return 0
}

// sandboxPlan is what one sandboxed start needs: the command, and the paths llama-server may see.
type sandboxPlan struct {
	Bin  string   // the real llama-server file
	Args []string // its arguments
	Dir  string   // working directory (the binary's real directory)
	// ReadFiles and ReadDirs are visible read-only: the pinned files and the library and plugin directories that
	// hold only llama.cpp's files. ListDirs are directories whose names (not contents) llama-server may list
	// (macOS: a non-dedicated binary directory, where ggml looks for plugins). Write are llama-server's own empty
	// directories (config, data, the socket's directory).
	ReadFiles []string
	ReadDirs  []string
	ListDirs  []string
	// ReadLinks are the symlinks next to a pinned file in ReadFiles that resolve to it, as {link, target}: the
	// versioned names a shared llama.cpp build loads its libraries by (libllama.1.dylib -> libllama.1.1.0.dylib).
	// llama-server sees each as a link to the pinned file it named when checked, never to another file.
	ReadLinks [][2]string
	Write     []string
	Socket    string // the unix socket llama-server listens on; "" for TCP on 127.0.0.1:Port
	Port      int
	CPUOnly   bool // gpuLayers 0: no GPU driver in the process
	// Root and RootLinks are the read-only allow-list of system paths (Linux, rootPaths): directories and files,
	// and the fixed root's symlinks with their targets.
	Root      []string
	RootLinks [][2]string
	Devices   []string // GPU device nodes to keep (Linux), those that exist
	// Helper is the node's start helper (`kinherd-node llm-exec`, Linux): llama-server runs through it, so it gets
	// the OOM score, the parent-death signal and the Landlock exec allow-list. "" runs llama-server directly.
	Helper string
	// Seccomp: bwrap gets the node's system call filter on file descriptor 3; NoUserns: bwrap 0.8+ forbids new
	// user namespaces inside (--disable-userns).
	Seccomp, NoUserns bool
	MemoryMB          int // the engine's memory cap
}

// Lines the start helper writes to stderr before it executes llama-server (ExecMain): Landlock applied, with
// its ABI version, or not, with the reason.
const (
	LandlockYes = "kinherd-llm-exec: landlock abi "
	LandlockNo  = "kinherd-llm-exec: no landlock: "
)

// dieWithParent asks the start helper to have the kernel kill llama-server when its parent dies: the node or bwrap.
// Not for a systemd service, where the process that starts it ends at once.
const dieWithParent = "--die-with-parent"

// engineArgv is llama-server's command line, through the start helper (with these options) when there is one.
func engineArgv(p sandboxPlan, helper ...string) []string {
	var a []string
	if p.Helper != "" {
		a = append(append([]string{p.Helper, "llm-exec"}, helper...), "--")
	}
	return append(append(a, p.Bin), p.Args...)
}

// dedicatedDir reports whether dir holds nothing but llama.cpp's files (its programs, libraries, plugins,
// licences, and a kernels/ directory of the same): such a directory can be shown whole. Only regular files count,
// and symlinks to regular files in the same directory; anything else (a subdirectory named llama-…, a symlink
// to $HOME, a device, a socket) makes it not dedicated. A directory with other entries (a home directory,
// ~/.local/bin, /usr/bin) is shown only through its pinned files.
func dedicatedDir(dir string) bool { return dedicated(dir, 0) }

func dedicated(dir string, depth int) bool {
	ents, err := os.ReadDir(dir)
	if err != nil || len(ents) == 0 {
		return false
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() {
			if n != "kernels" || depth > 0 || !dedicated(filepath.Join(dir, n), depth+1) {
				return false
			}
			continue
		}
		if !regularIn(filepath.Join(dir, n), real) {
			return false
		}
		switch {
		case depth > 0 && strings.HasSuffix(n, ".metal"):
		case depth > 0:
			return false
		case strings.HasPrefix(n, "llama-") || strings.HasPrefix(n, "llama_") || n == "rpc-server" || strings.HasPrefix(n, "test-"):
		case isLlamaLib(n), strings.HasSuffix(n, ".metallib"), strings.HasSuffix(n, ".metal"):
		case strings.HasPrefix(strings.ToUpper(n), "LICENSE"):
		default:
			return false
		}
	}
	return true
}

// wholeDirOK is the dedicated test of readSet: a directory that holds only llama.cpp's files and is not in or
// above protected (the home directory, the node's directories) nor in a home directory (homeDirs, /Users). A
// llama.cpp built from source in a home directory (a fork such as PrismML's) is so shown only through its pinned
// files, never as its whole build directory.
func wholeDirOK(protected []string) func(string) bool {
	homes := append(append(slices.Clone(protected), homeDirs()...), "/Users")
	return func(d string) bool {
		if slices.ContainsFunc(homes, func(h string) bool { return h != "" && (within(d, h) || within(h, d)) }) {
			return false
		}
		return dedicatedDir(d)
	}
}

// regularIn reports whether p is a regular file, or a symlink that resolves to a regular file directly in dir.
func regularIn(p, dir string) bool {
	fi, err := os.Lstat(p)
	if err != nil {
		return false
	}
	if fi.Mode().IsRegular() {
		return true
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	t, err := filepath.EvalSymlinks(p)
	if err != nil || filepath.Dir(t) != dir {
		return false
	}
	ti, err := os.Lstat(t)
	return err == nil && ti.Mode().IsRegular()
}

// readSet splits a watch list into what llama-server may read: every pinned file, and the scanned directories
// that exist and hold only llama.cpp's files (dedicated reports that) plus the binary's directory when it does.
// Other scanned directories show only their pinned files; list gets them (and a non-dedicated binary directory)
// so ggml can find its plugins there. Files inside a listed directory are left out.
func readSet(ws []Watch, bin string, dedicated func(string) bool) (files, dirs, list []string) {
	cand := []string{filepath.Dir(bin)}
	for _, w := range ws {
		switch {
		case w.Path == "":
		case w.dir && !w.absent:
			cand = append(cand, w.Path)
		case !w.dir:
			files = append(files, w.Path)
		}
	}
	slices.Sort(cand)
	cand = slices.Compact(cand)
	for _, d := range cand {
		if dedicated(d) {
			dirs = append(dirs, d)
		} else {
			list = append(list, d)
		}
	}
	var top []string // without directories inside another listed one
	for _, d := range dirs {
		if !slices.ContainsFunc(top, func(p string) bool { return within(d, p) }) {
			top = append(top, d)
		}
	}
	list = slices.DeleteFunc(list, func(l string) bool { return slices.ContainsFunc(top, func(d string) bool { return within(l, d) }) })
	slices.Sort(files)
	files = slices.Compact(files)
	files = slices.DeleteFunc(files, func(f string) bool {
		return slices.ContainsFunc(top, func(d string) bool { return within(f, d) })
	})
	return files, top, list
}

// pinnedLinks are the symlinks in the scanned directories of ws (by their checked listing) that sit next to one of
// files and resolve to it, as {link, target}; links to anything else, or to a file in another directory, are left
// out. Changed reports a link that is added, removed or retargeted after the check, as for every listed entry.
func pinnedLinks(ws []Watch, files []string) [][2]string {
	pinned := map[string]bool{}
	for _, f := range files {
		pinned[f] = true
	}
	var out [][2]string
	seen := map[string]bool{}
	for _, w := range ws {
		if !w.dir || w.absent {
			continue
		}
		dir, err := filepath.EvalSymlinks(w.Path) // the path the loader looks in (the binary's real directory, …)
		if err != nil {
			continue
		}
		for _, n := range slices.Sorted(maps.Keys(w.entries)) {
			l := filepath.Join(dir, n)
			fi, err := os.Lstat(l)
			if err != nil || fi.Mode()&os.ModeSymlink == 0 || seen[l] {
				continue
			}
			t, ok := linkInDir(l, dir)
			if !ok || !pinned[t] {
				continue
			}
			seen[l] = true
			out = append(out, [2]string{l, t})
		}
	}
	slices.SortFunc(out, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
	return out
}

// madeLinks are the ReadLinks the Linux sandboxes create: not those inside a system path of Root, which is bound
// with its own links already (a distribution's /usr/lib), except under /usr/local when that is an empty tmpfs.
func (p sandboxPlan) madeLinks() [][2]string {
	var out [][2]string
	for _, l := range p.ReadLinks {
		if !slices.ContainsFunc(p.Root, func(r string) bool {
			return within(l[0], r) && !(r == "/usr" && within(l[0], "/usr/local") && localDir())
		}) {
			out = append(out, l)
		}
	}
	return out
}

// linkInDir follows the symlink l one hop at a time and returns the regular file it ends at, when every hop stays
// in dir: each target is a plain name there (or dir/name), never a path through another directory or "..". A
// dangling link, a loop, or more than 8 hops is not followed.
func linkInDir(l, dir string) (string, bool) {
	p := l
	for hop := 0; hop < 8; hop++ {
		fi, err := os.Lstat(p)
		switch {
		case err != nil:
			return "", false
		case fi.Mode().IsRegular():
			return p, hop > 0
		case fi.Mode()&os.ModeSymlink == 0:
			return "", false
		}
		to, err := os.Readlink(p)
		if err != nil {
			return "", false
		}
		switch { // raw, not cleaned: the kernel resolves "sub/../x" through sub, which may be a link elsewhere
		case !filepath.IsAbs(to) && !strings.Contains(to, "/") && to != "." && to != "..":
			to = dir + "/" + to
		case filepath.IsAbs(to) && filepath.Clean(to) == to && filepath.Dir(to) == dir:
		default:
			return "", false
		}
		p = to
	}
	return "", false
}

// within reports whether path p is dir or below it.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// ---- systemd ----

// systemdProp is one sandboxing property of the transient unit and the systemd version that has it.
type systemdProp struct {
	set   string // Name=value
	since int
	label string // what it protects, for the status
}

// systemdMinVersion is the oldest systemd the node runs llama-server as a unit with: 257 has PrivatePIDs=, without
// which the engine sees the node's processes and could reach the host through /proc/<pid>/root.
const systemdMinVersion = 257

// systemdProps are the properties of llama-server's transient user service: the sandboxing (what applies in a
// user manager without privileges), the paths it may see, the engine's memory cap and the node's priority.
// active and missing describe the protections for the status; they are corrected by what the check of the
// running process finds (verifyLinux).
func systemdProps(p sandboxPlan, v int) (props, active, missing []string) {
	ro := append(append(slices.Clone(p.Root), p.ReadDirs...), p.ReadFiles...)
	for _, l := range p.RootLinks { // bound like their targets (a bind follows the symlink)
		ro = append(ro, l[0])
	}
	for _, l := range p.madeLinks() { // the checked target, bound at the link's path (not whatever the link names now)
		ro = append(ro, l[1]+":"+l[0])
	}
	list := []systemdProp{
		// a user manager sets up the namespaces below in a user namespace that maps only the user
		{"PrivateUsers=yes", 0, ""},
		// an empty, read-only root: only the allow-list (BindReadOnlyPaths=) and the API file systems are in it
		{"TemporaryFileSystem=/:ro", 0, "root: an allow-list of system paths and its own files only (set)"},
		{"MountAPIVFS=yes", 0, ""},
		// systemd binds the journal's sockets into a replaced root unless told not to; llama-server logs to its pipe
		{"BindLogSockets=no", 257, ""},
		{"TemporaryFileSystem=/tmp:ro", 0, "empty read-only /tmp (set)"},
		{"NoNewPrivileges=yes", 0, ""},
		{"RestrictSUIDSGID=yes", 0, ""},
		{"LockPersonality=yes", 0, ""},
		{"RestrictRealtime=yes", 0, ""},
		{"RestrictNamespaces=yes", 0, "no new namespaces (set)"},
		{"SystemCallFilter=@system-service", 0, ""},
		{"SystemCallArchitectures=native", 0, ""},
		{"SystemCallErrorNumber=EPERM", 0, ""},
		{"ProtectKernelTunables=yes", 0, "kernel tunables, modules, logs, cgroups and clock protected (set)"},
		{"ProtectKernelModules=yes", 0, ""},
		{"ProtectControlGroups=yes", 0, ""},
		{"ProtectHostname=yes", 0, ""},
		{"KeyringMode=private", 0, ""},
		{"UMask=0077", 0, ""},
		{"ProtectKernelLogs=yes", 0, ""},
		{"ProtectClock=yes", 0, ""},
		{"ProtectProc=invisible", 0, ""},
		{"PrivateIPC=yes", 0, ""},
		{"PrivatePIDs=yes", 0, ""},
		// not /dev/shm: NoExecPaths= there would bind the host's over the private one below
		{"NoExecPaths=" + joinPaths(p.Write), 0, "its writable directories cannot run programs (set)"},
		{"PrivateDevices=yes", 0, ""},
	}
	// PrivateDevices= binds the host's /dev/pts, so it is replaced by an empty one (llama-server needs no terminal)
	// and MountAPIVFS= mounts a writable /run: an empty read-only one instead
	// /usr/local holds what no package manages (and sockets of such software): empty; the loader's files there are
	// bound one by one
	tmp := "TemporaryFileSystem=/dev/pts:ro /run:ro"
	if localDir() {
		tmp += " /usr/local:ro"
	}
	list = append(list, systemdProp{tmp, 0, ""},
		// on top of @system-service: other processes' memory, keyrings, io_uring and the like are refused; Landlock
		// stays allowed for the start helper
		systemdProp{"SystemCallFilter=landlock_create_ruleset landlock_add_rule landlock_restrict_self", 0, ""},
		systemdProp{"SystemCallFilter=~" + strings.Join(systemdDenied(p.CPUOnly), " "), 0, "no io_uring, keyrings or other processes' memory (set)"})
	if len(p.Devices) > 0 {
		var allow []string
		for _, d := range p.Devices {
			allow = append(allow, "DeviceAllow="+d+" rw")
		}
		list = append(list, systemdProp{"BindPaths=" + joinPaths(p.Devices), 0, ""})
		for _, a := range allow {
			list = append(list, systemdProp{a, 0, ""})
		}
	}
	shm := []string{"/dev/shm:noexec"}
	if exists("/dev/mqueue") {
		shm = append(shm, "/dev/mqueue:noexec")
	}
	list = append(list, systemdProp{"TemporaryFileSystem=" + strings.Join(shm, " "), 0, "private /dev/shm (set)"})
	if p.Socket != "" {
		list = append(list, systemdProp{"PrivateNetwork=yes", 0, ""}, systemdProp{"RestrictAddressFamilies=AF_UNIX", 0, "only unix sockets (set)"})
	} else {
		list = append(list, systemdProp{"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6", 0, ""})
		missing = append(missing, "network: this llama-server has no unix socket support, so it listens on TCP and keeps the "+
			"host network (IPAddressDeny= needs cgroup BPF, which a systemd user manager cannot attach)")
	}
	if p.CPUOnly {
		list = append(list, systemdProp{"MemoryDenyWriteExecute=yes", 0, "no writable and executable memory (set)"})
	} else {
		missing = append(missing, "MemoryDenyWriteExecute: only for CPU-only models (gpuLayers 0); GPU drivers may generate code")
	}
	for _, x := range list {
		if v < x.since {
			continue
		}
		props = append(props, x.set)
		if x.label != "" {
			active = append(active, x.label)
		}
	}
	if len(ro) > 0 {
		props = append(props, "BindReadOnlyPaths="+joinPaths(ro))
	}
	if len(p.Write) > 0 {
		props = append(props, "BindPaths="+joinPaths(p.Write))
	}
	props = append(props, scopeProps(p)...)
	active = append(active, fmt.Sprintf("memory cap %d MB of its own unit (set)", p.MemoryMB))
	missing = append(missing, "CapabilityBoundingSet: a user manager cannot change it")
	if len(p.Devices) > 0 {
		missing = append(missing, "devices: the GPU devices ("+strings.Join(p.Devices, " ")+") stay reachable")
	}
	return props, active, missing
}

// systemdDenied are the calls the unit refuses on top of @system-service (memfd_create for a CPU-only model).
func systemdDenied(cpuOnly bool) []string {
	d := []string{"io_uring_setup", "io_uring_enter", "io_uring_register", "process_vm_readv", "process_vm_writev",
		"process_madvise", "keyctl", "add_key", "request_key", "kcmp", "pidfd_getfd"}
	if cpuOnly {
		d = append(d, "memfd_create")
	}
	return d
}

// scopeProps are the resource properties of the engine's own unit or scope: its memory cap and the node's
// priority. Nothing binds it to the node's unit: systemd would stop it before the node, in the middle of an answer.
func scopeProps(p sandboxPlan) []string {
	mb := max(p.MemoryMB, 64)
	return []string{fmt.Sprintf("MemoryHigh=%dM", mb*5/6), fmt.Sprintf("MemoryMax=%dM", mb), "MemorySwapMax=0",
		"TasksMax=512", "CPUWeight=1", "IOWeight=1"}
}

// execProps are the priority properties of a service (a scope inherits them from the node).
var execProps = []string{"Nice=19", "CPUSchedulingPolicy=idle", "IOSchedulingClass=idle", "OOMScoreAdjust=1000"}

// plainPath matches what may be written unquoted in a unit setting.
var plainPath = regexp.MustCompile(`^/[A-Za-z0-9/._@,=+-]*$`)

// systemdUnsafe is the first path that cannot be written plainly in a unit setting (anything outside
// [A-Za-z0-9/._@,=+-], or not absolute), or "".
func systemdUnsafe(ps ...string) string {
	for _, p := range ps {
		if !plainPath.MatchString(p) || strings.Contains(p, "/-") {
			return p
		}
	}
	return ""
}

func joinPaths(ps []string) string { return strings.Join(ps, " ") }

// systemdRunArgv is the systemd-run command line that runs p in the transient user service name.service, with the
// environment from envFile and the manager's other variables (unset) removed. The systemd-run that waits for the
// service (run) sits in a scope of its own, name.scope, which a stop of the node's unit does not reach. The service
// is bound to that scope: when the node dies, the waiting systemd-run dies with it (engineAttr), and systemd ends
// the service within 10 s, before it starts the node again (RestartSec=15).
func systemdRunArgv(p sandboxPlan, run, name, envFile string, unset, props []string) []string {
	a := []string{"--user", "--scope", "--quiet", "--collect", "--unit=" + name + ".scope", "--",
		run, "--user", "--quiet", "--collect", "--pipe", "--wait", "--unit=" + name + ".service",
		"--property=BindsTo=" + name + ".scope", "--property=After=" + name + ".scope", "--property=TimeoutStopSec=10",
		"--working-directory=" + p.Dir, "--property=EnvironmentFile=" + envFile}
	if len(unset) > 0 {
		a = append(a, "--property=UnsetEnvironment="+strings.Join(unset, " "))
	}
	for _, x := range append(slices.Clone(props), execProps...) {
		a = append(a, "--property="+x)
	}
	return append(append(a, "--"), engineArgv(p)...)
}

// scopeArgv is the systemd-run command line that runs argv in a transient scope (memory cap, weights) of the
// user manager; envTool removes the variables systemd-run needs (the user bus) before argv runs.
func scopeArgv(p sandboxPlan, unit, envTool string, argv []string) []string {
	a := []string{"--user", "--scope", "--quiet", "--collect", "--unit=" + unit}
	for _, x := range scopeProps(p) {
		a = append(a, "--property="+x)
	}
	a = append(a, "--", envTool, "-u", "XDG_RUNTIME_DIR", "-u", "DBUS_SESSION_BUS_ADDRESS")
	return append(a, argv...)
}

var envKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// envFileContent renders env for EnvironmentFile=: one KEY='value' per line. A variable whose name is not a
// plain identifier, or whose value has a quote, backslash or newline, cannot be written this way and is left out
// (returned in dropped).
func envFileContent(env []string) (content string, dropped []string) {
	var b strings.Builder
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		if strings.ContainsAny(v, "'\\\n\r") || !envKey.MatchString(k) {
			dropped = append(dropped, k)
			continue
		}
		fmt.Fprintf(&b, "%s='%s'\n", k, v)
	}
	return b.String(), dropped
}

// ---- bubblewrap ----

// bwrapArgv is the bwrap command line for p: new user, IPC, PID, UTS and cgroup namespaces (and network with a
// unix socket), llama-server as the namespace's first process, the file system read-only with the home
// directories, /tmp, /run and Hide behind empty read-only tmpfs mounts, a minimal /dev with the GPU devices,
// the pinned paths read-only and llama-server's own directories writable. exists reports whether a path exists
// (tmpfs mounts on missing directories are skipped).
func bwrapArgv(p sandboxPlan) []string {
	a := []string{"--die-with-parent", "--new-session", "--unshare-user", "--unshare-ipc", "--unshare-pid",
		"--unshare-uts", "--unshare-cgroup-try", "--as-pid-1"}
	if p.NoUserns {
		a = append(a, "--disable-userns", "--assert-userns-disabled")
	}
	if p.Seccomp {
		a = append(a, "--seccomp", "3")
	}
	if p.Socket != "" {
		a = append(a, "--unshare-net")
	}
	// bwrap's root is an empty tmpfs: only the allow-list is bound into it, and it is made read-only at the end
	for _, r := range p.Root {
		a = append(a, "--ro-bind", r, r)
		if r == "/usr" && localDir() { // /usr/local: empty (what no package manages); its loader files come one by one
			a = append(a, "--tmpfs", "/usr/local")
		}
	}
	for _, l := range p.RootLinks {
		a = append(a, "--symlink", l[1], l[0])
	}
	a = append(a, "--ro-bind", "/sys", "/sys", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")
	for _, d := range p.Devices {
		a = append(a, "--dev-bind-try", d, d)
	}
	for _, d := range p.ReadDirs {
		a = append(a, "--ro-bind", d, d)
	}
	for _, f := range p.ReadFiles {
		a = append(a, "--ro-bind", f, f)
	}
	for _, l := range p.madeLinks() { // a new link in the empty root, to the pinned file bound above
		a = append(a, "--symlink", l[1], l[0])
	}
	for _, w := range p.Write {
		a = append(a, "--bind", w, w)
	}
	if slices.Contains(p.Root, "/usr") && localDir() {
		a = append(a, "--remount-ro", "/usr/local")
	}
	a = append(a, "--remount-ro", "/tmp", "--remount-ro", "/", "--chdir", p.Dir, "--cap-drop", "ALL", "--")
	return append(a, engineArgv(p, dieWithParent)...)
}

// bwrapStatus describes bwrapArgv's protections before the check of the running process.
func bwrapStatus(p sandboxPlan, scope bool) (active, missing []string) {
	active = []string{"root: an allow-list of system paths and its own files only (set)", "private /tmp and /dev (set)", "no capabilities (set)"}
	if scope {
		active = append(active, fmt.Sprintf("memory cap %d MB of its own scope (set)", p.MemoryMB))
	} else {
		missing = append(missing, "memory cap: no user manager, so llama-server stays in the node's cgroup and under its limits")
	}
	if p.Socket == "" {
		missing = append(missing, "network: this llama-server has no unix socket support, so it listens on TCP and keeps the host network")
	}
	if p.Seccomp {
		active = append(active, "system call filter: the node's, via bwrap --seccomp (set)")
	} else {
		missing = append(missing, "system call filter: none on this architecture")
	}
	if p.NoUserns {
		active = append(active, "no new user namespaces (set)")
	} else {
		missing = append(missing, "new user namespaces: bwrap older than 0.8 cannot forbid them")
	}
	missing = append(missing, "its writable directories are not mounted noexec (bwrap cannot); only Landlock limits what it executes")
	if len(p.Devices) > 0 {
		missing = append(missing, "devices: the GPU devices ("+strings.Join(p.Devices, " ")+") stay reachable")
	}
	return active, missing
}

// ---- macOS Seatbelt ----

// sbplQuote quotes s as an SBPL string.
func sbplQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// macLibDirs are where Homebrew keeps the libraries llama-server links (OpenSSL, libomp, …): readable and
// mappable, never writable. Its var/ and etc/ (databases, configuration) are not among them.
var macLibDirs = []string{"/opt/homebrew/Cellar", "/opt/homebrew/opt", "/opt/homebrew/lib", "/usr/local/Cellar", "/usr/local/opt", "/usr/local/lib"}

// sbplProfile is the Seatbelt profile for p: everything denied except what system.sb allows every process (the
// system frameworks and libraries, the dyld cache, basic system services), reading and mapping the pinned files
// and directories and macLibDirs, listing ListDirs, writing llama-server's own directories, the Metal device and
// its compiler service, and listening on its unix socket (or on 127.0.0.1:Port). No outbound network, no
// process creation, and no XPC services but Metal's compiler (system.sb allows them all to version 1 profiles).
func sbplProfile(p sandboxPlan) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(deny default)\n(import \"system.sb\")\n")
	// system.sb allows looking up every XPC service for version 1 profiles; take that back (later rules win)
	b.WriteString("(deny mach-lookup (xpc-service-name-prefix \"\"))\n")
	fmt.Fprintf(&b, "(allow process-exec (literal %s))\n", sbplQuote(p.Bin))
	var read []string
	for _, d := range p.ReadDirs {
		read = append(read, "(subpath "+sbplQuote(d)+")")
	}
	for _, f := range p.ReadFiles {
		read = append(read, "(literal "+sbplQuote(f)+")")
	}
	for _, l := range p.ReadLinks { // the link itself; what it resolves to must be allowed on its own
		read = append(read, "(literal "+sbplQuote(l[0])+")")
	}
	var lib []string
	for _, d := range macLibDirs {
		lib = append(lib, "(subpath "+sbplQuote(d)+")")
	}
	fmt.Fprintf(&b, "(allow file-read* %s)\n", strings.Join(append(slices.Clone(read), lib...), " "))
	fmt.Fprintf(&b, "(allow file-map-executable %s)\n", strings.Join(append(slices.Clone(read), lib...), " "))
	if len(p.ListDirs) > 0 {
		var l []string
		for _, d := range p.ListDirs {
			l = append(l, "(literal "+sbplQuote(d)+")")
		}
		fmt.Fprintf(&b, "(allow file-read-data file-read-metadata %s)\n", strings.Join(l, " "))
	}
	var meta []string // stat of the directories above them, for path resolution (not their listing)
	seen := map[string]bool{}
	for _, x := range append(append(append(append(slices.Clone(p.ReadDirs), p.ReadFiles...), p.Write...), p.ListDirs...), macLibDirs...) {
		for d := filepath.Dir(x); d != "/" && d != "." && !seen[d]; d = filepath.Dir(d) {
			seen[d] = true
			meta = append(meta, "(literal "+sbplQuote(d)+")")
		}
	}
	slices.Sort(meta)
	if len(meta) > 0 {
		fmt.Fprintf(&b, "(allow file-read-metadata %s)\n", strings.Join(meta, " "))
	}
	if len(p.Write) > 0 {
		var w []string
		for _, d := range p.Write {
			w = append(w, "(subpath "+sbplQuote(d)+")")
		}
		fmt.Fprintf(&b, "(allow file-read* file-write* %s)\n", strings.Join(w, " "))
	}
	b.WriteString("(allow iokit-open (iokit-user-client-class \"AGXDeviceUserClient\") (iokit-user-client-class \"IOSurfaceRootUserClient\"))\n")
	// system.sb's services that llama-server and Metal do not need: certificates, analytics, notifications, the
	// user and group directory, background activities
	b.WriteString("(deny mach-lookup (global-name \"com.apple.trustd\") (global-name \"com.apple.trustd.agent\") " +
		"(global-name \"com.apple.analyticsd\") (global-name \"com.apple.analyticsd.messagetracer\") " +
		"(global-name \"com.apple.system.notification_center\") (global-name \"com.apple.system.opendirectoryd.libinfo\") " +
		"(global-name \"com.apple.system.opendirectoryd.membership\") (global-name \"com.apple.system.DirectoryService.libinfo_v1\") " +
		"(global-name \"com.apple.xpc.activity.unmanaged\"))\n")
	b.WriteString("(allow mach-lookup (xpc-service-name \"com.apple.MTLCompilerService\") (global-name \"com.apple.MTLCompilerService\") (global-name \"com.apple.gpumemd.source\"))\n")
	if p.Socket != "" {
		fmt.Fprintf(&b, "(allow network-bind network-inbound (local unix-socket (path-literal %s)))\n", sbplQuote(p.Socket))
	} else {
		fmt.Fprintf(&b, "(allow network-bind network-inbound (local ip \"localhost:%d\"))\n", p.Port)
	}
	return b.String()
}

// sandboxExecStatus describes sbplProfile's protections (sandbox-exec starts llama-server only after the kernel
// took the profile).
func sandboxExecStatus(p sandboxPlan) (active, missing []string) {
	active = []string{"files: only the pinned files, their llama.cpp-only directories, system libraries and Homebrew's Cellar/opt/lib readable",
		"writable: only its own directories", "no outbound network", "no new processes"}
	if p.Socket != "" {
		active = append(active, "listens only on its unix socket")
	} else {
		active = append(active, fmt.Sprintf("listens only on localhost:%d", p.Port))
	}
	missing = []string{"memory cap: none on macOS", "the Mach services that system.sb allows every process stay reachable"}
	if len(p.ListDirs) > 0 {
		missing = append(missing, "the names (not contents) of the files in "+strings.Join(p.ListDirs, ", ")+" are visible")
	}
	return active, missing
}

// localDir reports whether /usr/local exists (bwrap needs it to mount the empty tmpfs on); tests replace it.
var localDir = func() bool { fi, err := os.Stat("/usr/local"); return err == nil && fi.IsDir() }
