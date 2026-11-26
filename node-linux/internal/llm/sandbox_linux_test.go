// SPDX-License-Identifier: Apache-2.0

//go:build linux

package llm

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The bwrap system call filter is a well-formed classic BPF program: the architecture check first, one jump and
// return per denied call, allow last.
func TestSeccompProgram(t *testing.T) {
	prog, ok := seccompProgram()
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
