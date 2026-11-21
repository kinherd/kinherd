#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# check-dco.sh: every commit in a range carries a DCO sign-off by its author (CONTRIBUTING.md, section 1).
#
# Usage:
#   scripts/check-dco.sh [--range A..B] [REPO]     default range: HEAD (every commit reachable from HEAD)
#
# A commit passes when its message has a line "Signed-off-by: NAME <EMAIL>" whose name equals the author name and
# whose e-mail equals the author e-mail (ignoring case). Merge commits are skipped. Prints "sha: reason" per
# failing commit and exits 1 if there is any; exit 2 on usage errors. Needs only git and bash.
set -euo pipefail

range=HEAD
repo=.
while [ $# -gt 0 ]; do
  case $1 in
    --range) [ $# -ge 2 ] || { echo "--range needs A..B" >&2; exit 2; }; range=$2; shift 2 ;;
    -h|--help) sed -n '3,9p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
    -*) echo "unknown option $1" >&2; exit 2 ;;
    *) repo=$1; shift ;;
  esac
done
git -C "$repo" rev-parse --git-dir >/dev/null 2>&1 || { echo "not a git repository: $repo" >&2; exit 2; }

lower() { printf '%s' "$1" | tr '[:upper:]' '[:lower:]'; }
trim() { local s=$1; s=${s#"${s%%[![:space:]]*}"}; s=${s%"${s##*[![:space:]]}"}; printf '%s' "$s"; }

fail=0 n=0
while IFS= read -r sha; do
  [ -n "$sha" ] || continue
  n=$((n + 1))
  name=$(git -C "$repo" show -s --format=%an "$sha")
  email=$(git -C "$repo" show -s --format=%ae "$sha")
  found=0 others=0
  while IFS= read -r line; do
    case $line in
      [Ss]igned-[Oo]ff-[Bb]y:*) ;;
      *) continue ;;
    esac
    value=$(trim "${line#*:}")
    if [[ $value =~ ^(.*[^[:space:]])[[:space:]]+\<([^<>]+)\>$ ]]; then
      if [ "${BASH_REMATCH[1]}" = "$name" ] && [ "$(lower "${BASH_REMATCH[2]}")" = "$(lower "$email")" ]; then
        found=1
        break
      fi
    fi
    others=$((others + 1))
  done < <(git -C "$repo" show -s --format=%B "$sha")
  if [ "$found" = 0 ]; then
    fail=$((fail + 1))
    if [ "$others" -gt 0 ]; then
      echo "${sha:0:12}: Signed-off-by does not match the author \"$name <$email>\""
    else
      echo "${sha:0:12}: no Signed-off-by line (git commit -s, or git rebase --signoff)"
    fi
  fi
done < <(git -C "$repo" rev-list --no-merges "$range" --)

echo "check-dco: $n commits, $fail without a matching sign-off"
[ "$fail" = 0 ]
