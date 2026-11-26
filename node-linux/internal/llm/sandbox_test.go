// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
		{Role: "library", Path: "/usr/lib/libllama.so"}, {Role: "mmproj", Path: "/data/m/p.gguf"}}
	files, dirs := readSet(ws, "/opt/l/bin/llama-server")
	if strings.Join(dirs, " ") != "/opt/l/bin /opt/l/lib" {
		t.Errorf("dirs %v", dirs)
	}
	if strings.Join(files, " ") != "/data/m/a.gguf /data/m/p.gguf /usr/lib/libllama.so" {
		t.Errorf("files %v", files)
	}
	if !within("/a/b", "/a") || within("/ab", "/a") || !within("/a", "/a") {
		t.Error("within")
	}
}

func testPlan() sandboxPlan {
	return sandboxPlan{Bin: "/opt/l/bin/llama-server", Args: []string{"--model", "/data/m/a.gguf", "--host", "/st/run/llama.sock"},
		Dir: "/opt/l/bin", ReadFiles: []string{"/data/m/a.gguf"}, ReadDirs: []string{"/opt/l/bin"},
		Write: []string{"/st/llama-config", "/st/llama-data", "/st/run"}, Socket: "/st/run/llama.sock", Hide: []string{"/mnt"}}
}

func TestSystemdProps(t *testing.T) {
	p := testPlan()
	props, active, missing := systemdProps(p, 257, []string{"MemoryMax=6442450944"})
	for _, want := range []string{"PrivateUsers=yes", "ProtectSystem=strict", "ProtectHome=tmpfs", "PrivateTmp=yes", "NoNewPrivileges=yes",
		"PrivateNetwork=yes", "RestrictAddressFamilies=AF_UNIX", "SystemCallFilter=@system-service", "LockPersonality=yes",
		"RestrictNamespaces=yes", "ProtectProc=invisible", "PrivatePIDs=yes", "TemporaryFileSystem=/mnt:ro",
		"BindReadOnlyPaths=/opt/l/bin /data/m/a.gguf", "BindPaths=/st/llama-config /st/llama-data /st/run",
		"Nice=19", "CPUSchedulingPolicy=idle", "MemoryMax=6442450944"} {
		if !slices.Contains(props, want) {
			t.Errorf("missing %s in %v", want, props)
		}
	}
	for _, bad := range []string{"MemoryDenyWriteExecute=yes", "IPAddressDeny=any", "CapabilityBoundingSet="} {
		if slices.Contains(props, bad) {
			t.Errorf("%s set: %v", bad, props)
		}
	}
	if !slices.ContainsFunc(active, func(a string) bool { return strings.HasPrefix(a, "no network") }) ||
		!slices.ContainsFunc(missing, func(m string) bool { return strings.HasPrefix(m, "MemoryDenyWriteExecute") }) {
		t.Errorf("active %v missing %v", active, missing)
	}
	// systemd 252 (Debian 12): no PrivatePIDs=, said so; CPU only: MemoryDenyWriteExecute; TCP: the network stays
	p.Socket, p.CPUOnly = "", true
	props, _, missing = systemdProps(p, 252, nil)
	if slices.Contains(props, "PrivatePIDs=yes") || !slices.Contains(props, "ProtectProc=invisible") || !slices.Contains(props, "MemoryDenyWriteExecute=yes") ||
		slices.Contains(props, "PrivateNetwork=yes") || !slices.Contains(props, "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6") {
		t.Errorf("252 tcp: %v", props)
	}
	if !slices.ContainsFunc(missing, func(m string) bool { return strings.HasPrefix(m, "network:") }) ||
		!slices.ContainsFunc(missing, func(m string) bool { return strings.Contains(m, "needs systemd 257") }) {
		t.Errorf("252 missing %v", missing)
	}
}

