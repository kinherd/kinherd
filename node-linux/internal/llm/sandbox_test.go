// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeGet asks the running fake llama-server for path, on its socket or port.
func fakeGet(s *Server, path string) (*http.Response, error) {
	return fakeGetURL(s, s.Status().URL, path)
}

func fakeGetURL(s *Server, u, path string) (*http.Response, error) {
	if sock, ok := strings.CutPrefix(u, "unix:"); ok {
		c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}}
		return c.Get("http://" + socketHost + path)
	}
	return http.Get(u + path)
}

func fakeClient(s *Server) *http.Client { return s.client }

func fakeBase(u string) string {
	if strings.HasPrefix(u, "unix:") {
		return "http://" + socketHost
	}
	return u
}

func TestReadSet(t *testing.T) {
	ws := []Watch{{Role: "llama-server", Path: "/opt/l/bin/llama-server"}, {Role: "model", Path: "/data/m/a.gguf"},
		{Role: "library", Path: "/opt/l/bin/libggml.so"}, {Role: "plugins", Path: "/opt/l/lib", dir: true},
		{Role: "plugins", Path: "/opt/l/lib/sub", dir: true}, {Role: "kernels", Path: "/opt/l/bin/kernels", dir: true, absent: true},
		{Role: "library", Path: "/usr/lib/libllama.so"}, {Role: "mmproj", Path: "/data/m/p.gguf"},
		{Role: "plugins", Path: "/home/u/.local/lib", dir: true}, {Role: "library", Path: "/home/u/.local/lib/libggml-cpu.so"}}
	dedicated := func(d string) bool { return strings.HasPrefix(d, "/opt/l") }
	files, dirs, list := readSet(ws, "/opt/l/bin/llama-server", dedicated)
	if strings.Join(dirs, " ") != "/opt/l/bin /opt/l/lib" {
		t.Errorf("dirs %v", dirs)
	}
	if strings.Join(files, " ") != "/data/m/a.gguf /data/m/p.gguf /home/u/.local/lib/libggml-cpu.so /usr/lib/libllama.so" {
		t.Errorf("files %v", files)
	}
	if strings.Join(list, " ") != "/home/u/.local/lib" {
		t.Errorf("list %v", list)
	}
	// a binary in a directory with other files (~/bin, /usr/bin): only its pinned files, never the directory
	ws = []Watch{{Role: "llama-server", Path: "/home/u/bin/llama-server"}, {Role: "plugins", Path: "/home/u/bin", dir: true}}
	files, dirs, list = readSet(ws, "/home/u/bin/llama-server", func(string) bool { return false })
	if len(dirs) != 0 || strings.Join(files, " ") != "/home/u/bin/llama-server" || strings.Join(list, " ") != "/home/u/bin" {
		t.Errorf("home bin: %v %v %v", files, dirs, list)
	}
	if !within("/a/b", "/a") || within("/ab", "/a") || !within("/a", "/a") {
		t.Error("within")
	}
	// dedicatedDir: llama.cpp's files only
	d := tempDir(t)
	for _, n := range []string{"llama-server", "libggml-cpu.so", "libllama.so.1", "LICENSE", "ggml-metal.metallib"} {
		writeFile(t, filepath.Join(d, n), "x")
	}
	if !dedicatedDir(d) {
		t.Error("a llama.cpp directory is not dedicated")
	}
	os.Symlink("libllama.so.1", filepath.Join(d, "libllama.so")) // a library's usual link
	os.MkdirAll(filepath.Join(d, "kernels"), 0o700)
	writeFile(t, filepath.Join(d, "kernels", "ggml-metal.metal"), "x")
	if !dedicatedDir(d) {
		t.Error("a llama.cpp directory with a library link and kernels/ is not dedicated")
	}
	// entries that only look like llama.cpp's
	home, _ := os.UserHomeDir()
	for name, make := range map[string]func(p string) error{
		"llama-dir":      func(p string) error { return os.Mkdir(p, 0o700) },
		"llama-home":     func(p string) error { return os.Symlink(home, p) },
		"libggml-x.so":   func(p string) error { return os.Symlink(filepath.Join(home, ".bashrc"), p) }, // a file elsewhere
		"llama-dangling": func(p string) error { return os.Symlink("/nonexistent-kn", p) },
		"notes.txt":      func(p string) error { return os.WriteFile(p, nil, 0o600) },
	} {
		p := filepath.Join(d, name)
		if err := make(p); err != nil {
			t.Fatal(err)
		}
		if dedicatedDir(d) {
			t.Errorf("dedicated with %s", name)
		}
		os.RemoveAll(p)
	}
	for name, body := range map[string]string{"secret.txt": "x", "llama-server": "x"} { // kernels/ follows the rules too
		p := filepath.Join(d, "kernels", name)
		writeFile(t, p, body)
		if dedicatedDir(d) {
			t.Errorf("dedicated with kernels/%s", name)
		}
		os.Remove(p)
	}
	os.Mkdir(filepath.Join(d, "kernels", "kernels"), 0o700)
	if dedicatedDir(d) {
		t.Error("dedicated with kernels/kernels")
	}
}

func testPlan() sandboxPlan {
	return sandboxPlan{Bin: "/opt/l/bin/llama-server", Args: []string{"--model", "/data/m/a.gguf", "--host", "/st/run/llama.sock"},
		Dir: "/opt/l/bin", ReadFiles: []string{"/data/m/a.gguf"}, ReadDirs: []string{"/opt/l/bin"},
		Write: []string{"/st/llama-config", "/st/llama-data", "/st/run"}, Socket: "/st/run/llama.sock", Root: []string{"/etc/ld.so.cache", "/opt/rocm/lib", "/usr"},
		RootLinks: [][2]string{{"/lib", "usr/lib"}},
		MemoryMB:  6144, Devices: []string{"/dev/dri/renderD128"}}
}

func TestSystemdProps(t *testing.T) {
	p := testPlan()
	props, active, missing := systemdProps(p, 257)
	for _, want := range []string{"PrivateUsers=yes", "TemporaryFileSystem=/:ro", "MountAPIVFS=yes", "TemporaryFileSystem=/tmp:ro", "NoNewPrivileges=yes",
		"PrivateNetwork=yes", "RestrictAddressFamilies=AF_UNIX", "SystemCallFilter=@system-service", "LockPersonality=yes",
		"RestrictNamespaces=yes", "ProtectProc=invisible", "PrivatePIDs=yes",
		"NoExecPaths=/st/llama-config /st/llama-data /st/run", "PrivateDevices=yes",
		"BindPaths=/dev/dri/renderD128", "DeviceAllow=/dev/dri/renderD128 rw", "TasksMax=512",
		"TemporaryFileSystem=/dev/pts:ro /run:ro /usr/local:ro", "SystemCallFilter=landlock_create_ruleset landlock_add_rule landlock_restrict_self",
		"BindReadOnlyPaths=/etc/ld.so.cache /opt/rocm/lib /usr /opt/l/bin /data/m/a.gguf /lib", "BindPaths=/st/llama-config /st/llama-data /st/run",
		"MemoryMax=6144M", "MemoryHigh=5120M", "MemorySwapMax=0"} {
		if !slices.Contains(props, want) {
			t.Errorf("missing %s in %v", want, props)
		}
	}
	deny := ""
	for _, x := range props {
		if strings.HasPrefix(x, "SystemCallFilter=~") {
			deny = x
		}
	}
	for _, c := range []string{"io_uring_setup", "io_uring_enter", "io_uring_register", "process_vm_readv", "process_vm_writev", "keyctl"} {
		if !strings.Contains(deny, c) {
			t.Errorf("%s not refused: %q", c, deny)
		}
	}
	if strings.Contains(deny, "memfd_create") {
		t.Error("memfd_create refused for a GPU model")
	}
	if !slices.ContainsFunc(props, func(x string) bool { return strings.HasPrefix(x, "TemporaryFileSystem=/dev/shm:noexec") }) {
		t.Errorf("no private /dev/shm: %v", props)
	}
	for _, bad := range []string{"MemoryDenyWriteExecute=yes", "IPAddressDeny=any", "CapabilityBoundingSet="} {
		if slices.Contains(props, bad) {
			t.Errorf("%s set: %v", bad, props)
		}
	}
	// what only the check of the running process can confirm is not claimed here
	for _, a := range active {
		if strings.Contains(a, "(checked)") || strings.HasPrefix(a, "no network") || strings.HasPrefix(a, "file system") {
			t.Errorf("claimed before the check: %q", a)
		}
	}
	if !slices.ContainsFunc(missing, func(m string) bool { return strings.HasPrefix(m, "MemoryDenyWriteExecute") }) {
		t.Errorf("missing %v", missing)
	}
	for _, x := range props {
		if strings.HasPrefix(x, "NoExecPaths=") && strings.Contains(x, "/dev/shm") {
			t.Errorf("NoExecPaths= on /dev/shm binds the host's over the private one: %s", x)
		}
	}
	p.Helper = "/usr/local/bin/kinherd-node"
	a := systemdRunArgv(p, "/usr/bin/systemd-run", "u", "/e", nil, props)
	if !slices.Contains(a, "--property=Nice=19") || !slices.Contains(a, "--property=CPUSchedulingPolicy=idle") ||
		!slices.Contains(a, "--property=OOMScoreAdjust=1000") || !strings.Contains(strings.Join(a, " "), " -- /usr/local/bin/kinherd-node llm-exec -- /opt/l/bin/llama-server ") {
		t.Errorf("no priority: %v", a)
	}
	// CPU only: MemoryDenyWriteExecute; TCP: the host network stays, said so
	p.Socket, p.CPUOnly = "", true
	props, _, missing = systemdProps(p, 257)
	if !slices.Contains(props, "MemoryDenyWriteExecute=yes") || slices.Contains(props, "PrivateNetwork=yes") ||
		!slices.Contains(props, "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6") {
		t.Errorf("tcp: %v", props)
	}
	if !slices.ContainsFunc(missing, func(m string) bool { return strings.HasPrefix(m, "network:") }) {
		t.Errorf("tcp missing %v", missing)
	}
}

func TestSystemdRunArgv(t *testing.T) {
	p := testPlan()
	a := systemdRunArgv(p, "/usr/bin/systemd-run", "kinherd-llm-m", "/st/llm-m.env", []string{"LD_PRELOAD"}, []string{"PrivateTmp=yes"})
	want := []string{"--user", "--scope", "--quiet", "--collect", "--unit=kinherd-llm-m.scope", "--",
		"/usr/bin/systemd-run", "--user", "--quiet", "--collect", "--pipe", "--wait", "--unit=kinherd-llm-m.service",
		"--property=BindsTo=kinherd-llm-m.scope", "--property=After=kinherd-llm-m.scope", "--property=TimeoutStopSec=10", "--working-directory=/opt/l/bin",
		"--property=EnvironmentFile=/st/llm-m.env", "--property=UnsetEnvironment=LD_PRELOAD", "--property=PrivateTmp=yes",
		"--property=Nice=19", "--property=CPUSchedulingPolicy=idle", "--property=IOSchedulingClass=idle", "--property=OOMScoreAdjust=1000", "--",
		"/opt/l/bin/llama-server", "--model", "/data/m/a.gguf", "--host", "/st/run/llama.sock"}
	if !slices.Equal(a, want) {
		t.Errorf("%q", a)
	}
	content, dropped := envFileContent([]string{"PATH=/usr/bin:/bin", "LLAMA_API_KEY=abc", "X=it's", "LANG=C.UTF-8", "BAD KEY=1", "1X=2"})
	if content != "PATH='/usr/bin:/bin'\nLLAMA_API_KEY='abc'\nLANG='C.UTF-8'\n" || !slices.Equal(dropped, []string{"X", "BAD KEY", "1X"}) {
		t.Errorf("%q %v", content, dropped)
	}
	if got := managerOnlyEnv("PATH=/bin\nLD_PRELOAD=/x.so\nGGML_BACKEND_PATH=/y\nHOME=/h\nbad key=1\n", []string{"PATH=/usr/bin", "HOME=/h"}); !slices.Equal(got, []string{"GGML_BACKEND_PATH", "LD_PRELOAD"}) {
		t.Errorf("unset %v", got)
	}
	for _, bad := range []string{"/c d", "/a:b", "/a/%h", "rel/x", "/a/-x", "/a\"b", "/a'b", "/a\\b", "/a$b", "/a;b", "/a\nb"} {
		if systemdUnsafe("/ok", bad) != bad {
			t.Errorf("%q accepted", bad)
		}
	}
	if systemdUnsafe("/ok/x.gguf", "/home/u/.local/state/aigw-node/llama-run-qwen2.5_1@b") != "" {
		t.Error("a plain path refused")
	}
	sa := strings.Join(scopeArgv(p, "kinherd-llm-m.scope", "/usr/bin/env", []string{"/usr/bin/bwrap", "--x"}), " ")
	if sa != "--user --scope --quiet --collect --unit=kinherd-llm-m.scope --property=MemoryHigh=5120M --property=MemoryMax=6144M "+
		"--property=MemorySwapMax=0 --property=TasksMax=512 --property=CPUWeight=1 --property=IOWeight=1 "+
		"-- /usr/bin/env -u XDG_RUNTIME_DIR -u DBUS_SESSION_BUS_ADDRESS /usr/bin/bwrap --x" {
		t.Errorf("scope: %s", sa)
	}
}

