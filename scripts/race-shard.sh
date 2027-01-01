#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The hub's tests (server/) under the race detector, whole or in the two parts that CI runs side by side.
#
#   scripts/race-shard.sh all       every package
#   scripts/race-shard.sh server    only internal/server
#   scripts/race-shard.sh rest      every package except internal/server
#
# More arguments go to `go test`. Most of the time of a plain `go test -race ./...` goes into SQLite's C code, which
# modernc.org translated to Go. By default the detector leaves out exactly those three packages; everything else is
# checked, the database driver modernc.org/sqlite included. FULL=1 checks them too: several times slower, CI does
# it once a week. Do not widen the list to modernc.org/...: that drops the driver, and gave false reports.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../server"

fast=()
if [ "${FULL:-}" != 1 ]; then
  for p in sqlite/lib libc memory; do fast+=("-gcflags=modernc.org/$p=-race=false"); done
fi
case ${1:-} in
all) pkgs=(./...) ;;
server) pkgs=(./internal/server) ;;
rest)
  pkgs=()
  while IFS= read -r p; do pkgs+=("$p"); done < <(go list ./... | grep -v '/internal/server$')
  ;;
*) sed -n '3,12p' ../scripts/race-shard.sh >&2; exit 2 ;;
esac
shift
go test -race ${fast[@]+"${fast[@]}"} "$@" "${pkgs[@]}"
