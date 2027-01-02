#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# install.sh's SHA256SUMS.sig verification (docs/UPDATES.md, "Signed SHA256SUMS"), on this machine, no Docker,
# nothing leaves it: throwaway "dev", "prod" and "other" publisher keys in a temp dir, a small release signed with
# `kinherd release sign-sums`, and install.sh's functions loaded with AIGW_INSTALL_LIB=1. Checks: either key of a
# {dev, prod} rotation is accepted, dual-signed releases are accepted by clients knowing one key, unknown keys,
# tampering, another release's signature and a mislabelled key are refused, the installed-kinherd-node fallback works
# when openssl cannot verify Ed25519, and no verifier at all is reported as such. Then whole installs of a Mac into a temp
# dir: on Linux a pretended Mac, on macOS a real one with the tools every Mac has.
#
#   node-linux/test/install-verify.sh            (needs Go and OpenSSL 3+; AIGW_OPENSSL=/path/to/openssl picks one)
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
nodedir=$(dirname "$here")
repo=$(dirname "$nodedir")
script=$nodedir/install/install.sh
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok    $*"; }

# an openssl that verifies Ed25519 (macOS's /usr/bin/openssl is LibreSSL and cannot)
OSSL=${AIGW_OPENSSL:-}
if [ -z "$OSSL" ]; then
  for o in openssl /opt/homebrew/opt/openssl@3/bin/openssl /usr/local/opt/openssl@3/bin/openssl; do
    if command -v "$o" >/dev/null 2>&1 && "$o" version 2>/dev/null | grep -q '^OpenSSL [3-9]'; then OSSL=$(command -v "$o"); break; fi
  done
fi
[ -n "$OSSL" ] || fail "no OpenSSL 3+ found (set AIGW_OPENSSL)"
echo "openssl: $OSSL ($("$OSSL" version))"

echo "== build aigw and kinherd-node (this machine)"
(cd "$repo/server" && go build -o "$W/aigw" ./cmd/kinherd)
(cd "$nodedir" && go build -o "$W/kinherd-node" ./cmd/kinherd-node)
for k in dev prod other; do "$W/aigw" keygen -out "$W/keys" -name $k >/dev/null; done
key() { # key NAME: keyId=base64
  local pub; pub=$(tr -d '\n' <"$W/keys/$1.pub")
  printf '%s=%s' "$(python3 -c 'import base64,hashlib,sys; print(hashlib.sha256(base64.b64decode(sys.argv[1])).hexdigest()[:16])' "$pub")" "$pub"
}
DEV=$(key dev) PROD=$(key prod) OTHER=$(key other)
kid() { printf '%s' "${1%%=*}"; }

mkrel() { # mkrel DIR RELEASE KEY…: a release whose SHA256SUMS is signed by the keys
  local d=$1 rel=$2; shift 2
  mkdir -p "$d"
  printf 'node binary %s\n' "$rel" >"$d/kinherd-node-linux-amd64"
  printf '#!/bin/sh\necho hi\n' >"$d/install.sh"
  (cd "$d" && shasum -a 256 kinherd-node-linux-amd64 install.sh >SHA256SUMS)
  "$W/aigw" release manifest -release "$rel" "$d" >/dev/null
  local first=1
  for k in "$@"; do
    if [ $first = 1 ]; then "$W/aigw" release sign-sums -key "$W/keys/$k.key" "$d" >/dev/null; first=0
    else "$W/aigw" release sign-sums -append -key "$W/keys/$k.key" "$d" >/dev/null; fi
  done
}

# check NAME WANT_RC EXPECTED_OUTPUT DIR RELEASE "KEYS" [BIN] [OPENSSL]: run install.sh's verify_sums; macOS's own check
# only with OSASCRIPT set
OSASCRIPT=/nonexistent
check() {
  local name=$1 want=$2 msg=$3 d=$4 rel=$5 keys=$6 bin=${7:-} ossl=${8:-$OSSL} rc=0 out
  rm -rf "$W/work" && mkdir "$W/work"
  out=$(AIGW_INSTALL_LIB=1 AIGW_OPENSSL="$ossl" AIGW_OSASCRIPT="$OSASCRIPT" HOME="$W/home" XDG_CONFIG_HOME="$W/home/.config" sh -c '
    . "$1"
    verify_sums "$2/SHA256SUMS" "$2/SHA256SUMS.sig" "$3" "$4" "$5" "$6"' sh "$script" "$d" "$rel" "$keys" "$W/work" "$bin" 2>&1) || rc=$?
  [ "$rc" = "$want" ] || fail "$name: exit $rc, want $want: $out"
  case $out in *"$msg"*) ;; *) fail "$name: output lacks \"$msg\": $out" ;; esac
  pass "$name"
}