func TestBwrapArgv(t *testing.T) {
	p := testPlan()
	oldLocal := localDir
	defer func() { localDir = oldLocal }()
	localDir = func() bool { return true }
	a := strings.Join(bwrapArgv(p), " ")
	if !strings.Contains(a, "--ro-bind /usr /usr --tmpfs /usr/local") || !strings.Contains(a, "--remount-ro /usr/local") {
		t.Errorf("/usr/local not emptied: %s", a)
	}
	for _, want := range []string{"--die-with-parent", "--unshare-user", "--unshare-pid", "--unshare-net", "--as-pid-1",
		"--ro-bind /etc/ld.so.cache /etc/ld.so.cache --ro-bind /opt/rocm/lib /opt/rocm/lib --ro-bind /usr /usr --tmpfs /usr/local --symlink usr/lib /lib",
		"--ro-bind /sys /sys --proc /proc --dev /dev --tmpfs /tmp --dev-bind-try /dev/dri/renderD128 /dev/dri/renderD128",
		"--ro-bind /opt/l/bin /opt/l/bin --ro-bind /data/m/a.gguf /data/m/a.gguf",
		"--bind /st/llama-config /st/llama-config --bind /st/llama-data /st/llama-data --bind /st/run /st/run",
		"--remount-ro /tmp --remount-ro / --chdir /opt/l/bin --cap-drop ALL -- /opt/l/bin/llama-server --model /data/m/a.gguf"} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %q in %s", want, a)
		}
	}
	if strings.Contains(a, "--ro-bind / /") || strings.Contains(a, "/home") {
		t.Errorf("the host's root or home is bound: %s", a)
	}
	if strings.Contains(a, "--dev-bind /dev /dev") {
		t.Error("the host /dev (with its shared /dev/shm) is bound")
	}
	if strings.Contains(a, "--disable-userns") || strings.Contains(a, "--seccomp") {
		t.Errorf("not asked for: %s", a)
	}
	p.NoUserns, p.Seccomp, p.Helper = true, true, "/h/kinherd-node"
	a = strings.Join(bwrapArgv(p), " ")
	if !strings.Contains(a, "--disable-userns --assert-userns-disabled --seccomp 3") || !strings.HasSuffix(a, "-- /h/kinherd-node llm-exec --die-with-parent -- /opt/l/bin/llama-server --model /data/m/a.gguf --host /st/run/llama.sock") {
		t.Errorf("hardened: %s", a)
	}
	if active, missing := bwrapStatus(p, true); !slices.Contains(active, "system call filter: the node's, via bwrap --seccomp (set)") ||
		slices.ContainsFunc(missing, func(m string) bool {
			return strings.HasPrefix(m, "system call filter") || strings.HasPrefix(m, "new user namespaces")
		}) {
		t.Errorf("hardened status %v %v", active, missing)
	}
	if !bwrapAtLeast("bubblewrap 0.9.0", 0, 8) || !bwrapAtLeast("bubblewrap 1.0", 0, 8) || bwrapAtLeast("bubblewrap 0.6.2", 0, 8) || bwrapAtLeast("", 0, 8) {
		t.Error("bwrapAtLeast")
	}
	p.Socket = ""
	if a := strings.Join(bwrapArgv(p), " "); strings.Contains(a, "--unshare-net") {
		t.Errorf("tcp: %s", a)
	}
	if _, missing := bwrapStatus(p, false); !slices.ContainsFunc(missing, func(m string) bool { return strings.HasPrefix(m, "network:") }) ||
		!slices.ContainsFunc(missing, func(m string) bool { return strings.HasPrefix(m, "memory cap:") }) {
		t.Errorf("bwrap missing %v", missing)
	}
}

func TestSBPLProfile(t *testing.T) {
	p := testPlan()
	p.ReadFiles = append(p.ReadFiles, `/data/m/we"ird.gguf`)
	p.ListDirs = []string{"/Users/u/bin"}
	prof := sbplProfile(p)
	for _, want := range []string{"(version 1)", "(deny default)", `(deny mach-lookup (xpc-service-name-prefix ""))`, `(import "system.sb")`, `(allow process-exec (literal "/opt/l/bin/llama-server"))`,
		`(subpath "/opt/l/bin")`, `(literal "/data/m/a.gguf")`, `(literal "/data/m/we\"ird.gguf")`,
		`(allow file-read* file-write* (subpath "/st/llama-config") (subpath "/st/llama-data") (subpath "/st/run"))`,
		`(allow network-bind network-inbound (local unix-socket (path-literal "/st/run/llama.sock")))`,
		`(iokit-user-client-class "AGXDeviceUserClient")`, `(literal "/data/m")`, `(subpath "/opt/homebrew/Cellar")`,
		`(allow file-read-data file-read-metadata (literal "/Users/u/bin"))`, `(global-name "com.apple.trustd")`,
		`(global-name "com.apple.analyticsd")`, `(global-name "com.apple.system.notification_center")`} {
		if !strings.Contains(prof, want) {
			t.Errorf("missing %s in\n%s", want, prof)
		}
	}
	for _, bad := range []string{"network-outbound", "process-fork", `(subpath "/data/m")`, `(subpath "/Users`, `(subpath "/opt/homebrew")`} {
		if strings.Contains(prof, bad) {
			t.Errorf("%s in\n%s", bad, prof)
		}
	}
	p.Socket, p.Port = "", 41234
	if prof := sbplProfile(p); !strings.Contains(prof, `(local ip "localhost:41234")`) {
		t.Errorf("tcp:\n%s", prof)
	}
}

// Without a sandbox program: "auto" runs unsandboxed and says why, "require" refuses, "off" says it is off; on
// Linux "require" refuses a TCP llama-server (it keeps the host network) before looking for a sandbox.
func TestSandboxModes(t *testing.T) {
	oldOS, oldTools := sandboxGOOS, sandboxTools
	defer func() { sandboxGOOS, sandboxTools = oldOS, oldTools }()
	sandboxTools = func(string) string { return "" }
	p := testPlan()
	for _, goos := range []string{"linux", "darwin", "plan9"} {
		sandboxGOOS = goos
		s := New(Config{ID: "m"}, quiet())
		sb, err := s.sandbox(context.Background(), p, nil, tempDir(t))
		if err != nil || sb.status.Kind != KindNone || sb.status.Mode != SandboxAuto || !strings.HasPrefix(sb.status.Missing[0], "not sandboxed") ||
			sb.argv[0] != p.Bin {
			t.Fatalf("%s auto: %+v %v", goos, sb, err)
		}
		s.Sandbox = SandboxRequire
		if _, err := s.sandbox(context.Background(), p, nil, tempDir(t)); !isRefused(err) {
			t.Fatalf("%s require: %v", goos, err)
		}
		s.Sandbox = SandboxOff
		if sb, err := s.sandbox(context.Background(), p, nil, tempDir(t)); err != nil || sb.status.Kind != KindNone || sb.status.Missing[0] != "sandbox off (config.json)" {
			t.Fatalf("%s off: %+v %v", goos, sb, err)
		}
	}
	sandboxGOOS = "linux"
	sandboxTools = oldTools
	tcp := p
	tcp.Socket = ""
	s := New(Config{ID: "m", Sandbox: SandboxRequire}, quiet())
	if _, err := s.sandbox(context.Background(), tcp, nil, tempDir(t)); !isRefused(err) || !strings.Contains(err.Error(), "unix socket") {
		t.Fatalf("require with TCP on Linux: %v", err)
	}
	if (Config{ID: "m", Model: "/m.gguf", Sandbox: "maybe"}).Check() == nil {
		t.Fatal("bad sandbox mode accepted")
	}
	if (Config{ID: "m", Model: "/m.gguf", MemoryMaxMB: -1}).Check() == nil {
		t.Fatal("negative memoryMaxMB accepted")
	}
}

// Sandbox programs come from /usr/bin or /bin only, root-owned and not writable by others.
func TestSandboxToolsTrusted(t *testing.T) {
	if p := sandboxTools("sh"); p != "" && !strings.HasPrefix(p, "/usr/bin/") && !strings.HasPrefix(p, "/bin/") {
		t.Errorf("sh from %s", p)
	}
	mine := writeFile(t, filepath.Join(tempDir(t), "bwrap"), "#!/bin/sh\n")
	os.Chmod(mine, 0o755)
	if os.Getuid() != 0 && trustedTool(mine) {
		t.Error("a file of mine is trusted")
	}
	old := toolDirs
	defer func() { toolDirs = old }()
	toolDirs = []string{filepath.Dir(mine)}
	if os.Getuid() != 0 && sandboxTools("bwrap") != "" {
		t.Error("a bwrap the user can replace is used")
	}
}

// hiddenDirs hides the node's own directories when they are outside the home directories, once each.
func TestHiddenDirs(t *testing.T) {
	old := sandboxGOOS
	defer func() { sandboxGOOS = old }()
	sandboxGOOS = "darwin"
	if hiddenDirs("/x") != nil {
		t.Error("hidden on macOS (deny by default)")
	}
	sandboxGOOS = "linux"
	d, _ := filepath.EvalSymlinks(tempDir(t))
	state, cfg := filepath.Join(d, "state"), filepath.Join(d, "state", "sub")
	os.MkdirAll(cfg, 0o700)
	h := hiddenDirs(cfg, state, "/nonexistent-kn")
	covered := slices.ContainsFunc(h, func(x string) bool { return within(state, x) }) // ($HOME may already cover it)
	if !covered || slices.Contains(h, cfg) || slices.Contains(h, "/nonexistent-kn") {
		t.Errorf("%v", h)
	}
}

// A llama-server recorded by a node that was killed is stopped at the next start, and its temporary socket
// directory removed; a recorded pid that now runs another program is left alone.
func TestStopLeftover(t *testing.T) {
	base := tempDir(t)
	tmp, err := os.MkdirTemp("", "kn-llm-")
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	c := exec.Command(exe, "--host", filepath.Join(tempDir(t), "s.sock")) // a stand-in that stays up
	c.Env = append(os.Environ(), "AIGW_SANDBOX_PROBE=1")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	time.Sleep(100 * time.Millisecond)
	notStopped := func(why string) {
		t.Helper()
		select {
		case <-done:
			t.Fatal(why)
		case <-time.After(200 * time.Millisecond):
		}
	}
	writeRunFile(base, "m", c.Process.Pid, "/bin/sh", tmp) // the record names another program
	stopLeftover(base, "m", exe)
	notStopped("a process the record names another program for was stopped")
	writeRunFile(base, "m", c.Process.Pid, exe, tmp) // the record is right, but this start runs another llama-server
	if w := stopLeftover(base, "m", "/usr/bin/true"); !strings.Contains(w, "still runs") || !exists(keptFile(base, "m")) {
		t.Errorf("not kept and said: %q", w)
	}
	notStopped("a process running another binary than this start's llama-server was stopped")
	os.Remove(keptFile(base, "m"))
	writeRunFile(base, "m", c.Process.Pid, exe, tmp)
	stopLeftover(base, "m", exe)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		c.Process.Kill()
		t.Fatal("the leftover was not stopped")
	}
	if exists(tmp) || exists(runFile(base, "m")) {
		t.Error("left behind")
	}
}

// verifyLinux on a process that is not sandboxed (this test) finds its namespaces shared and says so.
func TestVerifyLinuxUnsandboxed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux")
	}
	visible := writeFile(t, filepath.Join(tempDir(t), "key"), "k")
	table := filepath.Join(tempDir(t), "unix") // a relative-name socket: said, never a reason to stop a model
	os.WriteFile(table, []byte("Num RefCount Protocol Flags Type St Inode Path\n0000: 2 0 10000 1 1 7 rel.sock\n"), 0o600)
	oldNU := netUnix
	defer func() { netUnix = oldNU }()
	netUnix = table
	active, missing, failed := verifyLinux(os.Getpid(), SandboxStatus{Kind: KindBwrap, Socket: true}, sandboxPlan{}, []string{visible})
	for _, n := range []string{"user", "mnt", "pid", "net"} {
		if !slices.Contains(failed, "own "+n+" namespace: not separate from the node's") {
			t.Errorf("%s namespace not reported: %v", n, failed)
		}
	}
	if !slices.ContainsFunc(failed, func(f string) bool { return strings.HasPrefix(f, "no new privileges") }) && os.Getenv("KN_NNP") == "" {
		t.Errorf("NoNewPrivs 0 not a gap: %v", failed)
	}
	if !slices.Contains(failed, visible+" is visible to llama-server") || slices.ContainsFunc(active, func(a string) bool { return strings.Contains(a, "namespace") }) {
		t.Errorf("active %v missing %v failed %v", active, missing, failed)
	}
	locked := filepath.Join(tempDir(t), "locked") // a walk that cannot finish fails the check, whoever owns the tree
	os.MkdirAll(filepath.Join(locked, "in"), 0o700)
	os.Chmod(filepath.Join(locked, "in"), 0)
	defer os.Chmod(filepath.Join(locked, "in"), 0o700)
	_, _, failed2 := verifyLinux(os.Getpid(), SandboxStatus{Kind: KindBwrap, Socket: true}, sandboxPlan{ReadDirs: []string{locked}}, nil)
	if os.Getuid() != 0 && !slices.ContainsFunc(failed2, func(f string) bool { return strings.Contains(f, "did not finish") }) {
		t.Errorf("an unfinished walk is not a failure: %v", failed2)
	}
	if !slices.ContainsFunc(missing, func(m string) bool { return strings.Contains(m, "relative name") }) ||
		slices.ContainsFunc(failed, func(f string) bool { return strings.Contains(f, "relative name") }) {
		t.Errorf("relative names: missing %v failed %v", missing, failed)
	}
	if !rootReadOnly("/proc/self/mountinfo") && !slices.ContainsFunc(failed, func(f string) bool { return strings.HasPrefix(f, "file system read-only") }) {
		t.Errorf("writable root not reported: %v", failed)
	}
}

// With "require" and no sandbox, the node does not start llama-server and does not retry; TCP mode still works
// for a build without unix socket support.
func TestServerSandboxRequireAndTCP(t *testing.T) {
	oldOS, oldTools, oldSock := sandboxGOOS, sandboxTools, socketCapable
	defer func() { sandboxGOOS, sandboxTools, socketCapable = oldOS, oldTools, oldSock }()
	sandboxTools = func(string) string { return "" }
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model, Sandbox: SandboxRequire}, filepath.Join(d, "state", PinFileName))
	waitState(t, s, StateError)
	if st := s.Status(); !strings.Contains(st.Error, `sandbox "require"`) || st.PID != 0 {
		t.Fatalf("%+v", st)
	}
	cancel()
	socketCapable = func(string) bool { return false }
	s, cancel = startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	waitState(t, s, StateLoaded)
	st := s.Status()
	if !strings.HasPrefix(st.URL, "http://127.0.0.1:") || st.Sandbox == nil || st.Sandbox.Kind != KindNone || st.Sandbox.Socket {
		t.Fatalf("%+v %+v", st, st.Sandbox)
	}
	if a := s.Chat(context.Background(), []byte(`{"messages":[{"role":"user","content":"hi"}]}`), 4, nil); a.Status != 200 {
		t.Fatalf("chat %d %s", a.Status, a.Body)
	}
}

