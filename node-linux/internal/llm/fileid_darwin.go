// SPDX-License-Identifier: Apache-2.0

package llm

import "syscall"

func ctimeNs(s *syscall.Stat_t) int64 { return s.Ctimespec.Nano() }
