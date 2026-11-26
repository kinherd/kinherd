// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// Sandbox modes (llm[].sandbox in config.json; docs/LLM.md, "Sandbox").
const (
	SandboxAuto    = "auto"    // the best sandbox available; without one llama-server runs unsandboxed, with a warning
	SandboxRequire = "require" // refuse to start llama-server without a sandbox
	SandboxOff     = "off"     // never sandbox
)

// Sandbox kinds: what contains a running llama-server.
const (
	KindSystemd     = "systemd"      // a transient systemd user service with sandboxing properties (Linux)
	KindBwrap       = "bwrap"        // bubblewrap (Linux without a systemd user manager)
	KindSandboxExec = "sandbox-exec" // a generated Seatbelt profile (macOS)
	KindNone        = "none"         // not sandboxed
)

// SandboxStatus says how the running llama-server is contained (status.json, `kinherd-node status`).
type SandboxStatus struct {
	Mode string `json:"mode"`
	Kind string `json:"kind"`
	// Socket is true when llama-server listens on a unix socket in its own directory instead of a TCP port.
	Socket bool `json:"socket,omitempty"`
	// Active are the protections applied; Missing those that are not, with the reason.
	Active  []string `json:"active,omitempty"`
	Missing []string `json:"missing,omitempty"`
}

func (c Config) sandboxMode() string {
	if c.Sandbox == "" {
		return SandboxAuto
	}
	return c.Sandbox
}

// sandboxPlan is what one sandboxed start needs: the command, and the paths llama-server may see.
type sandboxPlan struct {
	Bin  string   // the real llama-server file
	Args []string // its arguments
	Dir  string   // working directory (the binary's real directory)
	// ReadFiles and ReadDirs are visible read-only: the pinned files and the scanned library and plugin
	// directories. Write are llama-server's own empty directories (config, data, the socket's directory).
	ReadFiles []string
	ReadDirs  []string
	Write     []string
	Socket    string // the unix socket llama-server listens on; "" for TCP on 127.0.0.1:Port
	Port      int
	CPUOnly   bool     // gpuLayers 0: no GPU driver in the process
	Hide      []string // directories with the user's files to hide besides the home directories (Linux)
}

// readSet splits the files and directories of a watch list into what llama-server may read: every pinned file
// and every scanned directory that exists, plus the binary's directory (its working directory). Files inside a
// listed directory are left out.
func readSet(ws []Watch, bin string) (files, dirs []string) {
	dirs = []string{filepath.Dir(bin)}
	for _, w := range ws {
		switch {
		case w.Path == "":
		case w.dir && !w.absent:
			dirs = append(dirs, w.Path)
		case !w.dir:
			files = append(files, w.Path)
		}
	}
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)
	var top []string // without directories inside another listed one
	for _, d := range dirs {
		if !slices.ContainsFunc(top, func(p string) bool { return within(d, p) }) {
			top = append(top, d)
		}
	}
	slices.Sort(files)
	files = slices.Compact(files)
	files = slices.DeleteFunc(files, func(f string) bool {
		return slices.ContainsFunc(top, func(d string) bool { return within(f, d) })
	})
	return files, top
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

// systemdMinVersion is the oldest systemd the node uses (ProtectHome=tmpfs, RestrictSUIDSGID=, ProtectHostname=).
const systemdMinVersion = 242