// ---- the sandbox itself, with this test binary as the child ----

// sandboxProbeMain is the child of TestSandboxContainsChild: it tries what a compromised llama-server would, prints
// the results as one JSON line, then serves "ok" on its unix socket until it is stopped.
func sandboxProbeMain() {
	res := map[string]string{}
	try := func(name string, err error) {
		if err != nil {
			res[name] = "denied: " + err.Error()
		} else {
			res[name] = "ok"
		}
	}
	var sock string
	for i := 1; i+1 < len(os.Args); i += 2 {
		k, v := os.Args[i], os.Args[i+1]
		switch k {
		case "--read":
			_, err := os.ReadFile(v)
			try("read "+v, err)
		case "--list":
			_, err := os.ReadDir(v)
			try("list "+v, err)
		case "--write":
			err := os.WriteFile(filepath.Join(v, "probe.txt"), []byte("x"), 0o600)
			try("write "+v, err)
		case "--connect":
			c, err := net.DialTimeout("tcp", v, 3*time.Second)
			if err == nil {
				c.Close()
			}
			try("connect "+v, err)
		case "--exec":
			try("exec "+v, exec.Command(v).Run())
		case "--exec-copy": // a program written to a writable directory
			self, _ := os.ReadFile("/bin/echo")
			dst := filepath.Join(v, "copied")
			err := os.WriteFile(dst, self, 0o700)
			if err == nil {
				err = exec.Command(dst).Run()
			}
			try("exec-copy "+v, err)
		case "--host":
			sock = v
		case "--dial":
			c, err := net.DialTimeout("unix", v, 2*time.Second)
			if err == nil {
				c.Close()
			}
			try("dial "+v, err)
		case "--syscall":
			try("syscall "+v, probeSyscall(v))
		}
	}
	b, _ := json.Marshal(res)
	fmt.Println(string(b))
	if sock == "" {
		return
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Println(`{"listen":"` + err.Error() + `"}`)
		os.Exit(2)
	}
	go func() { time.Sleep(60 * time.Second); os.Exit(0) }()
	_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") }))
}

// nonLoopbackIP is an address of this machine that is not loopback ("" without one).
func nonLoopbackIP() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
			return n.IP.String()
		}
	}
	return ""
}

// The platform's sandbox (systemd or bwrap on Linux, sandbox-exec on macOS), when this machine has one: the child
// cannot read a planted file in a temporary HOME or list it, cannot write outside its own directories, cannot
// connect to a non-loopback or a loopback address and cannot start other programs, but can read its pinned file,
// write its own directory and serve on its unix socket.
func TestSandboxContainsChild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, _ = filepath.EvalSymlinks(exe)
	base := tempDir(t)
	if h, err := os.UserHomeDir(); err == nil && sandboxGOOS == "linux" && within(h, "/home") {
		// on Linux plant in the real home too: the home directories are what is hidden (not /tmp's private copy)
		if hb, err := os.MkdirTemp(h, ".kn-sbx-test-"); err == nil {
			base = hb
			defer os.RemoveAll(hb)
		}
	}
	base, _ = filepath.EvalSymlinks(base)
	home := filepath.Join(base, "home")
	for _, d := range []string{filepath.Join(home, ".ssh"), filepath.Join(base, "models")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secret := writeFile(t, filepath.Join(home, ".ssh", "id_test"), "secret")
	pinned := writeFile(t, filepath.Join(base, "models", "m.gguf"), "weights")
	writeFile(t, filepath.Join(base, "models", "other.txt"), "next to the model")
	own := filepath.Join(base, "state", "llama-run-m")
	outside := filepath.Join(base, "state")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(own, "llama.sock")
	if len(sock) > maxSocketPath {
		short, err := os.MkdirTemp("", "kn-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(short)
		short, _ = filepath.EvalSymlinks(short)
		own, sock = short, filepath.Join(short, "llama.sock")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	args := []string{"--read", pinned, "--read", secret, "--list", home, "--read", filepath.Join(base, "models", "other.txt"),
		"--write", own, "--write", outside, "--write", "/tmp", "--write", "/run", "--write", home, "--write", filepath.Dir(own),
		"--connect", ln.Addr().String(), "--host", sock}
	ip := nonLoopbackIP()
	if ip != "" {
		ln2, err := net.Listen("tcp", ip+":0")
		if err == nil {
			defer ln2.Close()
			args = append(args, "--connect", ln2.Addr().String())
		}
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		args = append(args, "--exec", sh)
	}
	if sandboxGOOS == "linux" {
		args = append(args, "--syscall", "unshare-user", "--syscall", "io_uring_setup", "--syscall", "socket-inet",
			"--syscall", "process_vm_readv", "--syscall", "clone-newnet")
		pt, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0) // a terminal of the host: never visible inside
		if err != nil {
			t.Fatalf("no pty to test with: %v", err)
		}
		defer pt.Close()
		if m, _ := filepath.Glob("/dev/pts/[0-9]*"); len(m) == 0 {
			t.Fatal("opening /dev/ptmx made no /dev/pts entry")
		}
	}
	args = append(args, "--exec-copy", own, "--write", "/dev/shm", "--list", "/dev", "--read", "/run/dbus/system_bus_socket",
		"--list", "/run")
	mode := SandboxRequire
	if _, err := userManager(context.Background()); err != nil && sandboxGOOS == "linux" {
		mode = SandboxAuto // "require" needs a memory cap of its own (a user manager); bwrap alone is still tested
	}
	s := New(Config{ID: "m", Sandbox: mode}, quiet())
	p := sandboxPlan{Bin: exe, Args: args, Dir: filepath.Dir(exe), ReadFiles: []string{pinned}, ReadDirs: []string{filepath.Dir(exe)},
		Write: []string{own}, Socket: sock, MemoryMB: 512, Devices: gpuDevices()}
	if sandboxGOOS == "linux" { // through the start helper (this test binary), as the node does
		p.Helper = exe
		p.Root, p.RootLinks = rootPaths(p, nil, protectedDirs([]string{outside}))
	}
	// paths a test machine planted (KINHERD_TEST_PLANTED: /run/media files, a nix-daemon socket, …): never reachable
	planted := strings.FieldsFunc(os.Getenv("KINHERD_TEST_PLANTED"), func(r rune) bool { return r == ',' })
	for _, f := range planted {
		p.Args = append(p.Args, "--read", f, "--dial", f)
	}
	env := append(childEnv(os.Environ()), "AIGW_SANDBOX_PROBE=1", "HOME="+home)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sb, err := s.sandbox(ctx, p, env, base)
	if err != nil {
		if sandboxGOOS == "darwin" && exists("/usr/bin/sandbox-exec") {
			t.Fatalf("sandbox-exec is there but not used: %v", err)
		}
		t.Skipf("no sandbox on this machine: %v", err)
	}
	defer sb.clean()
	if sb.status.Kind == KindNone {
		t.Skipf("no sandbox on this machine: %v", sb.status.Missing)
	}
	t.Logf("sandbox %s; active %v; missing %v", sb.status.Kind, sb.status.Active, sb.status.Missing)
	cmd := exec.CommandContext(ctx, sb.argv[0], sb.argv[1:]...)
	cmd.Env = launchEnv(sb, env)
	cmd.ExtraFiles = sb.files
	cmd.Dir = p.Dir
	var stderr strings.Builder
	var emu sync.Mutex
	cmd.Stderr = lockedWriter{&emu, &stderr}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sb.stop(cmd, sb.pid(cmd)); _ = cmd.Wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("no answer from the child: %v", err)
	}
	var res map[string]string
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("%q: %v", line, err)
	}
	t.Logf("child: %s", line)
	expect := func(key string, ok bool) {
		t.Helper()
		got, seen := res[key]
		switch {
		case !seen:
			t.Errorf("%s: not tried", key)
		case ok && got != "ok":
			t.Errorf("%s: %s, want ok", key, got)
		case !ok && got == "ok":
			t.Errorf("%s: allowed in the sandbox", key)
		}
	}
	expect("read "+pinned, true)
	expect("write "+own, true)
	expect("read "+secret, false)
	expect("list "+home, false)
	expect("read "+filepath.Join(base, "models", "other.txt"), false)
	expect("write "+outside, false)
	expect("write "+home, false)
	expect("write "+filepath.Dir(own), false) // a mount point's parent on a tmpfs
	expect("write /tmp", false)               // empty and read-only (systemd and bwrap), denied (macOS)
	if sandboxGOOS == "linux" {
		expect("write /run", false) // systemd: TemporaryFileSystem=/run:ro over MountAPIVFS's writable /run
	}
	expect("connect "+ln.Addr().String(), false)
	for k := range res {
		if strings.HasPrefix(k, "connect ") && !strings.Contains(k, "127.0.0.1") {
			expect(k, false)
		}
	}
	emu.Lock()
	helperSaid := stderr.String()
	emu.Unlock()
	landlock := strings.Contains(helperSaid, LandlockYes)
	t.Logf("start helper: %q", strings.TrimSpace(helperSaid))
	if sandboxGOOS == "linux" && !landlock && !strings.Contains(helperSaid, LandlockNo) {
		t.Errorf("the start helper did not run: %q", helperSaid)
	}
	for k := range res {
		if strings.HasPrefix(k, "exec ") && (sb.status.Kind == KindSandboxExec || landlock) { // only llama-server may run
			expect(k, false)
		}
	}
	for _, k := range []string{"unshare-user", "io_uring_setup", "process_vm_readv", "clone-newnet"} {
		if sandboxGOOS == "linux" {
			expect("syscall "+k, false)
		}
	}
	if sandboxGOOS == "linux" && sb.status.Socket {
		expect("syscall socket-inet", false)
	}
	for _, f := range planted {
		expect("read "+f, false)
		expect("dial "+f, false)
	}
	// no system sockets, no host /dev or /dev/shm
	expect("read /run/dbus/system_bus_socket", false)
	if sandboxGOOS == "linux" {
		expect("write /dev/shm", true) // its own
		if _, err := os.Stat("/dev/shm/probe.txt"); err == nil {
			os.Remove("/dev/shm/probe.txt")
			t.Error("the child wrote to the host's /dev/shm")
		}
	}
	if sandboxGOOS == "linux" { // the check of the running process finds everything in place
		pid := 0
		for i := 0; i < 40 && pid <= 0; i++ {
			if pid = sb.pid(cmd); pid <= 0 {
				time.Sleep(100 * time.Millisecond)
			}
		}
		active, missing, failed := verifyLinux(pid, sb.status, p, append(hiddenProbes([]string{secret, filepath.Join(base, "llm-m.env")}, []string{outside}, p), home))
		t.Logf("checked: active %v; missing %v", active, missing)
		// a socket a test machine planted where the root shows it (KINHERD_TEST_EXPECT_SOCKET, e.g. one in /usr/local
		// bound through a symlink): the check must find it
		if want := os.Getenv("KINHERD_TEST_EXPECT_SOCKET"); want != "" {
			if !slices.Contains(failed, want+" (a socket) is reachable by llama-server") {
				t.Errorf("the planted socket %s was not found: %v", want, failed)
			}
			failed = slices.DeleteFunc(failed, func(f string) bool { return f == want+" (a socket) is reachable by llama-server" })
		}
		if len(failed) > 0 {
			t.Errorf("the running sandbox is not complete: %v", failed)
		}
		for _, want := range []string{"own user namespace (checked)", "own mnt namespace (checked)", "own pid namespace (checked)",
			"no network: own network namespace (checked)", "file system read-only (checked)", "system call filter (checked)",
			"devices: only the API devices and the GPU nodes (checked)", "private /dev/shm (checked)", "no new privileges (checked)"} {
			if !slices.Contains(active, want) {
				t.Errorf("not confirmed: %s", want)
			}
		}
	}
	if sb.status.Kind == KindSystemd || sb.status.Kind == KindSandboxExec || landlock { // bwrap without Landlock: not noexec
		expect("exec-copy "+own, false)
	}
	if _, err := os.Stat(filepath.Join(outside, "probe.txt")); err == nil {
		t.Error("the child wrote outside its directories")
	}
	// the node reaches it on its unix socket
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	var body []byte
	for i := 0; i < 50; i++ {
		if r, err := c.Get("http://" + socketHost + "/"); err == nil {
			body, _ = io.ReadAll(r.Body)
			r.Body.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if string(body) != "ok" {
		t.Errorf("the socket did not answer: %q", body)
	}
	if pid := sb.pid(cmd); pid <= 0 {
		t.Errorf("the child's pid was not found")
	} else if _, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid)); sandboxGOOS == "linux" && err != nil {
		t.Errorf("the node cannot read the child's mapped files: %v", err)
	}
}

// nodeMain is the node that TestSandboxEndsWithTheNode kills: it goes without what machine says, prints llama-server's
// pid once the model in d is loaded, and waits.
func nodeMain(d, machine string) {
	testEnv = []string{"AIGW_SANDBOX_PROBE=1"} // the fake llama-server would end by itself
	exe, _ := os.Executable()
	c := Config{ID: "ends", Model: filepath.Join(d, "m.gguf"), Binary: exe}
	if strings.Contains(machine, "no sandbox") {
		c.Sandbox = SandboxOff
	}
	if strings.Contains(machine, "no user manager") {
		userManager = func(context.Context) (*manager, error) { return nil, errors.New("none here") }
	}
	s := New(c, quiet())
	s.PinFile, s.LoadPoll = filepath.Join(d, "state", PinFileName), 10*time.Millisecond
	s.SetActive(true)
	go s.Run(context.Background())
	for i := 0; i < 3000 && s.Status().State != StateLoaded; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	st := s.Status()
	profile, _ := os.ReadFile(fmt.Sprintf("/proc/%d/attr/current", st.EnginePID))
	fmt.Fprintf(os.Stderr, "%s: %s, sandbox %+v, AppArmor or SELinux %q, %s\n", machine, st.State, st.Sandbox, profile, st.Error)
	fmt.Println(st.EnginePID)
	time.Sleep(time.Minute)
}