func TestSystemdRunArgv(t *testing.T) {
	p := testPlan()
	a := systemdRunArgv(p, "kinherd-llm-m.service", "/st/llm-m.env", []string{"LD_PRELOAD"}, []string{"PrivateTmp=yes"})
	want := []string{"--user", "--quiet", "--collect", "--pipe", "--wait", "--unit=kinherd-llm-m.service", "--working-directory=/opt/l/bin",
		"--property=EnvironmentFile=/st/llm-m.env", "--property=UnsetEnvironment=LD_PRELOAD", "--property=PrivateTmp=yes", "--",
		"/opt/l/bin/llama-server", "--model", "/data/m/a.gguf", "--host", "/st/run/llama.sock"}
	if !slices.Equal(a, want) {
		t.Errorf("%q", a)
	}
	content, dropped := envFileContent([]string{"PATH=/usr/bin:/bin", "LLAMA_API_KEY=abc", "X=it's", "LANG=C.UTF-8"})
	if content != "PATH='/usr/bin:/bin'\nLLAMA_API_KEY='abc'\nLANG='C.UTF-8'\n" || !slices.Equal(dropped, []string{"X"}) {
		t.Errorf("%q %v", content, dropped)
	}
	if got := managerOnlyEnv("PATH=/bin\nLD_PRELOAD=/x.so\nGGML_BACKEND_PATH=/y\nHOME=/h\n", []string{"PATH=/usr/bin", "HOME=/h"}); !slices.Equal(got, []string{"GGML_BACKEND_PATH", "LD_PRELOAD"}) {
		t.Errorf("unset %v", got)
	}
	if systemdUnsafe("/a/b", "/c d") != "/c d" || systemdUnsafe("/a:b") != "/a:b" || systemdUnsafe("/a/%h") != "/a/%h" || systemdUnsafe("/ok/x.gguf") != "" {
		t.Error("systemdUnsafe")
	}
}

func TestBwrapArgv(t *testing.T) {
	p := testPlan()
	ex := func(d string) bool { return d != "/srv" }
	a := strings.Join(bwrapArgv(p, []string{"/home", "/root"}, ex), " ")
	for _, want := range []string{"--die-with-parent", "--unshare-user", "--unshare-pid", "--unshare-net",
		"--ro-bind / / --dev-bind /dev /dev --proc /proc --tmpfs /home --tmpfs /root --tmpfs /tmp --tmpfs /var/tmp --tmpfs /run --tmpfs /mnt",
		"--ro-bind /opt/l/bin /opt/l/bin --ro-bind /data/m/a.gguf /data/m/a.gguf",
		"--bind /st/llama-config /st/llama-config --bind /st/llama-data /st/llama-data --bind /st/run /st/run",
		"--chdir /opt/l/bin --cap-drop ALL -- /opt/l/bin/llama-server --model /data/m/a.gguf"} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %q in %s", want, a)
		}
	}
	// the binds come after the tmpfs mounts that hide their parents
	if strings.Index(a, "--tmpfs /home") > strings.Index(a, "--bind /st/run") {
		t.Error("order")
	}
	p.Socket = ""
	if a := strings.Join(bwrapArgv(p, nil, ex), " "); strings.Contains(a, "--unshare-net") {
		t.Errorf("tcp: %s", a)
	}
}

func TestSBPLProfile(t *testing.T) {
	p := testPlan()
	p.ReadFiles = append(p.ReadFiles, `/data/m/we"ird.gguf`)
	prof := sbplProfile(p)
	for _, want := range []string{"(deny default)", `(import "system.sb")`, `(allow process-exec (literal "/opt/l/bin/llama-server"))`,
		`(subpath "/opt/l/bin")`, `(literal "/data/m/a.gguf")`, `(literal "/data/m/we\"ird.gguf")`,
		`(allow file-read* file-write* (subpath "/st/llama-config") (subpath "/st/llama-data") (subpath "/st/run"))`,
		`(allow network-bind network-inbound (local unix-socket (path-literal "/st/run/llama.sock")))`,
		`(iokit-user-client-class "AGXDeviceUserClient")`, `(literal "/data/m")`} {
		if !strings.Contains(prof, want) {
			t.Errorf("missing %s in\n%s", want, prof)
		}
	}
	for _, bad := range []string{"network-outbound", "process-fork", `(subpath "/data/m")`, `(subpath "/Users`} {
		if strings.Contains(prof, bad) {
			t.Errorf("%s in\n%s", bad, prof)
		}
	}
	p.Socket, p.Port = "", 41234
	if prof := sbplProfile(p); !strings.Contains(prof, `(local ip "localhost:41234")`) {
		t.Errorf("tcp:\n%s", prof)
	}
}

