// SPDX-License-Identifier: Apache-2.0

//go:build linux

package guest

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	ioprioWhoProcess = 1
	ioprioClassIdle  = 3
	ioprioClassShift = 13
	schedIdle        = 5
)

// LowerPriority puts every thread of this process at nice 19, the idle I/O class and the SCHED_IDLE CPU
// policy (all allowed without privileges). Threads created later inherit these from their creator. The systemd
// unit sets the same (Nice=, IOSchedulingClass=, CPUSchedulingPolicy=) before the process starts; this covers
// `kinherd-node run` started by hand. Returns what could not be applied.
func LowerPriority() []string {
	var problems []string
	ents, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return []string{"cannot list threads: " + err.Error()}
	}
	seen := map[string]bool{}
	for _, e := range ents {
		tid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, tid, 19); err != nil {
			seen["nice: "+err.Error()] = true
		}
		if _, _, errno := syscall.Syscall(syscall.SYS_IOPRIO_SET, ioprioWhoProcess, uintptr(tid), ioprioClassIdle<<ioprioClassShift); errno != 0 {
			seen["ioprio: "+errno.Error()] = true
		}
		var param [1]int32 // struct sched_param { int sched_priority; }
		if _, _, errno := syscall.Syscall(syscall.SYS_SCHED_SETSCHEDULER, uintptr(tid), schedIdle, uintptr(unsafe.Pointer(&param))); errno != 0 {
			seen["SCHED_IDLE: "+errno.Error()] = true
		}
	}
	for p := range seen {
		problems = append(problems, p)
	}
	return problems
}

// Priority describes the process's main-thread settings for `status`.
func Priority() string {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return "unknown"
	}
	str := string(b)
	f := strings.Fields(str[strings.LastIndexByte(str, ')')+1:])
	if len(f) < 39 {
		return "unknown"
	}
	// fields after "(comm)" start at 3 (state): nice is field 19, policy field 41
	policy := map[string]string{"0": "normal", "3": "batch", "5": "idle"}[f[38]]
	if policy == "" {
		policy = f[38]
	}
	io := "?"
	if v, _, errno := syscall.Syscall(syscall.SYS_IOPRIO_GET, ioprioWhoProcess, 0, 0); errno == 0 {
		io = map[uintptr]string{0: "default", 1: "realtime", 2: "best-effort", 3: "idle"}[v>>ioprioClassShift]
	}
	return fmt.Sprintf("nice %s, cpu policy %s, io class %s", f[16], policy, io)
}
