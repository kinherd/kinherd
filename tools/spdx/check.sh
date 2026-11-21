#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# check.sh [ROOT]: fail (exit 1) if a source file in a covered component directory has no SPDX licence header,
# or one that differs from its component's licence (LIC1). Fix with tools/spdx/apply.sh. Rules: spdx.pl.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
root=${1:-$(git -C "$here" rev-parse --show-toplevel)}
if ! out=$(perl "$here/spdx.pl" check "$root"); then
  printf '%s\n' "$out"
  echo "fix: tools/spdx/apply.sh (licences per directory: CONTRIBUTING.md)" >&2
  exit 1
fi
printf '%s\n' "$out" | tail -n 1