mkrel "$W/r-dev" node-v0.2.0 dev
mkrel "$W/r-prod" node-v0.2.0 prod
mkrel "$W/r-dual" node-v0.2.0 dev prod
mkrel "$W/r-other" node-v0.2.0 other
mkrel "$W/r-old" node-v0.1.0 dev

echo "== openssl"
check "dev-signed, trusting {dev}" 0 "signed by $(kid "$DEV")" "$W/r-dev" node-v0.2.0 "$DEV"
check "dev-signed, trusting {dev, prod}" 0 "signed by $(kid "$DEV")" "$W/r-dev" node-v0.2.0 "$DEV $PROD"
check "prod-signed, trusting {dev, prod}" 0 "signed by $(kid "$PROD")" "$W/r-prod" node-v0.2.0 "$DEV $PROD"
check "dual-signed, trusting {dev, prod}" 0 "signed by $(kid "$DEV") $(kid "$PROD")" "$W/r-dual" node-v0.2.0 "$DEV $PROD"
check "dual-signed, old client trusting {dev}" 0 "signed by $(kid "$DEV")" "$W/r-dual" node-v0.2.0 "$DEV"
check "dual-signed, new client trusting {prod}" 0 "signed by $(kid "$PROD")" "$W/r-dual" node-v0.2.0 "$PROD"
check "release unknown (GitHub latest): the signed name is used" 0 "release node-v0.2.0" "$W/r-dev" "" "$DEV"
check "unknown key refused" 1 "signed only by keys this installer does not trust" "$W/r-other" node-v0.2.0 "$DEV $PROD"
check "retired dev key refused by a prod-only client" 1 "does not trust" "$W/r-dev" node-v0.2.0 "$PROD"
check "no trusted keys at all" 1 "does not trust" "$W/r-dev" node-v0.2.0 ""
check "another release's signature refused" 1 "is for release node-v0.1.0, not node-v0.2.0" "$W/r-old" node-v0.2.0 "$DEV"
check "mislabelled key refused" 1 "wrong key given" "$W/r-dev" node-v0.2.0 "$(kid "$DEV")=${PROD#*=}"

cp -R "$W/r-dual" "$W/r-tampered"
printf '%064d  evil\n' 0 >>"$W/r-tampered/SHA256SUMS"
check "tampered SHA256SUMS refused" 1 "does not verify" "$W/r-tampered" node-v0.2.0 "$DEV $PROD"
cp -R "$W/r-dev" "$W/r-relabel"
sed -i.bak 's/^release node-v0.2.0$/release node-v0.3.0/' "$W/r-relabel/SHA256SUMS.sig"
check "relabelled release refused" 1 "does not verify" "$W/r-relabel" node-v0.3.0 "$DEV"
cp -R "$W/r-dual" "$W/r-badsig"
python3 - "$W/r-badsig/SHA256SUMS.sig" "$(kid "$PROD")" <<'PY'
import sys
p, kid = sys.argv[1], sys.argv[2]
lines = open(p).read().splitlines()
lines = [l if not l.startswith("sig " + kid) else "sig " + kid + " " + "A" * 86 + "==" for l in lines]
open(p, "w").write("\n".join(lines) + "\n")
PY
check "a bad signature by a trusted key is refused even next to a good one" 1 "does not verify" "$W/r-badsig" node-v0.2.0 "$DEV $PROD"
check "  … but ignored when that key is not trusted" 0 "signed by $(kid "$DEV")" "$W/r-badsig" node-v0.2.0 "$DEV"
printf 'not a signature file\n' >"$W/r-tampered/SHA256SUMS.sig"
check "garbage SHA256SUMS.sig refused" 1 "not an aigw-sha256sums-v1 signature file" "$W/r-tampered" node-v0.2.0 "$DEV"