// A node that is killed leaves no llama-server behind, with and without a sandbox and a user manager.
func TestSandboxEndsWithTheNode(t *testing.T) {
	if sandboxGOOS != "linux" {
		t.Skip("Linux: macOS has no parent-death signal")
	}
	for _, machine := range []string{"as it is", "no user manager", "no sandbox", "no sandbox, no user manager"} {
		t.Run(machine, func(t *testing.T) {
			d := tempDir(t)
			writeFile(t, filepath.Join(d, "m.gguf"), "weights")
			exe, _ := os.Executable()
			node := exec.Command(exe, machine)
			node.Env, node.Stderr = append(os.Environ(), "AIGW_TEST_NODE="+d), os.Stderr
			out, err := node.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := node.Start(); err != nil {
				t.Fatal(err)
			}
			pid := 0
			_, err = fmt.Fscan(out, &pid)
			_ = node.Process.Kill()
			_ = node.Wait()
			if err != nil || pid <= 0 {
				t.Fatalf("llama-server did not start: pid %d, %v", pid, err)
			}
			for end := time.Now().Add(12 * time.Second); runsExecutable(pid, exe); time.Sleep(50 * time.Millisecond) { // systemd kills it after 10 s
				if time.Now().After(end) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Fatal("llama-server outlived the node")
				}
			}
		})
	}
}

// On Linux llama-server is not in the node's process group: a Ctrl-C in the node's terminal is for the node, which
// stops it after its last answer. On macOS it is: launchd ends by that group what a dead node leaves.
func TestSandboxProcessGroup(t *testing.T) {
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "group", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	waitState(t, s, StateLoaded)
	group, err := syscall.Getpgid(s.Status().EnginePID)
	if err != nil {
		t.Fatal(err)
	}
	if shared := group == syscall.Getpgrp(); shared != (sandboxGOOS != "linux") {
		t.Errorf("in the node's process group: %v", shared)
	}
}

// End to end with a real llama-server (KINHERD_TEST_LLAMA_SERVER) and a GGUF (KINHERD_TEST_GGUF): it starts in
// the sandbox, on its unix socket, with the GPU when KINHERD_TEST_GPU=1, passes the mapped-file check and answers
// a chat through the node's Server.
func TestSandboxedLlamaServer(t *testing.T) {
	bin, model := os.Getenv("KINHERD_TEST_LLAMA_SERVER"), os.Getenv("KINHERD_TEST_GGUF")
	if bin == "" || model == "" {
		t.Skip("set KINHERD_TEST_LLAMA_SERVER and KINHERD_TEST_GGUF")
	}
	old := mappedFiles
	mappedFiles = systemMappedFiles
	defer func() { mappedFiles = old }()
	ngl := 0
	if os.Getenv("KINHERD_TEST_GPU") == "1" {
		ngl = 99
	}
	oldEnv := testEnv
	testEnv = append(slices.Clone(oldEnv), "LLAMA_ARG_LOG_VERBOSITY=4") // the backend's init lines name the GPU; the fake ignores it
	defer func() { testEnv = oldEnv }()
	d := tempDir(t)
	mode := SandboxRequire
	if _, err := userManager(context.Background()); err != nil && sandboxGOOS == "linux" {
		mode = SandboxAuto // "require" needs a memory cap of its own (a user manager): bwrap alone runs under auto
	}
	s := New(Config{ID: "tiny", Model: model, Binary: bin, GPULayers: &ngl, ContextSize: 256, Sandbox: mode, StartTimeoutSec: 120}, quiet())
	s.OtherOwner = ownJobs
	s.PinFile = filepath.Join(d, "state", PinFileName)
	s.LoadPoll = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	s.SetActive(true)
	for i := 0; i < 1200 && s.Status().State != StateLoaded && s.Status().State != StateError; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	st := s.Status()
	if st.State != StateLoaded {
		t.Fatalf("%+v %s", st, s.lastOutput())
	}
	t.Logf("status: backend %s url %s pid %d sandbox %+v", st.Backend, st.URL, st.PID, st.Sandbox)
	if st.Sandbox == nil || st.Sandbox.Kind == KindNone || !st.Sandbox.Socket || !strings.HasPrefix(st.URL, "unix:/") {
		t.Fatalf("not sandboxed on a socket: %+v", st.Sandbox)
	}
	if ngl > 0 && !strings.Contains(st.Backend, "metal") && !strings.Contains(st.Backend, "cuda") && !strings.Contains(st.Backend, "vulkan") {
		t.Errorf("backend %q: no GPU", st.Backend)
	}
	a := s.Chat(ctx, []byte(`{"messages":[{"role":"user","content":"hello"}],"max_tokens":8}`), 4, nil)
	if a.Status != 200 {
		t.Fatalf("chat %d %s", a.Status, a.Body)
	}
	t.Logf("chat: %s", a.Body)
}

// A systemd older than 257 (no PrivatePIDs=) is not used: the node falls back to bubblewrap or none and says why.
func TestSandboxOldSystemd(t *testing.T) {
	oldOS, oldTools, oldUM := sandboxGOOS, sandboxTools, userManager
	defer func() { sandboxGOOS, sandboxTools, userManager = oldOS, oldTools, oldUM }()
	sandboxGOOS = "linux"
	sandboxTools = func(n string) string {
		if n == "bwrap" {
			return ""
		}
		return "/usr/bin/" + n
	}
	userManager = func(context.Context) (*manager, error) {
		return &manager{run: "/usr/bin/systemd-run", ctl: "/usr/bin/systemctl", version: 255}, nil
	}
	p := testPlan()
	p.Helper = "/h/kinherd-node"
	sb, err := New(Config{ID: "m"}, quiet()).sandbox(context.Background(), p, nil, tempDir(t))
	if err != nil || sb.status.Kind != KindNone || !slices.ContainsFunc(sb.status.Missing, func(m string) bool { return strings.Contains(m, "255 is older than 257") }) {
		t.Fatalf("%+v %v", sb, err)
	}
	// still in a scope of its own, for the memory cap
	if sb.argv[0] != "/usr/bin/systemd-run" || !slices.Contains(sb.argv, "--scope") || !slices.Contains(sb.argv, "--property=MemoryMax=6144M") {
		t.Errorf("not in a scope: %v", sb.argv)
	}
	if !strings.Contains(strings.Join(sb.argv, " "), " /h/kinherd-node llm-exec --die-with-parent -- /opt/l/bin/llama-server ") {
		t.Errorf("does not end with the node: %v", sb.argv)
	}
	if _, err := New(Config{ID: "m", Sandbox: SandboxRequire}, quiet()).sandbox(context.Background(), p, nil, tempDir(t)); !isRefused(err) {
		t.Fatalf("require with systemd 255 and no bwrap: %v", err)
	}
}

// A model's service and scope are stopped by name before llama-server starts (left by a killed node) and after it has
// ended, and the service's start check uses a scope like the start itself.
func TestSandboxStopsUnits(t *testing.T) {
	oldOS, oldTools, oldUM := sandboxGOOS, sandboxTools, userManager
	defer func() { sandboxGOOS, sandboxTools, userManager = oldOS, oldTools, oldUM }()
	exe, _ := os.Executable()
	d, err := os.MkdirTemp(filepath.Dir(exe), "kn-units-") // where programs can run (not a noexec /tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	tool, calls := filepath.Join(d, "tool"), filepath.Join(d, "calls")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho \"$*\" >>'"+calls+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	sandboxGOOS = "linux"
	sandboxTools = func(n string) string {
		if n == "systemctl" {
			return tool
		}
		return "/usr/bin/" + n
	}
	userManager = func(context.Context) (*manager, error) { return &manager{run: tool, ctl: tool, version: 257}, nil }
	stops := func() (n int) {
		b, _ := os.ReadFile(calls)
		return strings.Count(string(b), "--user stop kinherd-llm-m.service kinherd-llm-m.scope\n")
	}
	for mode, kind := range map[string]string{SandboxOff: KindNone, SandboxAuto: KindSystemd} {
		os.Remove(calls)
		sb, err := New(Config{ID: "m", Sandbox: mode}, quiet()).sandbox(context.Background(), testPlan(), nil, d)
		if err != nil || sb.status.Kind != kind || !sb.scoped {
			t.Fatalf("%s: %+v %v", kind, sb, err)
		}
		if n := stops(); n != 1 {
			t.Errorf("%s: stopped %d times before the start", kind, n)
		}
		if b, _ := os.ReadFile(calls); kind == KindSystemd && !strings.Contains(string(b), "--scope --quiet --collect --unit=kinherd-llm-probe-m.scope -- "+tool+" --user ") {
			t.Errorf("the start check is not in a scope: %s", b)
		}
		sb.clean()
		if n := stops(); n != 2 {
			t.Errorf("%s: not stopped after the end (%d)", kind, n)
		}
	}
}

// With a user manager, llama-server without the systemd sandbox (here: sandbox off) runs in a scope of its own with
// the engine's memory cap, not in the node's cgroup.
func TestEngineScope(t *testing.T) {
	if sandboxGOOS != "linux" {
		t.Skip("Linux")
	}
	if _, err := userManager(context.Background()); err != nil {
		t.Skipf("no user manager: %v", err)
	}
	exe, _ := os.Executable()
	sock := filepath.Join(tempDir(t), "s.sock")
	s := New(Config{ID: "scopetest", Sandbox: SandboxOff}, quiet())
	p := sandboxPlan{Bin: exe, Args: []string{"--host", sock}, Dir: filepath.Dir(exe), MemoryMB: 300}
	sb, err := s.sandbox(context.Background(), p, nil, tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer sb.clean()
	cmd := exec.Command(sb.argv[0], sb.argv[1:]...)
	cmd.Env = launchEnv(sb, append(childEnv(os.Environ()), "AIGW_SANDBOX_PROBE=1")) // as process() does
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	var cg string
	for i := 0; i < 50; i++ {
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", cmd.Process.Pid))
		if cg = strings.TrimSpace(string(b)); strings.HasSuffix(cg, "/kinherd-llm-scopetest.scope") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.HasSuffix(cg, "/kinherd-llm-scopetest.scope") {
		t.Fatalf("cgroup %q", cg)
	}
	mx, _ := os.ReadFile(filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(cg, "0::"), "memory.max"))
	if strings.TrimSpace(string(mx)) != fmt.Sprint(300<<20) {
		t.Errorf("memory.max %q", mx)
	}
	if env, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", cmd.Process.Pid)); strings.Contains(string(env), "XDG_RUNTIME_DIR=") {
		t.Error("the user bus reached the engine")
	}
}

// The model never counts as loaded before the check of the running sandbox: with "require" a check that fails
// late (after the engine already answers /health) stops it without it ever being loaded; with "auto" it is loaded
// only once the check was recorded.
func TestLoadedOnlyAfterSandboxCheck(t *testing.T) {
	oldStart, oldChecks, oldVerify := startSandbox, checksRunning, verifyRunning
	defer func() { startSandbox, checksRunning, verifyRunning = oldStart, oldChecks, oldVerify }()
	startSandbox = func(s *Server, _ context.Context, p sandboxPlan, _ []string, _ string) (*sandboxed, error) {
		return &sandboxed{status: SandboxStatus{Mode: s.sandboxMode(), Kind: "test", Socket: p.Socket != ""}, argv: append([]string{p.Bin}, p.Args...),
			bin: p.Bin, clean: func() {}}, nil
	}
	checksRunning = func(*sandboxed) bool { return true }
	verifyRunning = func(int, SandboxStatus, sandboxPlan, []string) ([]string, []string, []string) {
		time.Sleep(30 * time.Millisecond) // the engine is up and healthy before this
		return nil, []string{"own pid namespace: not separate from the node's"}, []string{"own pid namespace: not separate from the node's"}
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	exe, _ := os.Executable()
	// the refusal and the loaded-files check end at about the same time: run it often enough to see either order
	for round := 0; round < 12; round++ {
		var logs strings.Builder
		var mu sync.Mutex
		s := New(Config{ID: "m", Model: model, Binary: exe, Sandbox: SandboxRequire}, slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil)))
		s.PinFile = filepath.Join(d, "state", PinFileName)
		s.LoadPoll, s.MaxBackoff = 10*time.Millisecond, 10*time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		s.SetActive(true)
		go func() { s.Run(ctx); close(done) }()
		waitState(t, s, StateError)
		cancel()
		<-done
		mu.Lock()
		l := logs.String()
		mu.Unlock()
		if strings.Contains(l, "chat model loaded") {
			t.Fatalf("round %d: loaded before the sandbox check refused it", round)
		}
		if st := s.Status(); !strings.Contains(st.Error, "not contained") {
			t.Fatalf("require: %+v", st)
		}
	}

	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	for i := 0; i < 400 && s.Status().State != StateLoaded; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	st := s.Status()
	if st.State != StateLoaded || st.Sandbox == nil || !st.Sandbox.Checked || !slices.Contains(st.Sandbox.Missing, "own pid namespace: not separate from the node's") {
		t.Fatalf("auto: %+v %+v", st, st.Sandbox)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// The node's own start path (process, with the node's real environment allowlist) runs llama-server in its
// scope when a user manager answers: systemd-run needs the user bus, which the allowlist drops.
func TestServerInScope(t *testing.T) {
	if sandboxGOOS != "linux" {
		t.Skip("Linux")
	}
	if _, err := userManager(context.Background()); err != nil {
		t.Skipf("no user manager: %v", err)
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "scoped", Model: model, Sandbox: SandboxOff}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	for i := 0; i < 500 && s.Status().State != StateLoaded && s.Status().State != StateError; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	st := s.Status()
	if st.State != StateLoaded {
		t.Fatalf("not loaded in a scope: %+v (%s)", st, s.lastOutput())
	}
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", st.PID))
	if !strings.Contains(string(b), "/kinherd-llm-scoped.scope") {
		t.Fatalf("not in its scope: %s", b)
	}
}

// The engine's default memory cap leaves the node's cap and 1 GB on the machine, between 512 and 6144 MB.
func TestDefaultEngineMB(t *testing.T) {
	for _, c := range []struct{ total, node, want int }{{65536, 512, 6144}, {8192, 512, 6144}, {6144, 1280, 3840}, {2048, 512, 512}, {0, 512, 6144}} {
		if got := defaultEngineMB(c.total, c.node); got != c.want {
			t.Errorf("total %d node %d: %d, want %d", c.total, c.node, got, c.want)
		}
	}
	if (Config{MemoryMaxMB: 900}).engineMemoryMB(512) != 900 {
		t.Error("memoryMaxMB ignored")
	}
}

// The node talks only to llama-server on its socket: not through a symlink, not to another process once
// llama-server's pid is known.
func TestDialEngine(t *testing.T) {
	d, err := os.MkdirTemp("", "kn-dial-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	sock := filepath.Join(d, "a.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() { // kept open: the peer is asked after the connection is made
		var open []net.Conn
		defer func() {
			for _, c := range open {
				c.Close()
			}
		}()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			open = append(open, c)
		}
	}()
	dl := &net.Dialer{Timeout: 2 * time.Second}
	ctx := context.Background()
	if _, err := dialEngine(ctx, dl, sock, nil, 0); err == nil { // the engine's process not known yet: no dial
		t.Fatal("dialled before llama-server's process was known")
	}
	dir, _ := os.Open(d)
	defer dir.Close()
	if c, err := dialEngine(ctx, dl, sock, dir, os.Getpid()); err != nil { // this process serves it
		t.Fatalf("own socket: %v", err)
	} else {
		c.Close()
	}
	if _, err := dialEngine(ctx, dl, sock, dir, os.Getpid()+100000); err == nil || !strings.Contains(err.Error(), "not llama-server") {
		t.Fatalf("another process: %v", err) // the same user is not enough
	}
	link := filepath.Join(d, "llama.sock")
	os.Symlink(sock, link)
	if _, err := dialEngine(ctx, dl, link, dir, os.Getpid()); err == nil {
		t.Fatal("a symlink was followed")
	}
	plain := writeFile(t, filepath.Join(d, "plain.sock"), "x")
	if _, err := dialEngine(ctx, dl, plain, dir, os.Getpid()); err == nil {
		t.Fatal("a regular file was dialled")
	}
}

// A recorded leftover whose start time does not match (a reused pid) is left alone.
func TestStopLeftoverReusedPID(t *testing.T) {
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	c := exec.Command(exe, "--host", filepath.Join(tempDir(t), "s.sock"))
	c.Env = append(os.Environ(), "AIGW_SANDBOX_PROBE=1")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { c.Process.Kill(); c.Wait() }()
	time.Sleep(100 * time.Millisecond)
	if startStamp(c.Process.Pid) == "" {
		t.Fatal("no start time")
	}
	base := tempDir(t)
	_ = WritePrivate(runFile(base, "m"), []byte(fmt.Sprintf("%d\n%s\n\n%s\n", c.Process.Pid, exe, "1@another-boot")))
	stopLeftover(base, "m", exe)
	time.Sleep(200 * time.Millisecond)
	if err := c.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatal("a process with another start time was stopped")
	}
}

