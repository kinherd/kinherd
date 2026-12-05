#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Runs one shard of the hub's race tests (server/), so CI can run the slow -race suite as parallel jobs.
#
#   scripts/race-shard.sh rest            every package except internal/server
#   scripts/race-shard.sh server I N      the I-th of N groups of internal/server's top-level tests (I = 1..N)
#   scripts/race-shard.sh list I N        print that group's test names (no run; for the coverage check)
#
# The groups take every N-th name of `go test -list` (sorted), so a new test lands in a group by itself, and the N
# groups together are exactly the package's tests. Extra arguments after I N go to `go test`.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../server"
pkg=./internal/server

names() { # names I N: this group's top-level tests, fuzz targets and examples
  local i=$1 n=$2
  go test -list '.*' "$pkg" | grep -E '^(Test|Fuzz|Example)' | LC_ALL=C sort | awk -v i="$i" -v n="$n" '(NR - 1) % n == i - 1'
}

case ${1:-} in
rest)
  shift
  pkgs=()
  while IFS= read -r p; do pkgs+=("$p"); done < <(go list ./... | grep -v '/internal/server$')
  go test -race "$@" "${pkgs[@]}"
  ;;
server | list)
  mode=$1 i=${2:?group number} n=${3:?number of groups}; shift 3
  [ "$i" -ge 1 ] && [ "$i" -le "$n" ] || { echo "group $i is not in 1..$n" >&2; exit 2; }
  tests=()
  while IFS= read -r t; do tests+=("$t"); done < <(names "$i" "$n")
  [ ${#tests[@]} -gt 0 ] || { echo "group $i of $n has no tests" >&2; exit 1; }
  if [ "$mode" = list ]; then printf '%s\n' "${tests[@]}"; exit 0; fi
  echo "internal/server group $i of $n: ${#tests[@]} tests"
  go test -race -run "^($(IFS='|'; echo "${tests[*]}"))\$" "$@" "$pkg"
  ;;
*)
  sed -n '3,10p' "$0" >&2
  exit 2
  ;;
esac