echo "== the --publisher filter"
out=$(AIGW_INSTALL_LIB=1 sh -c '. "$1"; trusted_keys "" "$2 $3" "" "$4"' sh "$script" "$DEV" "$PROD" "$(kid "$PROD")")
[ "$out" = "$PROD" ] || fail "trusted_keys with --publisher $(kid "$PROD"): $out"
out=$(AIGW_INSTALL_LIB=1 sh -c '. "$1"; trusted_keys "$2" "" "$3" ""' sh "$script" "$OTHER" "$DEV")
[ "$out" = "$OTHER $DEV" ] || fail "trusted_keys --publisher-key + built-in: $out"
out=$(AIGW_INSTALL_LIB=1 sh -c '. "$1"; trusted_keys "$2" "" "$3" "$4"' sh "$script" "$OTHER" "$DEV" "$(kid "$PROD")")
[ "$out" = "$OTHER" ] || fail "trusted_keys: --publisher-key is kept, the filter drops built-in keys not listed: $out"
out=$(AIGW_INSTALL_LIB=1 sh -c '. "$1"; trusted_keys "" "$2" "$3" ""' sh "$script" "$PROD" "$DEV")
[ "$out" = "$PROD" ] || fail "trusted_keys: the hub's keys replace the built-in ones: $out"
# the built-in keys: the project's release key, never the DEV key (off by default, as on the hub); each one is
# KEYID=BASE64 with the right keyId and is a seed key (server/seed/keys/*.pub)
builtin=$(sed -n "s/^BUILTIN_PUBLISHER_KEYS='\(.*\)'\$/\1/p" "$script")
[ -n "$builtin" ] || fail "install.sh has no BUILTIN_PUBLISHER_KEYS line"
case " $builtin " in
  *" 9f0a19140a5e6b4f=$(tr -d '\n' <"$repo/server/seed/keys/kinherd-release.pub") "*) ;;
  *) fail "install.sh's built-in keys lack the release key server/seed/keys/kinherd-release.pub" ;;
esac
case " $builtin " in
  *" 9f5f41fe560113f7="*) fail "install.sh trusts the DEV key by default" ;;
