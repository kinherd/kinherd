// SPDX-License-Identifier: Apache-2.0

//go:build race

package server

// raceEnabled: under the race detector a sync.Pool drops at random what it is given, so encoding/json makes its state
// anew for many of the values it reads. What a test allocates then says nothing about the code.
const raceEnabled = true