// hiddenProbes looks for files in each of the node's directories, the hidden directories and /run, never on a
// path llama-server may see.
func TestHiddenProbes(t *testing.T) {
	d, _ := filepath.EvalSymlinks(tempDir(t))
	state, hide := filepath.Join(d, "state"), filepath.Join(d, "srv")
	os.MkdirAll(filepath.Join(state, "llama-run-m"), 0o700)
	os.MkdirAll(hide, 0o700)
	cfg := writeFile(t, filepath.Join(state, "config.json"), "{}")
	data := writeFile(t, filepath.Join(hide, "data.bin"), "x")
	shown := filepath.Join(hide, "drivers") // a sandboxReadPaths entry inside a hidden place: shown, not probed
	os.MkdirAll(shown, 0o700)
	p := sandboxPlan{Write: []string{filepath.Join(state, "llama-run-m")}, Root: []string{shown}}
	got := hiddenProbes(nil, []string{state, hide}, p)
	if slices.Contains(got, shown) {
		t.Errorf("a shown path is probed as hidden: %v", got)
	}
	if !slices.Contains(got, cfg) || slices.Contains(got, filepath.Join(state, "llama-run-m")) || (sandboxGOOS == "linux" && !slices.Contains(got, data)) {
		t.Errorf("%v", got)
	}
}

// When a directory that was shown whole gets other files, llama-server is restarted, and then shows only its
// pinned files.
func TestDedicatedDirChanges(t *testing.T) {
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	d, err := os.MkdirTemp(filepath.Dir(exe), "kn-dd-") // next to the test binary: a place programs can run from
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	bin := filepath.Join(d, "bin", "llama-server")
	os.MkdirAll(filepath.Dir(bin), 0o700)
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, b, 0o700); err != nil {
		t.Fatal(err)
	}
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s := New(Config{ID: "m", Model: model, Binary: bin}, quiet())
	s.PinFile = filepath.Join(d, "state", PinFileName)
	s.LoadPoll, s.MaxBackoff, s.PinRecheck = 10*time.Millisecond, 10*time.Millisecond, 50*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.SetActive(true)
	go func() { s.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitState(t, s, StateLoaded)
	writeFile(t, filepath.Join(d, "bin", "notes.txt"), "not llama.cpp's") // the directory is no longer dedicated
	for i := 0; i < 500 && s.Status().Restarts == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if s.Status().Restarts == 0 {
		t.Fatalf("not restarted: %+v", s.Status())
	}
	waitState(t, s, StateLoaded)
}

// "require" refuses bubblewrap that cannot forbid user namespaces (older than 0.8), and bubblewrap without a
// memory cap of its own (no user manager); "auto" uses them and says what is missing.
func TestRequireRefusesWeakBwrap(t *testing.T) {
	oldOS, oldTools, oldUM := sandboxGOOS, sandboxTools, userManager
	defer func() { sandboxGOOS, sandboxTools, userManager = oldOS, oldTools, oldUM }()
	sandboxGOOS = "linux"
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	d, err := os.MkdirTemp(filepath.Dir(exe), "kn-bw-") // where programs can run (not a noexec /tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	version := "0.6.2"
	fake := filepath.Join(d, "bwrap")
	write := func() {
		os.WriteFile(fake, []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then echo bubblewrap "+version+"; fi\nexit 0\n"), 0o700)
	}
	write()
	sandboxTools = func(n string) string {
		switch n {
		case "bwrap":
			return fake
		case "true":
			return "/usr/bin/true"
		}
		return ""
	}
	userManager = func(context.Context) (*manager, error) { return nil, errors.New("none here") }
	p := testPlan()
	if _, err := New(Config{ID: "m", Sandbox: SandboxRequire}, quiet()).sandbox(context.Background(), p, nil, d); !isRefused(err) || !strings.Contains(err.Error(), "0.8") {
		t.Fatalf("bwrap 0.6 under require: %v", err)
	}
	sb, err := New(Config{ID: "m"}, quiet()).sandbox(context.Background(), p, nil, d)
	if err != nil || sb.status.Kind != KindBwrap || !slices.ContainsFunc(sb.status.Missing, func(m string) bool { return strings.HasPrefix(m, "new user namespaces") }) {
		t.Fatalf("bwrap 0.6 under auto: %+v %v", sb, err)
	}
	sb.clean()
	version = "0.9.0"
	write()
	want := "memory cap"
	if runtime.GOOS != "linux" { // no system call filter for bwrap built for another system
		want = "system call filter"
	}
	if _, err := New(Config{ID: "m", Sandbox: SandboxRequire}, quiet()).sandbox(context.Background(), p, nil, d); !isRefused(err) || !strings.Contains(err.Error(), want) {
		t.Fatalf("bwrap without a user manager under require: %v", err)
	}
}

// A check of the sandbox that fails once (here: a signal ends its program) is made again before "auto" runs
// llama-server without one and before "require" refuses it until the node restarts.
func TestSandboxCheckFailsOnce(t *testing.T) {
	oldOS, oldTools, oldUM := sandboxGOOS, sandboxTools, userManager
	defer func() { sandboxGOOS, sandboxTools, userManager = oldOS, oldTools, oldUM }()
	userManager = func(context.Context) (*manager, error) { return nil, errors.New("none here") }
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	for _, c := range []struct{ goos, mode, kind string }{{"linux", SandboxAuto, KindBwrap}, {"darwin", SandboxAuto, KindSandboxExec}, {"darwin", SandboxRequire, KindSandboxExec}} {
		sandboxGOOS = c.goos
		for cuts := range 3 {
			d, err := os.MkdirTemp(filepath.Dir(exe), "kn-once-") // where programs can run (not a noexec /tmp)
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(d)
			runs, fake := filepath.Join(d, "runs"), filepath.Join(d, "tool")
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo bubblewrap 0.9.0; exit 0; fi\n"+
				"echo x >>'%s'\nif [ $(wc -l <'%s') -le %d ]; then kill -TERM $$; fi\nexit 0\n", runs, runs, cuts)
			if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			sandboxTools = func(n string) string {
				return map[string]string{"bwrap": fake, "sandbox-exec": fake, "true": "/usr/bin/true"}[n]
			}
			sb, err := New(Config{ID: "m", Sandbox: c.mode}, quiet()).sandbox(context.Background(), testPlan(), nil, d)
			switch {
			case cuts == 2 && c.mode == SandboxRequire:
				if !isRefused(err) {
					t.Errorf("%+v, no check works: %+v %v", c, sb, err)
				}
			case err != nil || cuts < 2 && sb.status.Kind != c.kind || cuts == 2 && sb.status.Kind != KindNone:
				t.Fatalf("%+v, %d checks cut off: %+v %v", c, cuts, sb, err)
			default:
				sb.clean()
			}
			if b, _ := os.ReadFile(runs); strings.Count(string(b), "x") != min(cuts+1, 2) {
				t.Errorf("%+v, %d checks cut off: checked %d times", c, cuts, strings.Count(string(b), "x"))
			}
		}
	}
}

// socketsReachable lists the host's path sockets (from /proc/net/unix) that exist as sockets under the engine's
// root, but not its own, and counts abstract ones.
func TestSocketsReachable(t *testing.T) {
	root, err := os.MkdirTemp("", "kn-sv-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	for _, d := range []string{"nix/var/nix/daemon-socket", "run", "var/lib/incus"} {
		os.MkdirAll(filepath.Join(root, d), 0o700)
	}
	for _, f := range []string{"nix/var/nix/daemon-socket/socket", "run/own.sock"} {
		l, err := net.Listen("unix", filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
	}
	writeFile(t, filepath.Join(root, "var/lib/incus/unix.socket"), "a file, not a socket")
	table := filepath.Join(root, "net-unix")
	os.WriteFile(table, []byte("Num       RefCount Protocol Flags    Type St Inode Path\n"+
		"0000: 00000002 00000000 00010000 0001 01 1 /nix/var/nix/daemon-socket/socket\n"+
		"0000: 00000002 00000000 00010000 0001 01 2 /run/own.sock\n"+
		"0000: 00000002 00000000 00010000 0001 01 3 /var/lib/incus/unix.socket\n"+
		"0000: 00000002 00000000 00010000 0001 01 4 /run/not-there.sock\n"+
		"0000: 00000002 00000000 00010000 0001 01 5 @/tmp/.X11-unix/X0\n"+
		"0000: 00000003 00000000 00000000 0001 03 6\n"), 0o600)
	old := netUnix
	defer func() { netUnix = old }()
	netUnix = table
	got, abstract, relative := socketsReachable(root, "/run/own.sock")
	if !slices.Equal(got, []string{"/nix/var/nix/daemon-socket/socket"}) || abstract != 1 || relative != 0 {
		t.Fatalf("%v %d %d", got, abstract, relative)
	}
	os.WriteFile(table, []byte("Num RefCount Protocol Flags Type St Inode Path\n0000: 2 0 10000 1 1 7 relative.sock\n"), 0o600)
	if _, _, relative := socketsReachable(root, ""); relative != 1 {
		t.Fatal("a relative name is not counted")
	}
	// socket files the list does not name (bound in another network namespace, renamed): the walk finds them
	found, unfinished := socketFiles(root, "/run/own.sock", []string{"/nix", "/var", "/missing"})
	if len(unfinished) != 0 || !slices.Equal(found, []string{"/nix/var/nix/daemon-socket/socket"}) {
		t.Fatalf("walk %v %v", found, unfinished)
	}
	locked := filepath.Join(root, "var", "locked")
	os.Mkdir(locked, 0o000)
	defer os.Chmod(locked, 0o700)
	if _, unfinished := socketFiles(root, "", []string{"/var"}); len(unfinished) == 0 && os.Getuid() != 0 {
		t.Fatal("an unreadable directory counts as walked")
	}

}

// The allow-list root: the fixed system paths, the loader's directories of the pinned ELF files, sandboxReadPaths;
// a merged /lib as its symlink; nothing inside another entry; never /home, /var, /run, /etc as a whole.
func TestRootPaths(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux")
	}
	exe, _ := os.Executable()
	extra := tempDir(t)
	binds, links := rootPaths(sandboxPlan{Bin: exe}, []string{extra, "/nonexistent-kn"}, nil)
	if !slices.Contains(binds, "/usr") || !slices.Contains(binds, extra) || slices.Contains(binds, "/nonexistent-kn") {
		t.Errorf("binds %v", binds)
	}
	for _, b := range binds {
		for _, bad := range []string{"/home", "/var", "/run", "/etc", "/", "/root", "/nix", "/mnt", "/media"} {
			if b == bad {
				t.Errorf("%s bound whole", b)
			}
		}
		if strings.HasPrefix(b, "/etc/") && !slices.Contains(rootEtc, b) {
			t.Errorf("%s from /etc", b)
		}
	}
	for _, l := range links {
		if fi, err := os.Lstat(l[0]); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%v is not a symlink", l)
		}
	}
	if (Config{ID: "m", Model: "/m.gguf", SandboxReadPaths: []string{"rel/x"}}).Check() == nil ||
		(Config{ID: "m", Model: "/m.gguf", SandboxReadPaths: []string{"/"}}).Check() == nil ||
		(Config{ID: "m", Model: "/m.gguf", SandboxReadPaths: []string{"/opt/x"}}).Check() != nil {
		t.Error("sandboxReadPaths check")
	}
}

