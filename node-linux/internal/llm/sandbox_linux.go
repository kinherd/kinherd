// SPDX-License-Identifier: Apache-2.0

//go:build linux

package llm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// peerPID is the process id of the other end of a unix socket connection (SO_PEERCRED), and its uid.
func peerPID(c net.Conn) (pid, uid int, err error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, 0, errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var cred *unix.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) { cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return 0, 0, err
	}
	if cerr != nil {
		return 0, 0, cerr
	}
	return int(cred.Pid), int(cred.Uid), nil
}

// ---- seccomp (bwrap) ----

// deniedSyscalls fail with EPERM in a bwrap sandbox: kernel interfaces llama-server never needs that widen an
// attack (other processes' memory, mounts and namespaces, keyrings, BPF, perf, modules, kexec, io_uring, …).
var deniedSyscalls = []uintptr{unix.SYS_PTRACE, unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV, unix.SYS_MOUNT,
	unix.SYS_UMOUNT2, unix.SYS_PIVOT_ROOT, unix.SYS_UNSHARE, unix.SYS_SETNS, unix.SYS_KEYCTL, unix.SYS_ADD_KEY,
	unix.SYS_REQUEST_KEY, unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN, unix.SYS_KEXEC_LOAD, unix.SYS_KEXEC_FILE_LOAD,
	unix.SYS_INIT_MODULE, unix.SYS_FINIT_MODULE, unix.SYS_DELETE_MODULE, unix.SYS_USERFAULTFD, unix.SYS_ACCT,
	unix.SYS_SWAPON, unix.SYS_SWAPOFF, unix.SYS_REBOOT, unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_NAME_TO_HANDLE_AT,
	unix.SYS_CHROOT, unix.SYS_SYSLOG, unix.SYS_QUOTACTL, unix.SYS_QUOTACTL_FD, unix.SYS_FSOPEN, unix.SYS_FSMOUNT,
	unix.SYS_FSCONFIG, unix.SYS_FSPICK, unix.SYS_MOVE_MOUNT, unix.SYS_OPEN_TREE, unix.SYS_MOUNT_SETATTR,
	unix.SYS_PERSONALITY, unix.SYS_KCMP, unix.SYS_PIDFD_GETFD, unix.SYS_PROCESS_MADVISE,
	unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER}

// cloneNewFlags are clone()'s CLONE_NEW* flags: a new namespace is refused.
const cloneNewFlags = unix.CLONE_NEWNS | unix.CLONE_NEWCGROUP | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWUSER |
	unix.CLONE_NEWPID | unix.CLONE_NEWNET

// seccompProgram is the classic BPF filter for bwrap --seccomp: other architectures are killed; deniedSyscalls
// (and memfd_create for a CPU-only model, noMemfd) get EPERM; clone with a CLONE_NEW* flag gets EPERM and clone3
// ENOSYS (the C library falls back to clone, whose flags the filter can read); socket() only for AF_UNIX, and
// AF_INET/AF_INET6 with tcp (else EAFNOSUPPORT); everything else is allowed. ok is false on an architecture the
// node has no number table for.
func seccompProgram(tcp, noMemfd bool) (prog []byte, ok bool) {
	var arch uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		return nil, false
	}
	type insn struct {
		code   uint16
		jt, jf uint8
		k      uint32
	}
	const (
		ldAbs = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jge   = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
		jset  = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
		ret   = unix.BPF_RET | unix.BPF_K
		arg0  = 16 // seccomp_data.args[0], its low 32 bits (both architectures are little-endian)
	)
	errno := func(e syscall.Errno) uint32 { return uint32(unix.SECCOMP_RET_ERRNO) | uint32(e) }
	eperm := errno(unix.EPERM)
	p := []insn{{ldAbs, 0, 0, 4}, {jeq, 1, 0, arch}, {ret, 0, 0, unix.SECCOMP_RET_KILL_PROCESS}, {ldAbs, 0, 0, 0}}
	if runtime.GOARCH == "amd64" { // x32 system calls
		p = append(p, insn{jge, 0, 1, 0x40000000}, insn{ret, 0, 0, eperm})
	}
	denied := deniedSyscalls
	if noMemfd {
		denied = append(slices.Clone(denied), unix.SYS_MEMFD_CREATE)
	}
	for _, nr := range denied {
		p = append(p, insn{jeq, 0, 1, uint32(nr)}, insn{ret, 0, 0, eperm})
	}
	p = append(p, insn{jeq, 0, 1, uint32(unix.SYS_CLONE3)}, insn{ret, 0, 0, errno(unix.ENOSYS)})
	// clone: CLONE_NEW* in its flags -> EPERM (the number is reloaded afterwards for the next test)
	p = append(p, insn{jeq, 0, 4, uint32(unix.SYS_CLONE)}, insn{ldAbs, 0, 0, arg0}, insn{jset, 0, 1, cloneNewFlags},
		insn{ret, 0, 0, eperm}, insn{ret, 0, 0, unix.SECCOMP_RET_ALLOW})
	// socket: the allowed families, else EAFNOSUPPORT
	families := []uint32{unix.AF_UNIX}
	if tcp {
		families = append(families, unix.AF_INET, unix.AF_INET6)
	}
	p = append(p, insn{jeq, 0, uint8(len(families) + 3), uint32(unix.SYS_SOCKET)}, insn{ldAbs, 0, 0, arg0})
	for i, f := range families {
		p = append(p, insn{jeq, uint8(len(families) - i), 0, f})
	}
	p = append(p, insn{ret, 0, 0, errno(unix.EAFNOSUPPORT)}, insn{ret, 0, 0, unix.SECCOMP_RET_ALLOW})
	// socketpair: AF_UNIX only
	p = append(p, insn{jeq, 0, 3, uint32(unix.SYS_SOCKETPAIR)}, insn{ldAbs, 0, 0, arg0}, insn{jeq, 1, 0, unix.AF_UNIX},
		insn{ret, 0, 0, errno(unix.EAFNOSUPPORT)})
	p = append(p, insn{ret, 0, 0, unix.SECCOMP_RET_ALLOW})
	b := make([]byte, 0, 8*len(p))
	for _, i := range p {
		b = binary.NativeEndian.AppendUint16(b, i.code)
		b = append(b, i.jt, i.jf)
		b = binary.NativeEndian.AppendUint32(b, i.k)
	}
	return b, true
}

