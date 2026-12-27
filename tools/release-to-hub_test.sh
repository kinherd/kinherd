#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Offline test for release-to-hub.sh's hub URL check: bash tools/release-to-hub_test.sh
# The check runs before anything is built, downloaded or signed, so no network or Go toolchain is needed.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
fail=0

refused() { # URL: the script must stop with the https hint
  local out
  out=$(AIGW_HUB="" PATH=/usr/bin:/bin bash "$here/release-to-hub.sh" --hub "$1" --key /nonexistent node-v0.0.1 2>&1)
  if [[ $out != *"use --hub https://"* && $out != *"must start with https://"* ]]; then
    echo "FAIL: $1 not refused: $out"; fail=1
  fi
}
accepted() { # URL: the script must get past the URL check (it then stops at the missing --key)
  local out
  out=$(AIGW_HUB="" PATH=/usr/bin:/bin bash "$here/release-to-hub.sh" --hub "$1" --key /nonexistent node-v0.0.1 2>&1)
  if [[ $out != *"no publisher key"* ]]; then
    echo "FAIL: $1 refused: $out"; fail=1
  fi
}

refused http://192.0.2.10:8080
refused http://hub.example
refused http://user@hub.example:8080/x
refused http://localhost.example:8080
refused 'http://hub.example?@localhost'
refused 'http://hub.example#@localhost'
refused http://127.0.0.1.example
refused ftp://hub.example
accepted https://192.0.2.10:8443
accepted https://hub.example
accepted http://localhost:8080
accepted http://LocalHost:8080
accepted http://127.0.0.1:8080/
accepted "http://[::1]:8080"
# --no-push sends nothing, so any URL is fine
out=$(AIGW_HUB="" PATH=/usr/bin:/bin bash "$here/release-to-hub.sh" --no-push --key /nonexistent node-v0.0.1 2>&1)
[[ $out == *"no publisher key"* ]] || { echo "FAIL: --no-push: $out"; fail=1; }

[ $fail = 0 ] && echo "release-to-hub_test: ok"
exit $fail
