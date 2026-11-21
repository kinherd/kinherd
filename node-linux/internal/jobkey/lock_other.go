// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package jobkey

// lockFile is a no-op where flock is unavailable (the node runs on Linux; this keeps other builds working).
func lockFile(string) (func(), error) { return func() {}, nil }