// GPU nodes: render and compute nodes, nvidia-caps files; not nvidia-modeset, nvidia-uvm-tools or directories.
func TestKeepGPU(t *testing.T) {
	d := tempDir(t)
	for _, n := range []string{"renderD128", "nvidia0", "nvidia-modeset", "nvidia-uvm", "nvidia-uvm-tools", "cap1"} {
		writeFile(t, filepath.Join(d, n), "")
	}
	os.Mkdir(filepath.Join(d, "nvidia-caps"), 0o700)
	var in []string
	for _, n := range []string{"renderD128", "nvidia0", "nvidia-modeset", "nvidia-uvm", "nvidia-uvm-tools", "cap1", "nvidia-caps", "gone"} {
		in = append(in, filepath.Join(d, n))
	}
	var got []string
	for _, g := range keepGPU(in) {
		got = append(got, filepath.Base(g))
	}
	if strings.Join(got, " ") != "renderD128 nvidia0 nvidia-uvm cap1" {
		t.Errorf("%v", got)
	}
}

// Through the real start path, a llama-server that no unit or scope holds is recorded in llm-<id>.run (pid, the
// pinned binary, its start time), so the next start can stop it after a killed node.
func TestServerWritesRunFile(t *testing.T) {
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	waitState(t, s, StateLoaded)
	st := s.Status()
	b, err := os.ReadFile(runFile(filepath.Join(d, "state"), "m"))
	if st.Sandbox != nil && (st.Sandbox.Kind == KindSystemd || slices.ContainsFunc(st.Sandbox.Active, func(a string) bool { return strings.Contains(a, "own scope") })) {
		if err == nil {
			t.Fatalf("a unit or scope's engine recorded: %s", b)
		}
		t.Skip("held by a unit or scope: stopped by name")
	}
	if err != nil {
		t.Fatalf("no run file (%+v): %v", st.Sandbox, err)
	}
	l := strings.Split(string(b), "\n")
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	if l[0] != fmt.Sprint(st.PID) || l[1] != exe || l[3] == "" || l[3] != startStamp(st.PID) {
		t.Fatalf("run file %q for pid %d", b, st.PID)
	}
}

// Loader files outside /usr and /lib* are bound one by one, a llama.cpp-only directory whole, but never one in or
// above a home or node directory; files in /usr are the fixed root's.
func TestLoaderBinds(t *testing.T) {
	d, _ := filepath.EvalSymlinks(tempDir(t))
	mixed, only, home := filepath.Join(d, "mixed"), filepath.Join(d, "only"), filepath.Join(d, "home")
	for _, x := range []string{mixed, only, home} {
		os.MkdirAll(x, 0o700)
	}
	lib := writeFile(t, filepath.Join(mixed, "libfoo.so.1"), "x")
	writeFile(t, filepath.Join(mixed, "notes.txt"), "x")
	gl := writeFile(t, filepath.Join(only, "libggml-cpu.so"), "x")
	hl := writeFile(t, filepath.Join(home, "libllama.so"), "x")
	got := loaderBinds([]string{lib, gl, hl, "/usr/lib/libc.so.6", "/usr/local/cuda/lib64/libcudart.so.12"}, []string{home})
	if !slices.Equal(got, []string{lib, only, hl, "/usr/local/cuda/lib64/libcudart.so.12"}) { // /usr/local is empty: its files one by one
		t.Fatalf("%v", got)
	}
}

// sandboxReadPaths: real, existing paths away from /dev, /run, /tmp, home and node directories, with sane
// permissions.
func TestCheckReadPaths(t *testing.T) {
	d, _ := filepath.EvalSymlinks(tempDir(t))
	if within(d, "/tmp") { // the test's own directories may be in /tmp: refuse a stand-in instead
		old := readPathsDenied
		defer func() { readPathsDenied = old }()
		readPathsDenied = slices.DeleteFunc(slices.Clone(old), func(x string) bool { return x == "/tmp" })
		readPathsDenied = append(readPathsDenied, "/var/log")
	}
	ok := filepath.Join(d, "drivers")
	os.MkdirAll(ok, 0o755)
	link := filepath.Join(d, "link")
	os.Symlink(ok, link)
	node := filepath.Join(d, "node")
	os.MkdirAll(filepath.Join(node, "state"), 0o700)
	if err := checkReadPaths([]string{ok}, []string{filepath.Join(node, "state")}); err != nil {
		t.Fatalf("ok path: %v", err)
	}
	for _, bad := range []string{link, filepath.Join(d, "missing"), "/dev", "/proc", node, filepath.Join(node, "state")} {
		if err := checkReadPaths([]string{bad}, []string{filepath.Join(node, "state")}); !isRefused(err) {
			t.Errorf("%s accepted: %v", bad, err)
		}
	}
	open := filepath.Join(d, "open")
	os.MkdirAll(open, 0o777)
	os.Chmod(open, 0o777)
	if err := checkReadPaths([]string{open}, nil); !isRefused(err) {
		t.Errorf("a directory others may write accepted: %v", err)
	}
	group := filepath.Join(d, "group")
	os.MkdirAll(filepath.Join(group, "x"), 0o755)
	os.Chmod(group, 0o775)
	if err := checkReadPaths([]string{filepath.Join(group, "x")}, nil); !isRefused(err) {
		t.Errorf("below a group-writable directory accepted: %v", err)
	}
	alias := filepath.Join(d, "alias") // the node's directory under another name (a bind mount, here a symlink)
	os.Symlink(ok, alias)
	if err := checkReadPaths([]string{ok}, []string{alias}); !isRefused(err) {
		t.Errorf("an alias of a protected directory accepted: %v", err)
	}
}

// The root's top-level names: the allow-list's, its own paths', and the API file systems'.
func TestRootEntries(t *testing.T) {
	e := rootEntries(testPlan())
	for _, want := range []string{"usr", "lib", "etc", "opt", "data", "st", "proc", "sys", "dev", "tmp"} {
		if !e[want] {
			t.Errorf("%s not expected", want)
		}
	}
	for _, bad := range []string{"home", "root", "nix", "mnt", "media", "srv"} {
		if e[bad] {
			t.Errorf("%s expected", bad)
		}
	}
}

// rootReadOnly needs / read-only, and /tmp, /run, /var/tmp too when they are mounts of their own.
func TestRootReadOnly(t *testing.T) {
	f := filepath.Join(tempDir(t), "mountinfo")
	line := func(point, opts string) string { return "1 0 0:1 / " + point + " " + opts + " - tmpfs tmpfs rw\n" }
	os.WriteFile(f, []byte(line("/", "ro,nosuid")+line("/tmp", "ro")), 0o600)
	if !rootReadOnly(f) {
		t.Error("read-only / and /tmp")
	}
	os.WriteFile(f, []byte(line("/", "ro")+line("/tmp", "rw,nosuid")), 0o600)
	if rootReadOnly(f) {
		t.Error("a writable /tmp passed")
	}
	os.WriteFile(f, []byte(line("/", "rw")), 0o600)
	if rootReadOnly(f) {
		t.Error("a writable / passed")
	}
}

// A model that is owner-only: no sandbox, a shared network namespace on Linux, gaps found, or not checked yet.
func TestOwnerOnly(t *testing.T) {
	old := sandboxGOOS
	defer func() { sandboxGOOS = old }()
	sandboxGOOS = "linux"
	s := New(Config{ID: "m"}, quiet())
	for _, c := range []struct {
		sb   *SandboxStatus
		want string
	}{
		{nil, "not started"},
		{&SandboxStatus{Kind: KindNone}, "without a sandbox"},
		{&SandboxStatus{Kind: KindBwrap, Checked: true}, "shares the host's network"},
		{&SandboxStatus{Kind: KindSystemd, Socket: true, Checked: true, Failed: []string{"x"}}, "found gaps: x"},
		{&SandboxStatus{Kind: KindSystemd, Socket: true}, "not checked"},
		{&SandboxStatus{Kind: KindSystemd, Socket: true, Checked: true}, ""},
	} {
		s.sbox = c.sb
		if got := s.ownerOnlyLocked(); (c.want == "" && got != "") || !strings.Contains(got, c.want) {
			t.Errorf("%+v: %q, want %q", c.sb, got, c.want)
		}
	}
	sandboxGOOS = "darwin"
	s.sbox = &SandboxStatus{Kind: KindSandboxExec, Socket: true}
	if got := s.ownerOnlyLocked(); got != "" {
		t.Errorf("macOS sandbox-exec: %q", got)
	}
	if got := New(Config{ID: "u", URL: "http://127.0.0.1:1"}, quiet()).ownerOnlyLocked(); got != "" {
		t.Errorf("url: %q", got) // not started by the node; the hub offers it to its owner only anyway
	}
}

// The refusal happens in Chat, once the request holds a slot, for the engine running then: an unsandboxed model
// refuses other owners (and unknown ones), serves its owner; a request admitted for an engine that was replaced
// is not dialled to the new one.
func TestChatOwnerOnly(t *testing.T) {
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	type ownerKey struct{}
	s, cancel := startFake(t, Config{ID: "m", Model: model, Sandbox: SandboxOff}, filepath.Join(d, "state", PinFileName), func(s *Server) {
		s.OtherOwner = func(ctx context.Context) (bool, bool) { v, ok := ctx.Value(ownerKey{}).(bool); return v, ok }
	})
	defer cancel()
	waitState(t, s, StateLoaded)
	body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
	for _, ctx := range []context.Context{context.WithValue(context.Background(), ownerKey{}, true), context.Background()} {
		if a := s.Chat(ctx, body, 4, nil); a.Status != 503 || !strings.Contains(string(a.Body), "not available right now") {
			t.Fatalf("other owner: %d %s", a.Status, a.Body)
		}
	}
	if a := s.Chat(context.Background(), body, 4, nil); strings.Contains(string(a.Body), "sandbox") || string(a.Body) != string(s.notAvailable().Body) ||
		a.RetryAfter != s.notAvailable().RetryAfter {
		t.Fatalf("the reason reached another owner: %s", a.Body) // generic text; details in the log and status
	}
	if a := s.Chat(context.WithValue(context.Background(), ownerKey{}, false), body, 4, nil); a.Status != 200 {
		t.Fatalf("owner: %d %s", a.Status, a.Body)
	}
	if st := s.Status(); !strings.Contains(st.OwnerOnly, "without a sandbox") {
		t.Fatalf("status %q", st.OwnerOnly)
	}
	s.mu.Lock()
	gen := s.gen
	s.mu.Unlock()
	req, _ := http.NewRequestWithContext(context.WithValue(context.Background(), engineGen{}, gen-1), http.MethodGet, fakeBase(s.Status().URL)+"/health", nil)
	if _, err := s.client.Do(req); err == nil || !strings.Contains(err.Error(), "restarted") {
		t.Fatalf("an old engine's request was dialled: %v", err)
	}
}

// A kept leftover record has its own name: the next start's record does not overwrite it, and the warning stays
// while that process runs.
func TestKeptLeftoverRecord(t *testing.T) {
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	c := exec.Command(exe, "--host", filepath.Join(tempDir(t), "s.sock"))
	c.Env = append(os.Environ(), "AIGW_SANDBOX_PROBE=1")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { c.Process.Kill(); c.Wait() }()
	time.Sleep(100 * time.Millisecond)
	base := tempDir(t)
	writeRunFile(base, "m", c.Process.Pid, exe, "")
	if w := stopLeftover(base, "m", "/usr/bin/true"); !strings.Contains(w, "still runs") || !exists(keptFile(base, "m")) || exists(runFile(base, "m")) {
		t.Fatalf("not kept apart: %q", w)
	}
	writeRunFile(base, "m", 999999, "/usr/bin/true", "") // this start's own record
	if w := stopLeftover(base, "m", "/usr/bin/true"); !strings.Contains(w, "still runs") || !exists(keptFile(base, "m")) {
		t.Fatalf("kept record lost: %q", w)
	}
	c.Process.Kill()
	c.Wait()
	if w := stopLeftover(base, "m", "/usr/bin/true"); w != "" || exists(keptFile(base, "m")) {
		t.Fatalf("a gone process still kept: %q", w)
	}
}

// ownJobs counts every job as the owner's (the tests' own requests).
func ownJobs(context.Context) (bool, bool) { return false, true }

// Directories of the root bound whole as llama.cpp-only are rechecked; the fixed, /etc and sandboxReadPaths
// entries are not.
func TestWholeLoaderDirs(t *testing.T) {
	d := tempDir(t)
	p := sandboxPlan{Root: []string{"/usr", "/etc/ld.so.cache", d, "/opt/extra"}}
	if got := wholeLoaderDirs(p, []string{"/opt/extra"}); !slices.Equal(got, []string{d}) {
		t.Fatalf("%v", got)
	}
}

func fakeSandbox(s *Server, _ context.Context, p sandboxPlan, _ []string, _ string) (*sandboxed, error) {
	return &sandboxed{status: SandboxStatus{Mode: s.sandboxMode(), Kind: "test", Socket: p.Socket != ""}, argv: append([]string{p.Bin}, p.Args...),
		bin: p.Bin, clean: func() {}}, nil
}

// A check that does not answer in time is a gap ("require" refuses, "auto" serves the owner only); every dial,
// TCP too, carries the engine generation.
func TestCheckDeadlineAndTCPGeneration(t *testing.T) {
	oldStart, oldChecks, oldVerify, oldTimeout, oldSock := startSandbox, checksRunning, verifyRunning, checkTimeout, socketCapable
	defer func() {
		startSandbox, checksRunning, verifyRunning, checkTimeout, socketCapable = oldStart, oldChecks, oldVerify, oldTimeout, oldSock
	}()
	startSandbox, checksRunning, checkTimeout = fakeSandbox, func(*sandboxed) bool { return true }, 200*time.Millisecond
	hang := make(chan struct{})
	defer close(hang)
	verifyRunning = func(int, SandboxStatus, sandboxPlan, []string) ([]string, []string, []string) {
		<-hang // a hung file system
		return nil, nil, nil
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model, Sandbox: SandboxRequire}, filepath.Join(d, "state", PinFileName))
	waitState(t, s, StateError)
	if st := s.Status(); !strings.Contains(st.Error, "did not finish within") {
		t.Fatalf("require with a hung check: %+v", st)
	}
	cancel()
	s, cancel = startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	waitState(t, s, StateLoaded)
	if st := s.Status(); !strings.Contains(st.OwnerOnly, "did not finish") && !strings.Contains(st.OwnerOnly, "still pending") {
		t.Fatalf("auto with a hung check: %q", st.OwnerOnly)
	}
	socketCapable = func(string) bool { return false }
	s2, cancel2 := startFake(t, Config{ID: "t", Model: model, Sandbox: SandboxOff}, filepath.Join(d, "state2", PinFileName))
	defer cancel2()
	waitState(t, s2, StateLoaded)
	s2.mu.Lock()
	gen := s2.gen
	s2.mu.Unlock()
	req, _ := http.NewRequestWithContext(context.WithValue(context.Background(), engineGen{}, gen-1), http.MethodGet, s2.Status().URL+"/health", nil)
	if _, err := s2.client.Do(req); err == nil || !strings.Contains(err.Error(), "restarted") {
		t.Fatalf("TCP: an old engine's request was dialled: %v", err)
	}
}

