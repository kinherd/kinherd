#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Re-running install.sh over a running node restarts the service only when it replaced the binary or the
# library (install-service alone restarts only when the unit file changed). Runs install.sh's functions with
# stubs: no network, no systemd. Without a service manager it says how to start the node.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
# shellcheck source-path=SCRIPTDIR source=../install/install.sh
AIGW_INSTALL_LIB=1 . "$here/../install/install.sh"
has_systemd_user() { return 0; }
cat >"$W/node" <<'S'
#!/bin/sh
echo "$*" >>"$CALLS"
S
chmod +x "$W/node"
export CALLS="$W/calls"

printf old >"$W/old"; printf old >"$W/same"; printf new >"$W/new"
[ "$(replaces "$W/old" "$W/new")" = 1 ] || fail "a changed binary is not seen as replaced"
[ "$(replaces "$W/old" "$W/same")" = 0 ] || fail "the same binary is seen as replaced"
[ "$(replaces "$W/missing" "$W/new")" = 0 ] || fail "a first install is seen as replaced"

: >"$CALLS"; service_step "$W/node" 1 >/dev/null
[ "$(cat "$CALLS")" = "install-service --restart" ] || fail "upgrade: install-service called as '$(cat "$CALLS")'"
: >"$CALLS"; service_step "$W/node" 0 >/dev/null
[ "$(cat "$CALLS")" = "install-service" ] || fail "unchanged: install-service called as '$(cat "$CALLS")'"
echo "ok    install.sh restarts the service only when it replaced the node's files"

service_kind() { :; }
: >"$CALLS"; out=$(service_step "$W/node" 1)
case $out in *"$W/node run --always "*) ;; *) fail "without a service manager: $out" ;; esac
[ ! -s "$CALLS" ] || fail "without a service manager: called as '$(cat "$CALLS")'"
echo "ok    without a service manager install.sh names the command that starts the node"