esac
for k in $builtin; do
  b=${k#*=}
  [ "$(kid "$k")" = "$(python3 -c 'import base64,hashlib,sys; print(hashlib.sha256(base64.b64decode(sys.argv[1])).hexdigest()[:16])' "$b")" ] ||
    fail "built-in key $k: wrong keyId"
  cat "$repo"/server/seed/keys/*.pub | tr -d ' ' | grep -qxF "$b" || fail "built-in key $(kid "$k") is not in server/seed/keys/*.pub"
done
pass "trusted keys: --publisher filter, --publisher-key always kept, hub keys over built-in, built-in keys = seed keys, release key in, DEV out"

echo "== versions and downgrades"
while read -r a b want; do
  rc=0
  AIGW_INSTALL_LIB=1 sh -c '. "$1"; version_older "$2" "$3"' sh "$script" "$a" "$b" || rc=$?
  [ "$rc" = "$want" ] || fail "version_older $a $b = $rc, want $want"
done <<'EOF'
0.1.0 0.2.0 0
0.2.0 0.1.0 1
0.1.0 0.1.0 1
node-v0.1.9 0.1.10 0
node-v0.10.0 0.9.9 1
1.0.0-rc.1 1.0.0 0
1.0.0 1.0.0-rc.1 1
1.0.0-rc.1 1.0.0-rc.2 0
0.2.9 0.2.10 0
0.2.10 0.2.9 1
0.3.0-rc.9 0.3.0-rc.10 0
0.3.0-rc.10 0.3.0-rc.9 1
0.3.0-rc.1 0.3.0 0
0.3.0 0.3.0-rc.1 1
1.0.0-alpha 1.0.0-alpha.1 0
1.0.0-alpha.1 1.0.0-alpha.beta 0
1.0.0-alpha.beta 1.0.0-beta 0
1.0.0-beta 1.0.0-beta.2 0
1.0.0-beta.2 1.0.0-beta.11 0
1.0.0-beta.11 1.0.0-rc.1 0
1.0.0-rc.1 1.0.0 0
1.0.0-beta.11 1.0.0-beta.2 1
1.0.0-1 1.0.0-alpha 0
1.0.0-alpha 1.0.0-1 1
1.0.0-rc.1 1.0.0-rc.1 1
1.0.0+build.5 1.0.0 1
0.2.0 0.10.0 0
garbage 1.0.0 2
1.2 1.2.3 2
1.0.0- 1.0.0 2
1.0.0-rc..1 1.0.0 2
1.0.0-rc.1$x 1.0.0 2
EOF
pass "version_older"
# shellcheck disable=SC2016 # the fake binary's own $1
printf '#!/bin/sh\n[ "$1" = version ] && echo 0.2.0\n' >"$W/node-0.2.0" && chmod +x "$W/node-0.2.0"
downgrade() { # downgrade RELEASE ALLOW: run no_downgrade against an installed 0.2.0
  AIGW_INSTALL_LIB=1 sh -c '. "$1"; no_downgrade "$2" "$3" "$4"' sh "$script" "$1" "$W/node-0.2.0" "$2" 2>&1
}
out=$(downgrade node-v0.1.0 0) && fail "downgrade 0.2.0 → 0.1.0 accepted: $out"
case $out in *"refusing to downgrade"*) ;; *) fail "downgrade message: $out" ;; esac
out=$(downgrade node-v0.1.0 1) || fail "--allow-downgrade refused: $out"
case $out in *WARNING*) ;; *) fail "--allow-downgrade without a warning: $out" ;; esac
downgrade node-v0.2.0 0 >/dev/null || fail "reinstalling the same version refused"
downgrade node-v0.3.0 0 >/dev/null || fail "upgrade refused"
downgrade node-v0.2.10 0 >/dev/null || fail "0.2.10 over 0.2.0 refused"
out=$(downgrade node-vlatest 0) && fail "an unparseable release accepted: $out"
case $out in *"cannot compare"*"refusing"*) ;; *) fail "unparseable release message: $out" ;; esac
downgrade node-vlatest 1 >/dev/null || fail "--allow-downgrade does not override an unparseable release"
AIGW_INSTALL_LIB=1 sh -c '. "$1"; no_downgrade node-v0.1.0 /nonexistent 0' sh "$script" || fail "fresh install refused"
pass "no_downgrade: older and unparseable refused unless --allow-downgrade, same/newer/fresh accepted"
grep -q 'verify-sums --own-keys=false' "$script" || fail "install.sh lets the installed kinherd-node add its own keys"
pass "the installed-kinherd-node verifier gets --own-keys=false"

echo "== no openssl: an installed kinherd-node verifies"
check "installed kinherd-node, dual-signed, trusting {prod}" 0 "checked with the installed" "$W/r-dual" node-v0.2.0 "$PROD" "$W/kinherd-node" /nonexistent
check "installed kinherd-node, tampered SHA256SUMS" 1 "does not verify" "$W/r-badsig" node-v0.2.0 "$DEV $PROD" "$W/kinherd-node" /nonexistent
check "installed kinherd-node, unknown key" 1 "does not verify" "$W/r-other" node-v0.2.0 "$DEV $PROD" "$W/kinherd-node" /nonexistent
printf '#!/bin/sh\necho "unknown command" >&2; exit 2\n' >"$W/old-kinherd-node" && chmod +x "$W/old-kinherd-node"
check "a kinherd-node without verify-sums is not a verifier" 2 "" "$W/r-dev" node-v0.2.0 "$DEV" "$W/old-kinherd-node" /nonexistent
check "no verifier at all" 2 "" "$W/r-dev" node-v0.2.0 "$DEV" "" /nonexistent
if [ -x /usr/bin/openssl ] && ! /usr/bin/openssl version | grep -q '^OpenSSL [3-9]'; then
  check "an openssl without Ed25519 ($(/usr/bin/openssl version)) fails its self-test" 2 "" "$W/r-dev" node-v0.2.0 "$DEV" "" /usr/bin/openssl
fi

if [ "$(uname -s)" = Darwin ]; then
  echo "== macOS $(sw_vers -productVersion), no OpenSSL 3: the Security framework"
  OSASCRIPT=/usr/bin/osascript
  check "dual-signed, trusting {dev, prod}" 0 "signed by $(kid "$DEV") $(kid "$PROD") (release node-v0.2.0; checked with macOS)" "$W/r-dual" node-v0.2.0 "$DEV $PROD" "" /usr/bin/openssl
  check "no openssl at all" 0 "checked with macOS" "$W/r-dev" node-v0.2.0 "$DEV" "" /nonexistent
  check "unknown key refused" 1 "signed only by keys this installer does not trust" "$W/r-other" node-v0.2.0 "$DEV $PROD" "" /usr/bin/openssl
  check "mislabelled key refused" 1 "wrong key given" "$W/r-dev" node-v0.2.0 "$(kid "$DEV")=${PROD#*=}" "" /usr/bin/openssl
  check "another release's signature refused" 1 "is for release node-v0.1.0" "$W/r-old" node-v0.2.0 "$DEV" "" /usr/bin/openssl
  check "relabelled release refused" 1 "does not verify" "$W/r-relabel" node-v0.3.0 "$DEV" "" /usr/bin/openssl
  check "a bad signature by a trusted key is refused even next to a good one" 1 "does not verify" "$W/r-badsig" node-v0.2.0 "$DEV $PROD" "" /usr/bin/openssl
  OSASCRIPT=/nonexistent
fi

echo "== installs on a Mac"
mkdir "$W/mac-bin"
# shellcheck disable=SC2016 # the stand-ins' own $
printf '#!/bin/sh\ncase ${1:-} in -m) echo arm64 ;; *) echo Darwin ;; esac\n' >"$W/mac-bin/uname"
# shellcheck disable=SC2016
printf '#!/bin/sh\necho "${MACOS:-14.5}"\n' >"$W/mac-bin/sw_vers"
chmod +x "$W/mac-bin/uname" "$W/mac-bin/sw_vers"
# the real thing where there is one: the tools of a plain Mac, no Homebrew, no command line tools needed
if [ "$(uname -s)" = Darwin ]; then MACPATH=/usr/bin:/bin SIGCHECK=macOS; else MACPATH=$W/mac-bin:$PATH SIGCHECK=openssl; fi

mkmac() { # mkmac DIR VERSION KEY: a signed release with a stand-in for the node of a Mac, which notes its calls
  mkdir -p "$1"
  for a in arm64 amd64; do
    # shellcheck disable=SC2016
    printf '#!/bin/sh\n# %s %s\necho "$*" >>"$HOME/calls"\n[ "$1" != version ] || echo %s\n' "$a" "$2" "$2" >"$1/kinherd-node-darwin-$a"
  done
  cp "$script" "$1/install.sh"
  (cd "$1" && shasum -a 256 -- * >SHA256SUMS)
  "$W/aigw" release manifest -release "node-v$2" "$1" >/dev/null
  "$W/aigw" release sign-sums -key "$W/keys/$3.key" "$1" >/dev/null
}
macrun() { # macrun HOME DIR VERSION [OPTION]...: the installer with that HOME
  local home=$1 d=$2 v=$3; shift 3
  mkdir -p "$home"
  env -i PATH="$MACPATH" HOME="$home" TMPDIR="$W" ${MACOS:+"MACOS=$MACOS"} ${AIGW_OPENSSL:+"AIGW_OPENSSL=$AIGW_OPENSSL"} ${AIGW_OSASCRIPT:+"AIGW_OSASCRIPT=$AIGW_OSASCRIPT"} \
    sh "$script" --base-url "file://$d" --version "node-v$v" --publisher "$(kid "$DEV")" --publisher-key "$DEV" --no-pair "$@" 2>&1
}
macrefuses() { # macrefuses NAME TEXT DIR: a new Mac refuses the release and has nothing afterwards
  local out
  out=$(macrun "$W/mac-new" "$3" 0.4.0) && fail "$1: installed: $out"
  case $out in *"$2"*) ;; *) fail "$1: output lacks \"$2\": $out" ;; esac
  [ -z "$(ls -A "$W/mac-new")" ] || fail "$1: left $(find "$W/mac-new")"
  pass "$1"
}
mkmac "$W/m-0.3.9" 0.3.9 dev
mkmac "$W/m-0.4.0" 0.4.0 dev
mkmac "$W/m-other" 0.4.0 other

H=$W/mac-home BIN=$W/mac-home/.local/bin/kinherd-node
out=$(macrun "$H" "$W/m-0.3.9" 0.3.9) || fail "install: $out"
for want in "checked with $SIGCHECK" "kinherd-node 0.3.9" "Installing the launchd agent" "A Mac does not update itself" ".zprofile"; do
  case $out in *"$want"*) ;; *) fail "install: output lacks \"$want\": $out" ;; esac
done
[ "$(grep -c '^install-service$' "$H/calls")" = 1 ] || fail "install: $(cat "$H/calls")"
[ ! -e "$H/.local/lib" ] || fail "a Mac got the TFLite folder"
pass "a new Mac: installed, service asked for"
mkdir -p "$H/.config/aigw-node" && echo '{"idleMinutes":0}' >"$H/.config/aigw-node/config.json"
: >"$H/calls"
out=$(macrun "$H" "$W/m-0.4.0" 0.4.0) || fail "newer over older: $out"
[ "$("$BIN" version)" = 0.4.0 ] || fail "newer over older: $out"
grep -q '^install-service --restart$' "$H/calls" || fail "newer over older, calls: $(cat "$H/calls")"
[ "$(cat "$H/.config/aigw-node/config.json")" = '{"idleMinutes":0}' ] || fail "the settings changed"
pass "run again with a newer release: replaced, service restarted, settings kept"
out=$(macrun "$H" "$W/m-0.3.9" 0.3.9) && fail "older over newer installed: $out"
case $out in *"refusing to downgrade"*) ;; *) fail "older over newer: $out" ;; esac
[ "$("$BIN" version)" = 0.4.0 ] || fail "older over newer: replaced"
pass "run again with an older release: refused"

# paired, and the node started by hand: the line brings no agent that would start a second one
H=$W/mac-hand BIN=$W/mac-hand/.local/bin/kinherd-node
out=$(macrun "$H" "$W/m-0.3.9" 0.3.9 --no-service) || fail "install without the service: $out"
mkdir -p "$H/.config/aigw-node" && echo '{}' >"$H/.config/aigw-node/credentials.json"
out=$(macrun "$H" "$W/m-0.4.0" 0.4.0) || fail "newer, without an agent: $out"
[ "$("$BIN" version)" = 0.4.0 ] || fail "newer, without an agent: $out"
! grep -q install-service "$H/calls" || fail "an agent nobody asked for: $(cat "$H/calls")"
case $out in *"none added: start the node again by hand"*"$BIN run --always"*"$BIN install"*) ;; *) fail "without an agent: $out" ;; esac
pass "run again on a paired Mac without an agent: replaced, no agent added"
for agent in dev.kinherd.node org.example.aigw-node; do
  rm -rf "$H/Library"; mkdir -p "$H/Library/LaunchAgents"; : >"$H/Library/LaunchAgents/$agent.plist"; : >"$H/calls"
  out=$(macrun "$H" "$W/m-0.4.0" 0.4.0) || fail "with the agent $agent: $out"
  grep -q '^install-service$' "$H/calls" || fail "with the agent $agent, calls: $(cat "$H/calls")"
done
pass "run again on a paired Mac with an agent, the old name too: agent refreshed"

cp -R "$W/m-0.4.0" "$W/m-file"; for a in arm64 amd64; do echo '# evil' >>"$W/m-file/kinherd-node-darwin-$a"; done
macrefuses "a changed file" "checksum mismatch for kinherd-node-darwin-" "$W/m-file"
cp -R "$W/m-file" "$W/m-sums"; (cd "$W/m-sums" && shasum -a 256 install.sh kinherd-node-* >SHA256SUMS)
macrefuses "a changed file with its new checksum" "does not verify" "$W/m-sums"
cp -R "$W/m-0.4.0" "$W/m-sig"
sed -i.bak "s/^sig \([0-9a-f]*\) .*/sig \1 $(printf 'A%.0s' $(seq 86))==/" "$W/m-sig/SHA256SUMS.sig"
macrefuses "a changed signature" "does not verify" "$W/m-sig"
macrefuses "another publisher's signature" "signed only by keys this installer does not trust" "$W/m-other"
cp -R "$W/m-0.4.0" "$W/m-none"; rm "$W/m-none/SHA256SUMS.sig"
macrefuses "no signature" "has no SHA256SUMS.sig" "$W/m-none"
AIGW_OPENSSL=/nonexistent AIGW_OSASCRIPT=/nonexistent macrefuses "a Mac that cannot check signatures" "cannot check the release signature: that takes macOS 14 or newer" "$W/m-0.4.0"
mkrel "$W/m-linux" node-v0.4.0 dev
macrefuses "a release without a Mac node" "this release has no node for a Mac" "$W/m-linux"
MACPATH=$W/mac-bin:$MACPATH MACOS=12.7 macrefuses "an older macOS" "kinherd-node needs macOS 13 or newer" "$W/m-0.4.0"
echo "all install.sh verification checks passed"
