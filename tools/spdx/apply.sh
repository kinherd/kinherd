#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# apply.sh [ROOT]: add the SPDX licence header to every covered source file that has none (the licence map is in
# spdx.pl, CONTRIBUTING.md lists it). Re-runnable: files that already carry a header are left alone. Rules: spdx.pl.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
root=${1:-$(git -C "$here" rev-parse --show-toplevel)}
exec perl "$here/spdx.pl" apply "$root"
