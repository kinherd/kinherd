// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin

package probe

import (
	"errors"
	"runtime"
)

// The node runs on Linux; elsewhere (a developer's Windows machine) the package still builds so its tests run.
func uname() (string, string) { return runtime.GOOS, runtime.GOARCH }

func statfs(string) (uint64, uint64, error) { return 0, 0, errors.New("statfs: linux only") }
