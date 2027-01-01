// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package llm

import (
	"fmt"
	"os"
	"syscall"
)

func seccompProgram(tcp, noMemfd bool) ([]byte, bool) { return nil, false }

// engineAttr is nil outside Linux: macOS has no parent-death signal, so llama-server stays in the node's process
// group, through which launchd, the end of an update's trial run and a closed terminal end it with the node.
func engineAttr() *syscall.SysProcAttr { return nil }

// ExecMain is `kinherd-node llm-exec -- BIN ARGS…`; outside Linux it only executes BIN (macOS's profile already
// allows executing nothing else).
func ExecMain(args []string) {
	if len(args) < 2 || args[0] != "--" {
		fmt.Fprintln(os.Stderr, "usage: kinherd-node llm-exec -- BIN [ARGS…]")
		os.Exit(2)
	}
	err := syscall.Exec(args[1], args[1:], os.Environ())
	fmt.Fprintln(os.Stderr, "kinherd-node llm-exec:", err)
	os.Exit(127)
}
