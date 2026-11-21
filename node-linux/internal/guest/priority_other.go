// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package guest

// LowerPriority is Linux only.
func LowerPriority() []string { return []string{"priority: linux only"} }

// Priority is Linux only.
func Priority() string { return "unknown" }
