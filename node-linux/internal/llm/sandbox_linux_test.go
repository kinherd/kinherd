// SPDX-License-Identifier: Apache-2.0

//go:build linux

package llm

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The bwrap system call filter is a well-formed classic BPF program: the architecture check first, one jump and
// return per denied call, allow last.
func TestSeccompProgram(t *testing.T) {
	prog, ok := seccompProgram(false, true)
	if !ok {
		t.Skip("no syscall table for this architecture")
	}
	if len(prog)%8 != 0 || len(prog)/8 < 2*len(deniedSyscalls)+4 {
		t.Fatalf("%d bytes", len(prog))
	}
}

// The start helper executes llama-server; with Landlock, llama-server can execute nothing else.
func TestExecHelperLandlock(t *testing.T) {
	exe, _ := os.Executable()
	sh := sandboxTools("sh")
	if sh == "" {
		t.Skip("no /bin/sh")
	}
	c := exec.Command(exe, "llm-exec", "--", exe, "--exec", sh)
	c.Env = append(os.Environ(), "AIGW_SANDBOX_PROBE=1")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	o := string(out)
	switch {
	case strings.Contains(o, LandlockYes):
		if !strings.Contains(o, `"exec `+sh+`":"denied`) {
			t.Errorf("Landlock applied but sh ran: %s", o)
		}
	case strings.Contains(o, LandlockNo):
		t.Logf("no Landlock here: %s", o)
	default:
		t.Errorf("the helper said nothing: %s", o)
	}
	if b, _ := os.ReadFile("/proc/self/oom_score_adj"); strings.TrimSpace(string(b)) == "1000" {
		t.Error("the helper changed the test's own OOM score")
	}
}

// probeSyscall tries a call the sandbox should refuse (the child of TestSandboxContainsChild).
func probeSyscall(name string) error {
	var e syscall.Errno
	switch name {
	case "unshare-user":
		_, _, e = syscall.RawSyscall(unix.SYS_UNSHARE, unix.CLONE_NEWUSER, 0, 0)
	case "io_uring_setup":
		var params [120]byte
		_, _, e = syscall.RawSyscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&params[0])), 0)
	case "socket-inet":
		fd, _, e1 := syscall.RawSyscall(unix.SYS_SOCKET, unix.AF_INET, unix.SOCK_STREAM, 0)
		if e1 == 0 {
			syscall.Close(int(fd))
		}
		e = e1
	case "process_vm_readv":
		_, _, e = syscall.RawSyscall6(unix.SYS_PROCESS_VM_READV, uintptr(os.Getppid()), 0, 0, 0, 0, 0)
		if e == unix.EINVAL || e == unix.EFAULT { // the call ran (with no buffers): not refused
			e = 0
		}
	case "clone-newnet":
		pid, _, e1 := syscall.RawSyscall6(unix.SYS_CLONE, unix.CLONE_NEWNET|uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
		if e1 == 0 {
			if pid == 0 {
				syscall.RawSyscall(unix.SYS_EXIT_GROUP, 0, 0, 0)
			}
			var ws syscall.WaitStatus
			syscall.Wait4(int(pid), &ws, 0, nil)
		}
		e = e1
	default:
		return errors.New("unknown")
	}
	if e != 0 {
		return e
	}
	return nil
}

// bpfRun interprets the subset of classic BPF seccompProgram emits, for a call nr with first argument a0 on arch.
func bpfRun(t *testing.T, prog []byte, arch uint32, nr int, a0 uint64) uint32 {
	t.Helper()
	data := make([]byte, 64)
	binary.NativeEndian.PutUint32(data[0:], uint32(nr))
	binary.NativeEndian.PutUint32(data[4:], arch)
	binary.NativeEndian.PutUint64(data[16:], a0)
	var acc uint32
	for pc := 0; pc*8 < len(prog); pc++ {
		code := binary.NativeEndian.Uint16(prog[pc*8:])
		jt, jf := prog[pc*8+2], prog[pc*8+3]
		k := binary.NativeEndian.Uint32(prog[pc*8+4:])
		switch code {
		case unix.BPF_LD | unix.BPF_W | unix.BPF_ABS:
			acc = binary.NativeEndian.Uint32(data[k:])
		case unix.BPF_RET | unix.BPF_K:
			return k
		case unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K:
			var ok bool
			switch code & 0xf0 {
			case unix.BPF_JEQ:
				ok = acc == k
			case unix.BPF_JGE:
				ok = acc >= k
			case unix.BPF_JSET:
				ok = acc&k != 0
			}
			if ok {
				pc += int(jt)
			} else {
				pc += int(jf)
			}
		default:
			t.Fatalf("unexpected instruction %#x at %d", code, pc)
		}
	}
	t.Fatal("ran off the end")
	return 0
}

