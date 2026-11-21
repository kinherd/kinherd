// SPDX-License-Identifier: Apache-2.0

package apierr

// End-to-end sealing (docs/E2E.md §7). The node's own sealing errors (sealed_stale, sealed_replay) pass through
// like any node error.
var (
	SealedInvalid = Code{400, "sealed_invalid"}
	SealedStale   = Code{400, "sealed_stale"}
	SealedReplay  = Code{409, "sealed_replay"}
	JobKeyUnknown = Code{409, "job_key_unknown"}
)

func init() { all = append(all, SealedInvalid, SealedStale, SealedReplay, JobKeyUnknown) }

// SealingRequired refuses a plaintext payload on a hub in hosted mode, which relays sealed requests only.
var SealingRequired = Code{412, "sealing_required"}

func init() { all = append(all, SealingRequired) }