// systemdProps are the properties of llama-server's transient user service for systemd version v: the
// sandboxing (what applies in a user manager without privileges), the paths it may see and the node's limits
// (limits: Name=value, copied from the node's own cgroup). active and missing describe the protections for the
// status.
func systemdProps(p sandboxPlan, v int, limits []string) (props, active, missing []string) {
	ro := append(slices.Clone(p.ReadDirs), p.ReadFiles...)
	list := []systemdProp{
		// a user manager sets up the namespaces below in a user namespace that maps only the user
		{"PrivateUsers=yes", 0, ""},
		{"ProtectSystem=strict", 0, "file system read-only"},
		{"ProtectHome=tmpfs", 0, "home directories hidden (/home, /root, /run/user)"},
		{"PrivateTmp=yes", 0, "private /tmp"},
		{"NoNewPrivileges=yes", 0, "no new privileges"},
		{"RestrictSUIDSGID=yes", 0, ""},
		{"LockPersonality=yes", 0, ""},
		{"RestrictRealtime=yes", 0, ""},
		{"RestrictNamespaces=yes", 0, "no new namespaces"},
		{"SystemCallFilter=@system-service", 0, "system call filter (@system-service)"},
		{"SystemCallArchitectures=native", 0, ""},
		{"SystemCallErrorNumber=EPERM", 0, ""},
		{"ProtectKernelTunables=yes", 0, "kernel tunables, modules and cgroups read-only"},
		{"ProtectKernelModules=yes", 0, ""},
		{"ProtectControlGroups=yes", 0, ""},
		{"ProtectHostname=yes", 0, ""},
		{"KeyringMode=private", 0, ""},
		{"UMask=0077", 0, ""},
		{"ProtectKernelLogs=yes", 244, ""},
		{"ProtectClock=yes", 245, ""},
		{"ProtectProc=invisible", 247, "other users' processes hidden"},
		{"PrivateIPC=yes", 248, "private IPC"},
		{"PrivatePIDs=yes", 257, "own process namespace and /proc"},
	}
	if len(p.Hide) > 0 {
		var t []string
		for _, h := range p.Hide {
			t = append(t, systemdPath(h)+":ro")
		}
		list = append(list, systemdProp{"TemporaryFileSystem=" + strings.Join(t, " "), 0, "hidden: " + strings.Join(p.Hide, " ")})
	}
	if p.Socket != "" {
		list = append(list, systemdProp{"PrivateNetwork=yes", 0, "no network: a private network namespace, unix socket only"},
			systemdProp{"RestrictAddressFamilies=AF_UNIX", 0, ""})
	} else {
		list = append(list, systemdProp{"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6", 0, ""})
		missing = append(missing, "network: this llama-server has no unix socket support, so it listens on TCP and keeps the "+
			"network (IPAddressDeny= needs cgroup BPF, which a systemd user manager cannot attach)")
	}
	if p.CPUOnly {
		list = append(list, systemdProp{"MemoryDenyWriteExecute=yes", 0, "no writable and executable memory"})
	} else {
		missing = append(missing, "MemoryDenyWriteExecute: only for CPU-only models (gpuLayers 0); GPU drivers may generate code")
	}
	for _, x := range list {
		if v < x.since {
			if x.label != "" {
				missing = append(missing, fmt.Sprintf("%s: needs systemd %d (this is %d)", x.label, x.since, v))
			}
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
		active = append(active, "writable: only its own directories")
	}
	props = append(props, "Nice=19", "CPUSchedulingPolicy=idle", "IOSchedulingClass=idle", "CPUWeight=1", "IOWeight=1")
	props = append(props, limits...)
	missing = append(missing, "CapabilityBoundingSet: a user manager cannot change it (llama-server has no capabilities anyway)",
		"devices: /dev stays visible for the GPU")
	return props, active, missing
}

// systemdPath is p in a space-separated unit setting. Paths that would need quoting there (systemdUnsafe) are
// not given to systemd: the node uses another sandbox for them.
func systemdPath(p string) string { return p }

// systemdUnsafe is the first path that cannot be written plainly in a unit setting (white space, ':', quotes,
// backslashes, '%' specifiers, a leading '-' or '+'), or "".
func systemdUnsafe(ps ...string) string {
	for _, p := range ps {
		if strings.ContainsAny(p, " \t\n:\\\"'%") || strings.HasPrefix(p, "-") || strings.HasPrefix(p, "+") {
			return p
		}
	}
	return ""
}

func joinPaths(ps []string) string { return strings.Join(ps, " ") }

// systemdRunArgv is the systemd-run command line that runs p in the transient user service unit, with the
// environment from envFile and the manager's other variables (unset) removed.
func systemdRunArgv(p sandboxPlan, unit, envFile string, unset, props []string) []string {
	a := []string{"--user", "--quiet", "--collect", "--pipe", "--wait", "--unit=" + unit,
		"--working-directory=" + p.Dir, "--property=EnvironmentFile=" + envFile}
	if len(unset) > 0 {
		a = append(a, "--property=UnsetEnvironment="+strings.Join(unset, " "))
	}
	for _, x := range props {
		a = append(a, "--property="+x)
	}
	return append(append(a, "--", p.Bin), p.Args...)
}

// envFileContent renders env for EnvironmentFile=: one KEY='value' per line. A value with a quote, backslash or
// newline cannot be written this way and is left out (returned in dropped).
func envFileContent(env []string) (content string, dropped []string) {
	var b strings.Builder
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		if strings.ContainsAny(v, "'\\\n\r") || k == "" {
			dropped = append(dropped, k)
			continue
		}
		fmt.Fprintf(&b, "%s='%s'\n", k, v)
	}
	return b.String(), dropped
}

// ---- bubblewrap ----

