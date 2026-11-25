// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin

package llm

import "os"

const oNoFollow = 0

// idOf knows nothing here: every check hashes the files again and owners are not checked.
func idOf(os.FileInfo) fileID { return fileID{} }

// lockPins does nothing here: only this process's lock applies.
func lockPins(string) (func(), error) { return func() {}, nil }