// ---- the lifetime of llama-server's command ----

// engineAttr leaves the end of llama-server's command to the node: in a process group of its own a Ctrl-C in the
// node's terminal does not reach it, and when the node dies the kernel kills it.
func engineAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

// ---- the start helper: Landlock and the OOM score ----

// ExecMain is `kinherd-node llm-exec [--die-with-parent] -- BIN ARGS…`: it runs inside llama-server's sandbox, makes
// llama-server the first process the kernel's OOM killer picks (oom_score_adj 1000), restricts which files may be
// executed to BIN and its ELF interpreter with Landlock (when the kernel has it), says on stderr what it applied, and
// executes BIN. With --die-with-parent it sets the parent-death signal once more: the kernel drops the one of
// engineAttr or bwrap when an exec changes the AppArmor profile or SELinux domain, as Ubuntu's profile for bwrap does.
func ExecMain(args []string) {
	runtime.LockOSThread() // the signal and Landlock hold only for the thread that asks for them
	if len(args) > 0 && args[0] == dieWithParent {
		_ = unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0)
		args = args[1:]
	}
	if len(args) < 2 || args[0] != "--" {
		fmt.Fprintln(os.Stderr, "usage: kinherd-node llm-exec ["+dieWithParent+"] -- BIN [ARGS…]")
		os.Exit(2)
	}
	bin, argv := args[1], args[1:]
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)
	if abi, err := landlockExecOnly(bin); err != nil {
		fmt.Fprintln(os.Stderr, LandlockNo+err.Error())
	} else {
		fmt.Fprintf(os.Stderr, "%s%d\n", LandlockYes, abi)
	}
	err := syscall.Exec(bin, argv, os.Environ())
	fmt.Fprintln(os.Stderr, "kinherd-node llm-exec:", err)
	os.Exit(127)
}

// landlockExecOnly restricts executing files to bin and its interpreter for this process and what it executes.
func landlockExecOnly(bin string) (int, error) {
	abi, _, e := syscall.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if e != 0 {
		return 0, fmt.Errorf("Landlock not available on this kernel (%v)", e)
	}
	handled := uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE)
	rfd, _, e := syscall.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&handled)), unsafe.Sizeof(handled), 0)
	if e != 0 {
		return 0, fmt.Errorf("landlock_create_ruleset: %v", e)
	}
	defer syscall.Close(int(rfd))
	allow := []string{bin}
	if i := elfInterp(bin); i != "" {
		allow = append(allow, i)
	}
	for _, a := range allow {
		real, err := filepath.EvalSymlinks(a)
		if err != nil {
			return 0, err
		}
		fd, err := syscall.Open(real, unix.O_PATH|syscall.O_CLOEXEC, 0)
		if err != nil {
			return 0, err
		}
		var attr [12]byte // struct landlock_path_beneath_attr { __u64 allowed_access; __s32 parent_fd; } __packed
		binary.NativeEndian.PutUint64(attr[:8], handled)
		binary.NativeEndian.PutUint32(attr[8:], uint32(fd))
		_, _, e := syscall.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, rfd, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&attr[0])), 0, 0, 0)
		syscall.Close(fd)
		if e != 0 {
			return 0, fmt.Errorf("landlock_add_rule %s: %v", real, e)
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return 0, err
	}
	if _, _, e := syscall.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, rfd, 0, 0); e != 0 {
		return 0, fmt.Errorf("landlock_restrict_self: %v", e)
	}
	return int(abi), nil
}