// bwrapArgv is the bwrap command line for p: new user, IPC, PID, UTS and cgroup namespaces (and network with a
// unix socket), the file system read-only with the home directories and Hide behind empty tmpfs, the pinned
// paths read-only and llama-server's own directories writable. exists reports whether a path exists (tmpfs
// mounts on missing directories are skipped).
func bwrapArgv(p sandboxPlan, homes []string, exists func(string) bool) []string {
	a := []string{"--die-with-parent", "--new-session", "--unshare-user", "--unshare-ipc", "--unshare-pid",
		"--unshare-uts", "--unshare-cgroup-try"}
	if p.Socket != "" {
		a = append(a, "--unshare-net")
	}
	a = append(a, "--ro-bind", "/", "/", "--dev-bind", "/dev", "/dev", "--proc", "/proc")
	hide := append(append(slices.Clone(homes), "/tmp", "/var/tmp", "/run"), p.Hide...)
	for _, h := range hide {
		if exists(h) {
			a = append(a, "--tmpfs", h)
		}
	}
	for _, d := range p.ReadDirs {
		a = append(a, "--ro-bind", d, d)
	}
	for _, f := range p.ReadFiles {
		a = append(a, "--ro-bind", f, f)
	}
	for _, w := range p.Write {
		a = append(a, "--bind", w, w)
	}
	a = append(a, "--chdir", p.Dir, "--cap-drop", "ALL", "--", p.Bin)
	return append(a, p.Args...)
}

// bwrapStatus describes bwrapArgv's protections.
func bwrapStatus(p sandboxPlan) (active, missing []string) {
	active = []string{"file system read-only", "home directories hidden", "private /tmp and /run", "own user, PID, IPC and UTS namespaces",
		"no capabilities", "writable: only its own directories"}
	if len(p.Hide) > 0 {
		active = append(active, "hidden: "+strings.Join(p.Hide, " "))
	}
	if p.Socket != "" {
		active = append(active, "no network: a private network namespace, unix socket only")
	} else {
		missing = append(missing, "network: this llama-server has no unix socket support, so it listens on TCP and keeps the network")
	}
	missing = append(missing, "system call filter: bwrap has none of its own", "memory limits: not in a cgroup of its own (the node's limits apply)",
		"devices: /dev stays visible for the GPU")
	return active, missing
}

// ---- macOS Seatbelt ----

// sbplQuote quotes s as an SBPL string.
func sbplQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// macLibDirs are where Homebrew keeps the libraries llama-server links (OpenSSL, libomp, …): readable and
// mappable, never writable. They hold installed software, not the user's files.
var macLibDirs = []string{"/opt/homebrew", "/usr/local/Cellar", "/usr/local/opt", "/usr/local/lib"}

// sbplProfile is the Seatbelt profile for p: everything denied except what system.sb allows every process (the
// system frameworks and libraries, the dyld cache, basic system services), reading and mapping the pinned files
// and directories and macLibDirs, writing llama-server's own directories, the Metal device, and listening on its
// unix socket (or on 127.0.0.1:Port). No outbound network, no process creation.
func sbplProfile(p sandboxPlan) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(deny default)\n(import \"system.sb\")\n")
	fmt.Fprintf(&b, "(allow process-exec (literal %s))\n", sbplQuote(p.Bin))
	var read []string
	for _, d := range p.ReadDirs {
		read = append(read, "(subpath "+sbplQuote(d)+")")
	}
	for _, f := range p.ReadFiles {
		read = append(read, "(literal "+sbplQuote(f)+")")
	}
	var lib []string
	for _, d := range macLibDirs {
		lib = append(lib, "(subpath "+sbplQuote(d)+")")
	}
	fmt.Fprintf(&b, "(allow file-read* %s)\n", strings.Join(append(slices.Clone(read), lib...), " "))
	fmt.Fprintf(&b, "(allow file-map-executable %s)\n", strings.Join(append(slices.Clone(read), lib...), " "))
	var meta []string // stat of the directories above them, for path resolution (not their listing)
	seen := map[string]bool{}
	for _, x := range append(append(append(slices.Clone(p.ReadDirs), p.ReadFiles...), p.Write...), macLibDirs...) {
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
	b.WriteString("(allow mach-lookup (global-name \"com.apple.MTLCompilerService\") (global-name \"com.apple.gpumemd.source\"))\n")
	if p.Socket != "" {
		fmt.Fprintf(&b, "(allow network-bind network-inbound (local unix-socket (path-literal %s)))\n", sbplQuote(p.Socket))
	} else {
		fmt.Fprintf(&b, "(allow network-bind network-inbound (local ip \"localhost:%d\"))\n", p.Port)
	}
	return b.String()
}

// sandboxExecStatus describes sbplProfile's protections.
func sandboxExecStatus(p sandboxPlan) (active, missing []string) {
	active = []string{"files: only the pinned files, system libraries and Homebrew's lib directories readable",
		"writable: only its own directories", "no outbound network", "no new processes"}
	if p.Socket != "" {
		active = append(active, "listens only on its unix socket")
	} else {
		active = append(active, fmt.Sprintf("listens only on localhost:%d", p.Port))
	}
	missing = []string{"memory limits: none on macOS", "Mach services that system.sb allows every process stay reachable"}
	return active, missing
}
