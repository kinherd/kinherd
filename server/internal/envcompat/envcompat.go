// SPDX-License-Identifier: Apache-2.0

// Package envcompat maps KINHERD_* environment variables onto the AIGW_* names the code reads. The AIGW_*
// names come from before the rename to Kinherd and keep working; a KINHERD_X that is set wins over AIGW_X.
// Child processes (update trial runs, llama-server) inherit the result.
package envcompat

import (
	"os"
	"strings"
)

const (
	newPrefix = "KINHERD_"
	oldPrefix = "AIGW_"
)

// Apply sets AIGW_X to the value of every KINHERD_X in the environment. Call it first in main.
func Apply() {
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, newPrefix) || len(k) == len(newPrefix) {
			continue
		}
		_ = os.Setenv(oldPrefix+strings.TrimPrefix(k, newPrefix), v)
	}
}

// Deprecated prints a one-line note to stderr when the program was started under its old name (argv[0] base
// name old), naming the new one. It prints nothing otherwise.
func Deprecated(old, current string) {
	base := os.Args[0]
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	if base == old {
		os.Stderr.WriteString("note: " + old + " is the old name of " + current + "; it keeps working for now, use " + current + "\n")
	}
}