// What the bwrap filter does with each kind of call.
func TestSeccompSemantics(t *testing.T) {
	var arch uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		t.Skip("no syscall table")
	}
	allow, eperm := uint32(unix.SECCOMP_RET_ALLOW), uint32(unix.SECCOMP_RET_ERRNO)|uint32(unix.EPERM)
	enosys, eafno := uint32(unix.SECCOMP_RET_ERRNO)|uint32(unix.ENOSYS), uint32(unix.SECCOMP_RET_ERRNO)|uint32(unix.EAFNOSUPPORT)
	sockProg, _ := seccompProgram(false, true)
	tcpProg, _ := seccompProgram(true, false)
	for _, c := range []struct {
		name string
		prog []byte
		arch uint32
		nr   int
		a0   uint64
		want uint32
	}{
		{"read", sockProg, arch, unix.SYS_READ, 0, allow},
		{"other arch", sockProg, 0x40000003, unix.SYS_READ, 0, unix.SECCOMP_RET_KILL_PROCESS},
		{"io_uring_setup", tcpProg, arch, unix.SYS_IO_URING_SETUP, 0, eperm},
		{"process_vm_readv", tcpProg, arch, unix.SYS_PROCESS_VM_READV, 0, eperm},
		{"kcmp", tcpProg, arch, unix.SYS_KCMP, 0, eperm},
		{"memfd_create cpu-only", sockProg, arch, unix.SYS_MEMFD_CREATE, 0, eperm},
		{"memfd_create gpu", tcpProg, arch, unix.SYS_MEMFD_CREATE, 0, allow},
		{"clone3", sockProg, arch, unix.SYS_CLONE3, 0, enosys},
		{"clone thread", sockProg, arch, unix.SYS_CLONE, unix.CLONE_VM | unix.CLONE_THREAD, allow},
		{"clone newuser", sockProg, arch, unix.SYS_CLONE, unix.CLONE_NEWUSER, eperm},
		{"clone newnet", sockProg, arch, unix.SYS_CLONE, unix.CLONE_NEWNET | unix.CLONE_VM, eperm},
		{"socket unix", sockProg, arch, unix.SYS_SOCKET, unix.AF_UNIX, allow},
		{"socket inet, socket mode", sockProg, arch, unix.SYS_SOCKET, unix.AF_INET, eafno},
		{"socket netlink", tcpProg, arch, unix.SYS_SOCKET, unix.AF_NETLINK, eafno},
		{"socket inet6, tcp mode", tcpProg, arch, unix.SYS_SOCKET, unix.AF_INET6, allow},
		{"socket inet, tcp mode", tcpProg, arch, unix.SYS_SOCKET, unix.AF_INET, allow},
		{"socketpair unix", sockProg, arch, unix.SYS_SOCKETPAIR, unix.AF_UNIX, allow},
		{"socketpair inet", tcpProg, arch, unix.SYS_SOCKETPAIR, unix.AF_INET, eafno},
		{"write after the socket rules", tcpProg, arch, unix.SYS_WRITE, unix.AF_INET, allow},
	} {
		if got := bpfRun(t, c.prog, c.arch, c.nr, c.a0); got != c.want {
			t.Errorf("%s: %#x, want %#x", c.name, got, c.want)
		}
	}
}

// End to end with a dynamic program that links a library in /usr/local (KINHERD_TEST_DYN_BIN, its library
// KINHERD_TEST_DYN_LIB, e.g. one moved to /usr/local/cuda/lib64 with an ld.so.conf entry): the library is in the
// allow-list, bound under the empty /usr/local, the program runs in the sandbox, and the check finds it there.
func TestLoaderLibUnderUsrLocal(t *testing.T) {
	bin, lib := os.Getenv("KINHERD_TEST_DYN_BIN"), os.Getenv("KINHERD_TEST_DYN_LIB")
	if bin == "" || lib == "" {
		t.Skip("set KINHERD_TEST_DYN_BIN and KINHERD_TEST_DYN_LIB")
	}
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	p := sandboxPlan{Bin: bin, Args: []string{"-c", "import pyexpat, time; print('ok', pyexpat.EXPAT_VERSION, flush=True); time.sleep(3)"},
		Dir: "/", Helper: exe, MemoryMB: 512, ReadFiles: []string{exe}}
	p.Root, p.RootLinks = rootPaths(p, nil, protectedDirs(nil))
	if !slices.Contains(p.Root, lib) {
		t.Fatalf("%s not in the root: %v", lib, p.Root)
	}
	s := New(Config{ID: "dyn"}, quiet())
	sb, err := s.sandbox(context.Background(), p, childEnv(os.Environ()), t.TempDir())
	if err != nil || sb.status.Kind == KindNone {
		t.Skipf("no sandbox: %v %+v", err, sb)
	}
	defer sb.clean()
	cmd := exec.Command(sb.argv[0], sb.argv[1:]...)
	cmd.Env, cmd.ExtraFiles = launchEnv(sb, childEnv(os.Environ())), sb.files
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	b := make([]byte, 200)
	n, _ := out.Read(b)
	if !strings.HasPrefix(string(b[:n]), "ok") {
		t.Fatalf("%s did not run with its library: %q %s", bin, b[:n], stderr.String())
	}
	pid := 0
	for i := 0; i < 40 && pid <= 0; i++ {
		if pid = sb.pid(cmd); pid <= 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	active, missing, _ := verifyLinux(pid, sb.status, p, nil)
	if !slices.Contains(active, "the bound loader files are there, /usr/local holds nothing else (checked)") {
		t.Errorf("not confirmed: active %v missing %v", active, missing)
	}
}
