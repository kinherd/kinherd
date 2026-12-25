#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Runs one shard of the hub's race tests (server/), so CI can run the slow -race suite as parallel jobs.
#
#   scripts/race-shard.sh rest            every package except internal/server and internal/store
#   scripts/race-shard.sh server I N      the I-th of N groups of internal/server's top-level tests (I = 1..N)
#   scripts/race-shard.sh store I N       the same for internal/store
#   scripts/race-shard.sh list PKG I N    print that group's test names (PKG = server or store; no run)
#
# The groups take every N-th name of `go test -list` (sorted), so a new test lands in a group by itself, and the N
# groups together are exactly the package's tests. Extra arguments after I N go to `go test`.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../server"

names() { # names I N, of $pkg: this group's top-level tests, fuzz targets and examples
  local i=$1 n=$2
  go test -list '.*' "$pkg" | grep -E '^(Test|Fuzz|Example)' | LC_ALL=C sort | awk -v i="$i" -v n="$n" '(NR - 1) % n == i - 1'
}

case ${1:-} in
rest)
  shift
  pkgs=()
  while IFS= read -r p; do pkgs+=("$p"); done < <(go list ./... | grep -vE '/internal/(server|store)$')
  go test -race "$@" "${pkgs[@]}"
  ;;
server | store | list)
  mode=run
  if [ "$1" = list ]; then mode=list; shift; fi
  case ${1:-} in server | store) ;; *) echo "package is server or store, not '${1:-}'" >&2; exit 2 ;; esac
  name=$1 pkg=./internal/$1 i=${2:?group number} n=${3:?number of groups}; shift 3
  [ "$i" -ge 1 ] && [ "$i" -le "$n" ] || { echo "group $i is not in 1..$n" >&2; exit 2; }
  tests=()
  while IFS= read -r t; do tests+=("$t"); done < <(names "$i" "$n")
  [ ${#tests[@]} -gt 0 ] || { echo "group $i of $n has no tests" >&2; exit 1; }
  if [ "$mode" = list ]; then printf '%s\n' "${tests[@]}"; exit 0; fi
  echo "internal/$name group $i of $n: ${#tests[@]} tests"
  go test -race -run "^($(IFS='|'; echo "${tests[*]}"))\$" "$@" "$pkg"
  ;;
*)
  sed -n '3,12p' "$0" >&2
  exit 2
  ;;
esac