// A check that finishes after a later engine started does not overwrite that engine's status.
func TestLateCheckDropped(t *testing.T) {
	oldStart, oldChecks, oldVerify := startSandbox, checksRunning, verifyRunning
	defer func() { startSandbox, checksRunning, verifyRunning = oldStart, oldChecks, oldVerify }()
	startSandbox, checksRunning = fakeSandbox, func(*sandboxed) bool { return true }
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	verifyRunning = func(int, SandboxStatus, sandboxPlan, []string) ([]string, []string, []string) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return []string{"late (checked)"}, nil, nil
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	select { // the check starts only once llama-server has: a start that fails never gets here
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatalf("the check did not start: %+v", s.Status())
	}
	sentinel := &SandboxStatus{Kind: KindNone, Mode: "later engine"}
	s.mu.Lock()
	s.gen++ // a later engine has started meanwhile
	s.sbox = sentinel
	s.mu.Unlock()
	close(release)
	time.Sleep(200 * time.Millisecond)
	s.mu.Lock()
	got := s.sbox
	s.mu.Unlock()
	if got != sentinel {
		t.Fatalf("a late check overwrote a later engine's status: %+v", got)
	}
}

// A loader file in /usr/local (CUDA's libcudart) stays in the allow-list next to /usr, and is bound after the empty
// /usr/local: bwrap after its tmpfs, systemd below its TemporaryFileSystem= (systemd mounts deeper paths later).
func TestUsrLocalLoaderFile(t *testing.T) {
	lib := "/usr/local/cuda/lib64/libcudart.so.12"
	root := outermost([]string{"/usr/lib/x86_64-linux-gnu/libc.so.6", "/usr", lib, "/usr/local/cuda/lib64/libcudart.so.12", "/etc/ld.so.cache"})
	if !slices.Equal(root, []string{"/etc/ld.so.cache", "/usr", lib}) {
		t.Fatalf("%v", root)
	}
	oldLocal := localDir
	defer func() { localDir = oldLocal }()
	localDir = func() bool { return true }
	p := testPlan()
	p.Root = root
	a := strings.Join(bwrapArgv(p), " ")
	if i, j := strings.Index(a, "--tmpfs /usr/local"), strings.Index(a, "--ro-bind "+lib+" "+lib); i < 0 || j < i {
		t.Fatalf("not bound after the tmpfs: %s", a)
	}
	props, _, _ := systemdProps(p, 257)
	var tmp, ro string
	for _, x := range props {
		if strings.HasPrefix(x, "TemporaryFileSystem=/dev/pts") {
			tmp = x
		}
		if strings.HasPrefix(x, "BindReadOnlyPaths=") {
			ro = x
		}
	}
	if !strings.Contains(tmp, "/usr/local:ro") || !strings.Contains(ro, lib) {
		t.Fatalf("systemd: %q %q", tmp, ro)
	}
	localDir = func() bool { return false } // no /usr/local on this machine: no tmpfs for it
	props, _, _ = systemdProps(p, 257)
	for _, x := range props {
		if strings.Contains(x, "/usr/local:ro") {
			t.Fatalf("a tmpfs for a missing /usr/local: %s", x)
		}
	}
}

// /usr/local in llama-server's root holds the bound loader files and the directories on their way, nothing else.
func TestUsrLocalExtra(t *testing.T) {
	root := tempDir(t)
	for _, d := range []string{"usr/local/cuda/lib64", "usr/local/bin", "usr/local/lib"} {
		os.MkdirAll(filepath.Join(root, d), 0o700)
	}
	for _, f := range []string{"usr/local/cuda/lib64/libcudart.so.12", "usr/local/bin/llama-server", "usr/local/bin/kinherd-node",
		"usr/local/lib/libggml-cuda.so"} {
		writeFile(t, filepath.Join(root, f), "x")
	}
	// a llama-server installed by cmake in /usr/local/bin, its plugin in /usr/local/lib, the helper next to it
	p := sandboxPlan{Bin: "/usr/local/bin/llama-server", Helper: "/usr/local/bin/kinherd-node", Dir: "/usr/local/bin",
		ReadFiles: []string{"/usr/local/bin/llama-server", "/usr/local/bin/kinherd-node", "/usr/local/lib/libggml-cuda.so"},
		Root:      []string{"/usr", "/usr/local/cuda/lib64/libcudart.so.12"}}
	if got, err := usrLocalExtra(root, boundPaths(p)); len(got) != 0 || err != nil {
		t.Fatalf("%v %v", got, err)
	}
	writeFile(t, filepath.Join(root, "usr/local/cuda/lib64/libother.so"), "x")
	os.MkdirAll(filepath.Join(root, "usr/local/share"), 0o700)
	if got, _ := usrLocalExtra(root, boundPaths(p)); !slices.Equal(got, []string{"/usr/local/cuda/lib64/libother.so", "/usr/local/share"}) {
		t.Fatalf("%v", got)
	}
	locked := filepath.Join(root, "usr/local/lib/locked") // unreadable: a gap, not a pass
	os.MkdirAll(locked, 0o700)
	p.ReadDirs = []string{"/usr/local/lib/locked"}
	os.Chmod(locked, 0)
	defer os.Chmod(locked, 0o700)
	os.Chmod(filepath.Join(root, "usr/local/cuda/lib64"), 0)
	defer os.Chmod(filepath.Join(root, "usr/local/cuda/lib64"), 0o700)
	if _, err := usrLocalExtra(root, boundPaths(p)); err == nil && os.Getuid() != 0 {
		t.Fatal("an unreadable /usr/local part passed")
	}
}

// Mount points inside a path are found (sandboxReadPaths refuses them).
func TestMountPointsBelow(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux")
	}
	if m, _ := mountPointsBelow("/"); !slices.Contains(m, "/proc") {
		t.Fatalf("%v", m)
	}
	if m, _ := mountPointsBelow("/proc/self/fd"); len(m) != 0 {
		t.Fatalf("%v", m)
	}
}

// Checks are single-flight per model: while one hangs (a hung file system) no other starts, the model serves its
// owner only, and under "auto" llama-server is not restarted (no restart loop, no thread per restart).
func TestHungChecksOwnerOnly(t *testing.T) {
	oldStart, oldChecks, oldVerify, oldTimeout := startSandbox, checksRunning, verifyRunning, checkTimeout
	defer func() {
		startSandbox, checksRunning, verifyRunning, checkTimeout = oldStart, oldChecks, oldVerify, oldTimeout
	}()
	startSandbox, checksRunning, checkTimeout = fakeSandbox, func(*sandboxed) bool { return true }, 50*time.Millisecond
	hang := make(chan struct{})
	defer close(hang)
	var calls atomic.Int32
	verifyRunning = func(int, SandboxStatus, sandboxPlan, []string) ([]string, []string, []string) {
		calls.Add(1)
		<-hang
		return nil, nil, nil
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName), fastRecheck)
	defer cancel()
	waitState(t, s, StateLoaded)
	time.Sleep(time.Second) // many pin ticks
	st := s.Status()
	if st.Restarts != 0 || st.State != StateLoaded || !strings.Contains(st.OwnerOnly, "pending") && !strings.Contains(st.OwnerOnly, "did not finish") {
		t.Fatalf("%+v", st)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d checks started while one hung", n)
	}
}

// A start whose planning hangs (a hung mount under sandboxReadPaths) is refused after the deadline, and a node
// stop during it returns at once.
func TestPlanDeadlineAndCancel(t *testing.T) {
	oldHook, oldPlan := planHook, planTimeout
	defer func() { planHook, planTimeout = oldHook, oldPlan }()
	hang := make(chan struct{})
	defer close(hang)
	planHook, planTimeout = func() { <-hang }, 200*time.Millisecond
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	waitState(t, s, StateError)
	if st := s.Status(); !strings.Contains(st.Error, "did not finish within") {
		t.Fatalf("%+v", st)
	}
	cancel()
	planTimeout = time.Hour
	s = New(Config{ID: "m", Model: model, Binary: s.Binary}, quiet())
	s.PinFile = filepath.Join(d, "state", PinFileName)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.SetActive(true)
	go func() { s.Run(ctx); close(done) }()
	time.Sleep(300 * time.Millisecond)
	stop()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return on cancel during a hung plan")
	}
}

// fsStep: finished, cancelled, timed out; a step given up on is cleaned up once it finishes.
func TestFSStep(t *testing.T) {
	if ok, err := fsStep(context.Background(), time.Second, "x", func() error { return nil }, nil); !ok || err != nil {
		t.Fatal(ok, err)
	}
	release := make(chan struct{})
	cleaned := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ok, err := fsStep(ctx, 0, "x", func() error { <-release; return nil }, func() { close(cleaned) }); ok || err != nil {
		t.Fatal("cancel", ok, err)
	}
	close(release)
	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("not cleaned up")
	}
	if ok, err := fsStep(context.Background(), 50*time.Millisecond, "x", func() error { time.Sleep(time.Second); return nil }, nil); ok || !isRefused(err) {
		t.Fatal("timeout", ok, err)
	}
}

// The node's directories must not be inside what the root shows; their files are always probed.
func TestNodeDirsOutsideRoot(t *testing.T) {
	if err := checkNodeDirsOutside([]string{"/usr/lib/kn/state"}, []string{"/usr"}); !isRefused(err) {
		t.Error("a node dir in /usr accepted")
	}
	if err := checkNodeDirsOutside([]string{"/opt/drivers/kn"}, []string{"/usr", "/opt/drivers"}); !isRefused(err) {
		t.Error("a node dir in a sandboxReadPath accepted")
	}
	if err := checkNodeDirsOutside([]string{"/usr/local/kn", "/home/u/.local/state/aigw-node"}, []string{"/usr", "/usr/local/cuda/lib64/x.so"}); err != nil {
		t.Errorf("hidden /usr/local refused: %v", err)
	}
	d, _ := filepath.EvalSymlinks(tempDir(t))
	key := writeFile(t, filepath.Join(d, "llm-m.key"), "k")
	got := hiddenProbes([]string{key}, nil, sandboxPlan{ReadDirs: []string{d}, Root: []string{"/usr"}})
	if !slices.Contains(got, key) {
		t.Errorf("a node file next to a shown dir is not probed: %v", got)
	}
}

// mountinfo's escapes are decoded; an unreadable mount table refuses sandboxReadPaths.
func TestMountInfoParsing(t *testing.T) {
	if got := unescapeMount(`/mnt/with\040space\134x`); got != `/mnt/with space\x` {
		t.Fatalf("%q", got)
	}
	f := filepath.Join(tempDir(t), "mountinfo")
	os.WriteFile(f, []byte("1 0 0:1 / /data/with\\040space rw - ext4 /dev/x rw\n"), 0o600)
	old := mountInfo
	defer func() { mountInfo = old }()
	mountInfo = f
	if m, err := mountPointsBelow("/data"); err != nil || !slices.Equal(m, []string{"/data/with space"}) {
		t.Fatalf("%v %v", m, err)
	}
	mountInfo = filepath.Join(tempDir(t), "missing")
	if _, err := mountPointsBelow("/data"); err == nil {
		t.Fatal("an unreadable mount table passed")
	}
}

// A file in /usr/local/bin next to a cmake-installed llama-server (the binary's directory is not bound whole) is
// found, should /usr/local not be empty.
func TestUsrLocalBinNeighbour(t *testing.T) {
	root := tempDir(t)
	os.MkdirAll(filepath.Join(root, "usr/local/bin"), 0o700)
	writeFile(t, filepath.Join(root, "usr/local/bin/llama-server"), "x")
	writeFile(t, filepath.Join(root, "usr/local/bin/other-tool"), "x")
	p := sandboxPlan{Bin: "/usr/local/bin/llama-server", Dir: "/usr/local/bin", Helper: "/usr/local/bin/kinherd-node",
		ReadFiles: []string{"/usr/local/bin/llama-server"}, Root: []string{"/usr"}}
	if got, _ := usrLocalExtra(root, boundPaths(p)); !slices.Equal(got, []string{"/usr/local/bin/other-tool"}) {
		t.Fatalf("%v", got)
	}
}

