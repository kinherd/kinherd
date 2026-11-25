// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin

package llm

import "os"

func ctimeNs(os.FileInfo) int64 { return 0 }
