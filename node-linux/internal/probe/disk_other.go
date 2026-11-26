// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin

package probe

import "os"

func noCache(*os.File, int64) {}

func volumeOf(os.FileInfo) (uint64, bool) { return 0, false }

func openNonBlock(path string) (*os.File, error) { return os.Open(path) }
