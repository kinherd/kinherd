// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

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
