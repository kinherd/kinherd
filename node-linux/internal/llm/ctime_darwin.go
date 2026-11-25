// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package llm

import (
	"os"
	"syscall"
)

// ctimeNs is the file's status change time: a file cannot be replaced or rewritten without changing it (the
// modification time can be set back).
func ctimeNs(st os.FileInfo) int64 {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return s.Ctimespec.Nano()
	}
	return 0
}