// A flapping mount: running checks hang (owner only), recover (other owners again), hang again (owner only
// again); under "require" a hang stops the model.
func TestFlappingChecks(t *testing.T) {
	oldStart, oldChecks, oldVerify, oldTimeout, oldGrace, oldHook := startSandbox, checksRunning, verifyRunning, checkTimeout, noAnswerGrace, pinCheckHook
	defer func() {
		startSandbox, checksRunning, verifyRunning, checkTimeout, noAnswerGrace, pinCheckHook = oldStart, oldChecks, oldVerify, oldTimeout, oldGrace, oldHook
	}()
	// long enough for a check on a busy machine: one that is only slow is not one that hangs
	startSandbox, checksRunning, checkTimeout, noAnswerGrace = fakeSandbox, func(*sandboxed) bool { return true }, 250*time.Millisecond, 250*time.Millisecond
	verifyRunning = func(int, SandboxStatus, sandboxPlan, []string) ([]string, []string, []string) { return nil, nil, nil }
	var hang atomic.Bool
	pinCheckHook = func() {
		for hang.Load() {
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor := func(s *Server, what string, ok func(Status) bool) {
		t.Helper()
		for i := 0; i < 400; i++ {
			if ok(s.Status()) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s: %+v", what, s.Status())
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName), fastRecheck)
	waitFor(s, "loaded, shared", func(st Status) bool { return st.State == StateLoaded && st.OwnerOnly == "" })
	hang.Store(true)
	waitFor(s, "first hang: owner only", func(st Status) bool { return strings.Contains(st.OwnerOnly, "do not answer") })
	hang.Store(false)
	waitFor(s, "recovered: shared", func(st Status) bool { return st.OwnerOnly == "" })
	hang.Store(true)
	waitFor(s, "second hang: owner only again", func(st Status) bool { return strings.Contains(st.OwnerOnly, "do not answer") })
	if st := s.Status(); st.Restarts != 0 || st.State != StateLoaded {
		t.Fatalf("auto restarted or stopped: %+v", st)
	}
	hang.Store(false)
	cancel()

	s, cancel = startFake(t, Config{ID: "m", Model: model, Sandbox: SandboxRequire}, filepath.Join(d, "state", PinFileName), fastRecheck)
	defer cancel()
	waitFor(s, "require loaded", func(st Status) bool { return st.State == StateLoaded })
	hang.Store(true)
	defer hang.Store(false)
	waitFor(s, "require: a hang stops it", func(st Status) bool { // on a busy machine a check that took too long can stop it first
		return st.State == StateError && (strings.Contains(st.Error, "do not answer") || strings.Contains(st.Error, "could not be listed"))
	})
}

// Checking a start's files has no deadline while it reads (a slow disk), only one for reading nothing (a hung
// file system): that refuses the start and says so.
func TestPrepareStall(t *testing.T) {
	oldStall, oldHook := hashStall, prepareHook
	defer func() { hashStall, prepareHook = oldStall, oldHook }()
	hashStall = time.Second            // the rest of the start has to fit in, also on a busy machine
	prepareHook = func(pr *progress) { // a slow disk: reads for 1.5 x hashStall, a little at a time
		for i := 0; i < 30; i++ {
			time.Sleep(50 * time.Millisecond)
			pr.tick()
		}
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	waitState(t, s, StateLoaded)
	cancel()

	hang := make(chan struct{})
	defer close(hang)
	prepareHook = func(*progress) { <-hang }
	s, cancel = startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	waitState(t, s, StateError)
	if st := s.Status(); !strings.Contains(st.Error, "no progress for") {
		t.Fatalf("%+v", st)
	}
}

// The hash ends when its start does; waiting for another model's check is not a stall.
func TestHashCancelAndWait(t *testing.T) {
	f := writeFile(t, filepath.Join(tempDir(t), "m.gguf"), strings.Repeat("x", 3<<20))
	if got, err := fileSHA256(context.Background(), nil, f); err != nil || got != digest(strings.Repeat("x", 3<<20)) {
		t.Fatalf("%s %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fileSHA256(ctx, nil, f); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled hash went on: %v", err)
	}
	pr := &progress{}
	pr.tick()
	release := make(chan struct{})
	go pr.wait(func() { <-release })
	time.Sleep(30 * time.Millisecond)
	if pr.stalled(10 * time.Millisecond) {
		t.Fatal("waiting counted as a stall")
	}
	close(release)
	for pr.waiting.Load() != 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if !pr.stalled(10 * time.Millisecond) {
		t.Fatal("no stall after the wait")
	}
}

// A model that waits for another model's file check says so in its status; the wait changes nothing else.
func TestStatusNamesTheFileCheckItWaitsFor(t *testing.T) {
	pinMu.Lock()
	other := "qwen"
	pinHolder.Store(&other)
	held := true
	defer func() {
		if held {
			pinHolder.Store(nil)
			pinMu.Unlock()
		}
	}()
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName), fastRecheck)
	defer cancel()
	waitFor(t, s, "waiting", func(st Status) bool { return st.Waiting == "waiting for qwen's file check" })
	if st := s.Status(); st.State != StateLoading {
		t.Fatalf("%+v", st)
	}
	pinHolder.Store(nil)
	pinMu.Unlock()
	held = false
	waitState(t, s, StateLoaded)
	if st := s.Status(); st.Waiting != "" {
		t.Fatalf("still waiting after the check: %+v", st)
	}
}

// A flapping check without a sandbox check of its own (macOS) flags and unflags its gap; the lists never grow.
func TestFlappingGapsDoNotGrow(t *testing.T) {
	oldTimeout, oldGrace, oldHook := checkTimeout, noAnswerGrace, pinCheckHook
	defer func() { checkTimeout, noAnswerGrace, pinCheckHook = oldTimeout, oldGrace, oldHook }()
	macLike(t)
	checkTimeout, noAnswerGrace = 10*time.Millisecond, 10*time.Millisecond
	var hang atomic.Bool
	pinCheckHook = func() {
		for hang.Load() {
			time.Sleep(5 * time.Millisecond)
		}
	}
	count := func(st Status) int {
		if st.Sandbox == nil {
			return 0
		}
		n := 0
		for _, l := range [][]string{st.Sandbox.Failed, st.Sandbox.Missing} {
			for _, m := range l {
				if strings.Contains(m, "do not answer") {
					n++
				}
			}
		}
		return n
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName), fastRecheck)
	defer cancel()
	waitState(t, s, StateLoaded)
	for round := 0; round < 4; round++ {
		hang.Store(true)
		waitFor(t, s, "hang", func(st Status) bool { return count(st) > 0 })
		time.Sleep(100 * time.Millisecond) // pin ticks while it hangs
		if n := count(s.Status()); n != 2 {
			t.Fatalf("round %d: the gap is listed %d times: %+v", round, n, s.Status().Sandbox)
		}
		hang.Store(false)
		waitFor(t, s, "recovered", func(st Status) bool { return count(st) == 0 })
	}
}

// macLike makes the started llama-server look like macOS's: sandbox-exec, no check of the running sandbox (on
// Linux the model then stays owner-only as not checked; the tests look at the gaps).
func macLike(t *testing.T) {
	oldStart, oldChecks := startSandbox, checksRunning
	t.Cleanup(func() { startSandbox, checksRunning = oldStart, oldChecks })
	checksRunning = func(*sandboxed) bool { return false }
	startSandbox = func(s *Server, ctx context.Context, p sandboxPlan, env []string, base string) (*sandboxed, error) {
		sb, err := fakeSandbox(s, ctx, p, env, base)
		sb.status.Kind = KindSandboxExec
		return sb, err
	}
}

// waitFor waits until ok holds for s's status.
func waitFor(t *testing.T, s *Server, what string, ok func(Status) bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ok(s.Status()) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: %+v", what, s.Status())
}

// A check that cannot list the mapped files after the model loaded is a gap: "auto" serves the owner only (until a
// check lists them again), "require" stops the model.
func TestUnlistedMappedFilesGap(t *testing.T) {
	old := mappedFiles
	defer func() { mappedFiles = old }()
	var fail atomic.Bool
	mappedFiles = func(context.Context, int) ([]mapping, error) {
		if fail.Load() {
			return nil, errNoMaps
		}
		return nil, nil
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	macLike(t)
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName), fastRecheck)
	unlisted := func(st Status) bool {
		return st.Sandbox != nil && slices.ContainsFunc(st.Sandbox.Failed, func(f string) bool { return strings.Contains(f, "could not be listed") })
	}
	waitFor(t, s, "auto: loaded", func(st Status) bool { return st.State == StateLoaded && !unlisted(st) })
	fail.Store(true)
	waitFor(t, s, "auto: owner only", func(st Status) bool { return strings.Contains(st.OwnerOnly, "could not be listed") })
	if st := s.Status(); st.State != StateLoaded || st.Restarts != 0 {
		t.Fatalf("auto stopped: %+v", st)
	}
	fail.Store(false)
	waitFor(t, s, "auto: listed again", func(st Status) bool { return !unlisted(st) })
	cancel()

	s, cancel = startFake(t, Config{ID: "m", Model: model, Sandbox: SandboxRequire}, filepath.Join(d, "state", PinFileName), fastRecheck)
	defer cancel()
	waitState(t, s, StateLoaded)
	fail.Store(true)
	waitFor(t, s, "require: stopped", func(st Status) bool {
		return st.State == StateError && strings.Contains(st.Error, "could not be listed")
	})
}

// A check that does not answer is flagged on its own timer, not only at the next pin check.
func TestStuckCheckFlaggedOnTime(t *testing.T) {
	oldTimeout, oldGrace, oldHook := checkTimeout, noAnswerGrace, pinCheckHook
	defer func() { checkTimeout, noAnswerGrace, pinCheckHook = oldTimeout, oldGrace, oldHook }()
	macLike(t)
	checkTimeout, noAnswerGrace = 20*time.Millisecond, 20*time.Millisecond
	hang := make(chan struct{})
	pinCheckHook = func() { <-hang }
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName), func(s *Server) { s.PinRecheck = time.Hour })
	defer cancel()
	defer close(hang) // before the stop: Run then waits for the check, and the hooks are restored after it
	waitFor(t, s, "flagged without a pin tick", func(st Status) bool { return strings.Contains(st.OwnerOnly, "do not answer") })
}

// Only the check that set the pending mark clears it: a late earlier check never clears a later one's.
func TestCheckMarkOwnership(t *testing.T) {
	s := New(Config{ID: "m"}, quiet())
	a, ok := s.claimCheck()
	if !ok {
		t.Fatal("first claim refused")
	}
	if _, ok := s.claimCheck(); ok {
		t.Fatal("a second check started while one is pending")
	}
	s.releaseCheck(a)
	b, ok := s.claimCheck()
	if !ok {
		t.Fatal("claim after release refused")
	}
	s.releaseCheck(a) // a late answer of the earlier check
	if _, ok := s.claimCheck(); ok {
		t.Fatal("a late earlier check cleared the later one's mark")
	}
	s.releaseCheck(b)
}

// A preparation that a later start superseded neither makes nor removes the later start's files.
func TestSupersededPrepare(t *testing.T) {
	c, bin, pf := pinFixture(t)
	c.MMProj = ""
	c.Binary, c.BinarySHA256, c.LibrarySHA256 = bin, digest("binary"), libsOf()
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	s := New(c, quiet())
	s.PinFile = pf
	old := s.prepGen.Add(1)
	l1, err := s.prepare(context.Background(), nil, old)
	if err != nil {
		t.Fatal(err)
	}
	l2, err := s.prepare(context.Background(), nil, s.prepGen.Add(1)) // a later start
	if err != nil {
		t.Fatal(err)
	}
	defer l2.clean()
	marker := writeFile(t, filepath.Join(l2.write[0], "mine"), "x")
	kf := KeyFile(filepath.Dir(pf), c.ID)
	l1.clean() // the earlier start's late cleanup
	if b, err := os.ReadFile(kf); err != nil || strings.TrimSpace(string(b)) != l2.key {
		t.Fatalf("the later start's key file: %q %v", b, err)
	}
	if _, err := s.prepare(context.Background(), nil, old); err == nil { // the earlier preparation finishing late
		t.Fatal("a superseded preparation went on")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("a superseded preparation removed the later start's files: %v", err)
	}
	l2.clean()
	if _, err := os.Stat(kf); !os.IsNotExist(err) {
		t.Fatalf("the current start's cleanup left its key file: %v", err)
	}
}

// A pause during a hung preparation stops it also after an earlier pause and resume.
func TestPauseAfterResumeStopsPrepare(t *testing.T) {
	oldHook := prepareHook
	defer func() { prepareHook = oldHook }()
	hang := make(chan struct{})
	defer close(hang)
	entered := make(chan struct{}, 4)
	prepareHook = func(*progress) { entered <- struct{}{}; <-hang }
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName))
	defer cancel()
	<-entered
	s.mu.Lock() // a pause and resume the watcher sees as one change, the model active again
	s.active = false
	close(s.changed)
	s.active = true
	s.changed = make(chan struct{})
	s.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	s.SetActive(false)
	waitState(t, s, StateUnloaded)
}

// The listing gap survives the sandbox recheck that rebuilds the status: the model stays owner only until a
// listing succeeds.
func TestUnlistedGapSurvivesRecheck(t *testing.T) {
	oldMapped, oldStart, oldChecks, oldVerify, oldHook := mappedFiles, startSandbox, checksRunning, verifyRunning, pinCheckHook
	defer func() {
		mappedFiles, startSandbox, checksRunning, verifyRunning, pinCheckHook = oldMapped, oldStart, oldChecks, oldVerify, oldHook
	}()
	startSandbox, checksRunning = fakeSandbox, func(*sandboxed) bool { return true }
	pinCheckHook = func() { time.Sleep(30 * time.Millisecond) } // between the rebuilt status and the listing
	var rebuilt atomic.Int32
	verifyRunning = func(int, SandboxStatus, sandboxPlan, []string) ([]string, []string, []string) {
		rebuilt.Add(1)
		return []string{"namespaces (checked)"}, nil, nil
	}
	var fail atomic.Bool
	mappedFiles = func(context.Context, int) ([]mapping, error) {
		if fail.Load() {
			return nil, errNoMaps
		}
		return nil, nil
	}
	d := tempDir(t)
	model := writeFile(t, filepath.Join(d, "m.gguf"), "weights")
	s, cancel := startFake(t, Config{ID: "m", Model: model}, filepath.Join(d, "state", PinFileName), fastRecheck)
	defer cancel()
	waitFor(t, s, "shared", func(st Status) bool { return st.State == StateLoaded && st.OwnerOnly == "" })
	fail.Store(true)
	waitFor(t, s, "owner only", func(st Status) bool { return strings.Contains(st.OwnerOnly, "could not be listed") })
	n := rebuilt.Load()
	for rebuilt.Load() < n+5 { // rechecks rebuild the status meanwhile
		if st := s.Status(); !strings.Contains(st.OwnerOnly, "could not be listed") {
			t.Fatalf("shared again after a recheck while the listing fails: %+v", st.Sandbox)
		}
		time.Sleep(time.Millisecond)
	}
	fail.Store(false)
	waitFor(t, s, "listed again: shared", func(st Status) bool { return st.OwnerOnly == "" })
}