// Without a sandbox program: "auto" runs unsandboxed and says why, "require" refuses, "off" says it is off.
func TestSandboxModes(t *testing.T) {
	oldOS, oldTools := sandboxGOOS, sandboxTools
	defer func() { sandboxGOOS, sandboxTools = oldOS, oldTools }()
	sandboxTools = func(string) string { return "" }
	p := testPlan()
	for _, goos := range []string{"linux", "darwin", "plan9"} {
		sandboxGOOS = goos
		s := New(Config{ID: "m"}, quiet())
		sb, err := s.sandbox(context.Background(), p, nil, filepath.Join(t.TempDir(), "env"))
		if err != nil || sb.status.Kind != KindNone || sb.status.Mode != SandboxAuto || !strings.HasPrefix(sb.status.Missing[0], "not sandboxed") ||
			sb.argv[0] != p.Bin {
			t.Fatalf("%s auto: %+v %v", goos, sb, err)
		}
		s.Sandbox = SandboxRequire
		if _, err := s.sandbox(context.Background(), p, nil, filepath.Join(t.TempDir(), "env")); !isRefused(err) {
			t.Fatalf("%s require: %v", goos, err)
		}
		s.Sandbox = SandboxOff
		if sb, err := s.sandbox(context.Background(), p, nil, ""); err != nil || sb.status.Kind != KindNone || sb.status.Missing[0] != "sandbox off (config.json)" {
			t.Fatalf("%s off: %+v %v", goos, sb, err)
		}
	}
	if (Config{ID: "m", Model: "/m.gguf", Sandbox: "maybe"}).Check() == nil {
		t.Fatal("bad sandbox mode accepted")
	}
}

// With "require" and no sandbox, the node does not start llama-server and does not retry; TCP mode still works
// for a build without unix socket support.
func TestServerSandboxRequireAndTCP(t *testing.T) {
	oldOS, oldTools, oldSock := sandboxGOOS, sandboxTools, socketCapable
	defer func() { sandboxGOOS, sandboxTools, socketCapable = oldOS, oldTools, oldSock }()
	sandboxTools = func(string) string { return "" }
	d := t.TempDir()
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
		case "--host":
			sock = v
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
	base := t.TempDir()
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
		"--write", own, "--write", outside, "--connect", ln.Addr().String(), "--host", sock}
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
	s := New(Config{ID: "m", Sandbox: SandboxRequire}, quiet())
	p := sandboxPlan{Bin: exe, Args: args, Dir: filepath.Dir(exe), ReadFiles: []string{pinned}, ReadDirs: []string{filepath.Dir(exe)},
		Write: []string{own}, Socket: sock, Hide: hiddenDirs()}
	env := append(childEnv(os.Environ()), "AIGW_SANDBOX_PROBE=1", "HOME="+home)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sb, err := s.sandbox(ctx, p, env, filepath.Join(base, "llm-m.env"))
	if err != nil {
		t.Skipf("no sandbox on this machine: %v", err)
	}
	defer sb.clean()
	t.Logf("sandbox %s; active %v; missing %v", sb.status.Kind, sb.status.Active, sb.status.Missing)
	cmd := exec.CommandContext(ctx, sb.argv[0], sb.argv[1:]...)
	cmd.Env = env
	if sb.status.Kind == KindSystemd {
		cmd.Env = append(env, userBusEnv()...)
	}
	cmd.Dir = p.Dir
	cmd.Stderr = os.Stderr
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
	expect("connect "+ln.Addr().String(), false)
	for k := range res {
		if strings.HasPrefix(k, "connect ") && !strings.Contains(k, "127.0.0.1") {
			expect(k, false)
		}
		if strings.HasPrefix(k, "exec ") && sb.status.Kind == KindSandboxExec { // Linux sandboxes allow running system programs
			expect(k, false)
		}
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
	d := t.TempDir()
	s := New(Config{ID: "tiny", Model: model, Binary: bin, GPULayers: &ngl, ContextSize: 256, Sandbox: SandboxRequire, StartTimeoutSec: 120}, quiet())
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
