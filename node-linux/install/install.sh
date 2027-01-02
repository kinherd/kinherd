#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# One-command installer for the Kinherd node (kinherd-node) on Linux and macOS, as your own user (never root):
#
#   curl -fsSL https://<your hub>/install.sh | sh          (the hub serves this script, its release files and updates)
#   curl -fsSLk https://<hub LAN address>:8443/install.sh | sh -s -- --cert-sha256 <LAN fingerprint>
#   curl -fsSL https://github.com/kinherd/kinherd/releases/latest/download/install.sh | sh -s -- --publisher <your keyId> \
#     --publisher-key <release key>      (keyId=publicKey of the project, docs/RELEASE-KEYS.md)
#   curl -fsSL …/install.sh | sh -s -- --hub https://ai.example.org --publisher 5fc1404cb1ab66a5
#   curl -fsSL …/install.sh | sh -s -- --uninstall
# (The install.sh of a GitHub release is listed in the release's signed SHA256SUMS. Piped to sh it runs unchecked; to
# check it before you run it, see docs/UPDATES.md, "Checking install.sh before running it".)
#
# It detects the system, the architecture (amd64, arm64) and on Linux the C library, downloads the kinherd-node binary
# and on Linux a prebuilt TensorFlow Lite C library for it from the release, checks the publisher's signature on the
# release's SHA256SUMS (SHA256SUMS.sig) and the files against it, installs them
# under ~/.local (bin/kinherd-node, lib/aigw-node/libtensorflowlite_c.so), pairs the node with your hub, installs the
# service (systemd user unit, launchd agent on macOS) and prints the node's status; `kinherd-node up` then adds chat
# models and waits until the node is online (the three commands pair, install, up). Run again, it replaces an older
# version and keeps the pairing and the settings. See node-linux/README.md and docs/QUICKSTART.md.
#
# Options (each also as an environment variable; KINHERD_X wins over AIGW_X, both work):
#   --hub URL            AIGW_HUB          the hub to pair with; without it the node looks for a hub on the local
#                                          network (mDNS, `kinherd-node pair` without --hub)
#   --publisher KEYID    AIGW_PUBLISHER    trusted publisher keyId (repeatable; comma-separated in the env)
#   --code CODE          AIGW_PAIR_CODE    redeem a pairing code instead of the device flow
#   --name NAME          AIGW_NODE_NAME    node name to suggest to the hub
#   --cert-sha256 HEX    AIGW_HUB_CERT_SHA256  pin a self-signed hub certificate
#   --fingerprint FP     AIGW_HUB_FINGERPRINT  without --hub: pick the discovered hub with this fingerprint (the
#                                          dashboard's Add device page shows it) instead of asking
#   --version TAG        AIGW_VERSION      release tag (node-v0.2.0); default: the latest release
#   --base-url URL       AIGW_RELEASE_URL  where the release files are (https://, http:// or file://); needs --version
#   --allow-downgrade                      install a release older than the kinherd-node already installed
#   --no-pair, --no-service                skip those steps
#   --uninstall                            stop the node and remove everything this script installed
#   (no option)          AIGW_REPO_URL     the GitHub repository with the releases (default https://github.com/kinherd/kinherd)
set -eu

# KINHERD_* variables win over the AIGW_* names below (the names from before the rename, which keep working).
for _n in $(env | sed -n 's/^KINHERD_\([A-Z0-9_]*\)=.*/\1/p'); do
  eval "AIGW_$_n=\${KINHERD_$_n}"; export "AIGW_$_n"
done

# Where releases are when neither a hub nor --base-url says otherwise: AIGW_REPO_URL, default the project's repository.
REPO_URL=${AIGW_REPO_URL:-https://github.com/kinherd/kinherd}

# Defaults a hub fills in when it serves this script (GET /install.sh, docs/UPDATES.md); empty in the GitHub copy.
HUB_DEFAULT=''
HUB_CERT_DEFAULT=''
PUBLISHER_DEFAULT=''
RELEASE_DEFAULT=''
RELEASE_URL_DEFAULT=''
PUBLISHER_KEYS_DEFAULT=''

# Publisher keys (keyId=base64) this script trusts for SHA256SUMS.sig when the hub that served it filled in none
# (a copy from GitHub, or a hub with no publisher key): the project's release key, server/seed/keys/kinherd-release.pub
# (docs/RELEASE-KEYS.md). The DEV publisher key (9f5f41fe560113f7) is not trusted by default, as on the hub
# (AIGW_TRUST_DEV_KEY): pass --publisher-key 9f5f41fe560113f7=<server/seed/keys/dev-publisher.pub> for a DEV-signed
# release.
BUILTIN_PUBLISHER_KEYS='9f0a19140a5e6b4f=pyLCPF8B4oOgjjC862jG9FvT3i1i/zNeVjBX8SnMIck='

say() { printf '%s\n' "$*"; }
step() { printf '\n==> %s\n' "$*"; }
die() { printf 'install.sh: %s\n' "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
usage: install.sh [options]        (curl -fsSL …/install.sh | sh -s -- [options])

  --hub URL           hub to pair with (default: find one on the local network)    env AIGW_HUB
  --publisher KEYID   trusted publisher keyId, repeatable                           env AIGW_PUBLISHER (a,b)
  --publisher-key K   also trust publisher key KEYID=BASE64 for SHA256SUMS.sig      env AIGW_PUBLISHER_KEYS (a b)
  --allow-downgrade   install a release older than the installed kinherd-node        env AIGW_ALLOW_DOWNGRADE=1
  --allow-unsigned    install a release without SHA256SUMS.sig, or on a machine    env AIGW_ALLOW_UNSIGNED=1
                      that cannot check it (sha256 checks only: not recommended)
  --code CODE         redeem a pairing code instead of the device flow             env AIGW_PAIR_CODE
  --name NAME         node name to suggest to the hub                              env AIGW_NODE_NAME
  --cert-sha256 HEX   pin a self-signed hub certificate                            env AIGW_HUB_CERT_SHA256
  --fingerprint FP    without --hub: the discovered hub to pair with, unasked      env AIGW_HUB_FINGERPRINT
  --version TAG       release tag, e.g. node-v0.2.0 (default: latest)              env AIGW_VERSION
  --base-url URL      release files location (https://, http://, file://; with --version)  env AIGW_RELEASE_URL
  --no-pair           install only
  --no-service        do not install the service (systemd user unit, launchd agent)
  --uninstall         stop the node and remove everything it installed
EOF
}

# ---- downloads ----

# pinned_ok URL: the hub at URL presents the certificate pinned with --cert-sha256 (a self-signed LAN hub). Without
# openssl it cannot be checked here; the downloads are still checked against SHA256SUMS and pairing checks the pin.
pinned_ok() {
  hostport=${1#https://}; hostport=${hostport%%/*}
  case $hostport in *:*) ;; *) hostport=$hostport:443 ;; esac
  command -v openssl >/dev/null 2>&1 || { say "    (no openssl: cannot check the hub certificate pin before downloading)"; return 0; }
  got=$(openssl s_client -connect "$hostport" </dev/null 2>/dev/null | openssl x509 -outform DER 2>/dev/null | sha256_stdin)
  [ "$got" = "$pin" ] || die "the hub at $hostport presents certificate $got, not the pinned $pin"
}

sha256_stdin() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 | cut -d' ' -f1
  else openssl dgst -sha256 -r | cut -d' ' -f1; fi
}

fetch() { # fetch URL FILE
  case $1 in
    file://*) cp "${1#file://}" "$2" ;;
    *)
      k=
      case $1 in https://*) [ -z "${pin:-}" ] || k=-k ;; esac # self-signed LAN hub: the pin replaces the CA check
      if command -v curl >/dev/null 2>&1; then
        # shellcheck disable=SC2086
        curl -fsSL $k --proto '=https,http' --retry 3 -o "$2" "$1"
      elif command -v wget >/dev/null 2>&1; then
        if [ -n "$k" ]; then wget -q --no-check-certificate -O "$2" "$1"; else wget -q -O "$2" "$1"; fi
      else
        die "needs curl or wget"
      fi
      ;;
  esac
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 -r "$1" | cut -d' ' -f1
  else
    die "needs sha256sum, shasum or openssl to verify downloads"
  fi
}

verify() { # verify FILE NAME SUMS
  want=$(awk -v n="$2" '$2 == n || $2 == "*" n { print $1; exit }' "$3")
  [ -n "$want" ] || die "$2 is not listed in SHA256SUMS"
  got=$(sha256_of "$1")
  [ "$got" = "$want" ] || die "checksum mismatch for $2 (expected $want, got $got); nothing was installed"
  say "    $2: sha256 ok"
}

# ---- checks ----

# ---- SHA256SUMS.sig (docs/UPDATES.md, "Signed SHA256SUMS"): Ed25519 by a trusted publisher key over
#   "aigw-sha256sums-v1\nrelease <release>\n" + SHA256SUMS
# Verifiers, in order: openssl 3, the Security framework of macOS (each is first tried on an RFC 8032 test vector), a
# kinherd-node installed earlier (it was verified when it was installed). Never the binary being installed: its hash
# comes from the very SHA256SUMS it would vouch for.

OPENSSL=${AIGW_OPENSSL:-openssl}
OSASCRIPT=${AIGW_OSASCRIPT:-/usr/bin/osascript}
SUMS_HEADER=aigw-sha256sums-v1

# check_NAME PUB SIG FILE WORKDIR: is SIG the Ed25519 signature of FILE by PUB (both base64)?
check_openssl() {
  command -v "$OPENSSL" >/dev/null 2>&1 || return 1
  printf '%s\n%s\n%s\n' '-----BEGIN PUBLIC KEY-----' "MCowBQYDK2VwAyEA$1" '-----END PUBLIC KEY-----' >"$4/key.pem"
  printf '%s' "$2" | "$OPENSSL" base64 -d -A >"$4/sig.bin" 2>/dev/null || return 1
  "$OPENSSL" pkeyutl -verify -pubin -inkey "$4/key.pem" -rawin -in "$3" -sigfile "$4/sig.bin" >/dev/null 2>&1
}

# A plain Mac has LibreSSL, which cannot do this. Apple's Security framework can from macOS 14 on, but the key type
# ("105": kSecAttrKeyTypeEd25519) and the algorithm are not in Apple's public headers.
# shellcheck disable=SC2016 # JavaScript: the $ are its own
MACOS_ED25519='
ObjC.import("Foundation"); ObjC.import("Security");
function run([pub, sig, file]) {
  const data = (s) => $.NSData.alloc.initWithBase64EncodedStringOptions(s, 0);
  const key = $.SecKeyCreateWithData(data(pub), $({ type: "105", kcls: "0" }), null);
  return $.SecKeyVerifySignature(key, $("algid:sign:EdDSA:message-Curve25519:SHA512"),
    $.NSData.dataWithContentsOfFile(file), data(sig), null) ? "good" : "bad";
}'
check_macOS() {
  [ "$("$OSASCRIPT" -l JavaScript -e "$MACOS_ED25519" "$1" "$2" "$3" 2>/dev/null </dev/null)" = good ]
}

ed25519_works() { # ed25519_works NAME WORKDIR: does check_NAME accept a good signature and refuse another message?
  # RFC 8032 section 7.1, test 2: message 0x72
  t_pub=PUAXw+hDiVqStwqnTRt+vJyYLM8uxJaMwM1V8Sr0Zgw=
  t_sig=kqAJqfDUyrhyDoILX2QlQKKye1QWUD+Ps3YiI+vbadoIWsHkPhWZbkWPNhPQ8R2MOHsurrQwKu6wDSkWErsMAA==
  printf r >"$2/rfc8032.msg"
  printf s >"$2/rfc8032.bad"
  "check_$1" $t_pub $t_sig "$2/rfc8032.msg" "$2" && ! "check_$1" $t_pub $t_sig "$2/rfc8032.bad" "$2"
}

unbase64() { # stdin to stdout
  if command -v "$OPENSSL" >/dev/null 2>&1; then "$OPENSSL" base64 -d -A; else base64 -D; fi
}

is_hex16() { case $1 in *[!0-9a-f]*) return 1 ;; esac; [ ${#1} -eq 16 ]; }

sums_release() { # sums_release SIG: the release SHA256SUMS.sig names (checked format)
  [ "$(sed -n 1p "$1")" = "$SUMS_HEADER" ] || die "SHA256SUMS.sig: not an $SUMS_HEADER signature file"
  r=$(sed -n 2p "$1")
  case $r in "release "*) r=${r#release } ;; *) die "SHA256SUMS.sig: second line must be \"release <name>\"" ;; esac
  case $r in '' | *[!A-Za-z0-9._+-]* | [!A-Za-z0-9]*) die "SHA256SUMS.sig: bad release name" ;; esac
  printf '%s' "$r"
}

signers() { # signers SUMS SIG RELEASE KEYS WORKDIR NAME: prints the keyIds that signed, checked with check_NAME
  { printf '%s\nrelease %s\n' "$SUMS_HEADER" "$3"; cat "$1"; } >"$5/sums.msg"
  sed -n '3,$p' "$2" >"$5/sums.sigs"
  good='' unknown=''
  while read -r tag kid sig rest; do
    { [ "$tag" = sig ] && is_hex16 "$kid" && [ -n "$sig" ] && [ -z "$rest" ]; } || die "SHA256SUMS.sig: bad line \"$tag $kid …\""
    pub=
    for k in $4; do [ "${k%%=*}" != "$kid" ] || pub=${k#*=}; done
    if [ -z "$pub" ]; then unknown="$unknown $kid"; continue; fi
    [ ${#pub} -eq 44 ] || die "publisher key $kid: not a base64 Ed25519 key"
    got=$(printf '%s' "$pub" | unbase64 | sha256_stdin | cut -c1-16)
    [ "$got" = "$kid" ] || die "publisher key $kid: its keyId is $got (wrong key given for $kid)"
    "check_$6" "$pub" "$sig" "$5/sums.msg" "$5" ||
      die "SHA256SUMS.sig: the signature by trusted key $kid does not verify (tampered release?); nothing was installed"
    good="$good $kid"
  done <"$5/sums.sigs"
  [ -n "$good" ] || die "SHA256SUMS.sig is signed only by keys this installer does not trust ($unknown ); trusted:$(for k in $4; do printf ' %s' "${k%%=*}"; done). Pass --publisher-key KEYID=BASE64 for a key you trust"
  printf '%s' "${good# }"
}

# version_older A B: is version A older than B, by SemVer 2.0 precedence (MAJOR.MINOR.PATCH[-pre][+build], an optional
# node-v/v prefix; build metadata ignored)? 0 older, 1 not older, 2 when either does not parse.
version_older() {
  a=${1#node-}; a=${a#v}; a=${a%%+*}
  b=${2#node-}; b=${b#v}; b=${b%%+*}
  ac=${a%%-*} bc=${b%%-*} ap='' bp=''
  [ "$ac" = "$a" ] || { ap=${a#*-}; [ -n "$ap" ] || return 2; }
  [ "$bc" = "$b" ] || { bp=${b#*-}; [ -n "$bp" ] || return 2; }
  for v in "$ac" "$bc"; do
    case $v in *[!0-9.]* | .* | *. | *..*) return 2 ;; esac
    [ "$(printf '%s' "$v" | tr -cd . | wc -c)" -eq 2 ] || return 2
  done
  for v in "$ap" "$bp"; do
    case $v in *[!0-9A-Za-z.-]* | .* | *. | *..*) return 2 ;; esac
  done
  old_ifs=$IFS; IFS=.
  # shellcheck disable=SC2086 # split on dots
  set -- $ac $bc
  IFS=$old_ifs
  for i in 1 2 3; do
    eval "x=\$$i y=\$$((i + 3))"
    # shellcheck disable=SC2154 # x and y are set by the eval
    [ "$x" -eq "$y" ] || { [ "$x" -lt "$y" ]; return; }
  done
  [ "$ap" != "$bp" ] || return 1
  [ -n "$ap" ] || return 1 # a release is newer than its pre-releases
  [ -n "$bp" ] || return 0
  prerelease_older "$ap" "$bp"
}

# prerelease_older A B: SemVer pre-release precedence of two different, valid pre-release strings: identifiers left
# to right; numeric ones numerically, numeric before alphanumeric, others in ASCII order; a prefix is older.
prerelease_older() {
  ra=$1 rb=$2
  while :; do
    [ -n "$ra" ] || return 0 # A ran out first: fewer identifiers, older
    [ -n "$rb" ] || return 1
    x=${ra%%.*} y=${rb%%.*}
    case $ra in *.*) ra=${ra#*.} ;; *) ra='' ;; esac
    case $rb in *.*) rb=${rb#*.} ;; *) rb='' ;; esac
    [ "$x" != "$y" ] || continue
    xn=0 yn=0
    case $x in *[!0-9]*) ;; *) xn=1 ;; esac
    case $y in *[!0-9]*) ;; *) yn=1 ;; esac
    if [ $xn = 1 ] && [ $yn = 1 ]; then
      # numerically, as strings of digits: no integer overflow, leading zeros ignored
      x=$(printf '%s' "$x" | sed 's/^0*//') y=$(printf '%s' "$y" | sed 's/^0*//')
      [ ${#x} -eq ${#y} ] || { [ ${#x} -lt ${#y} ]; return; }
      [ "$x" != "$y" ] || continue
    elif [ $xn = 1 ]; then return 0
    elif [ $yn = 1 ]; then return 1
    fi
    [ "$(printf '%s\n%s\n' "$x" "$y" | LC_ALL=C sort | head -n1)" = "$x" ]
    return
  done
}

# no_downgrade RELEASE INSTALLED_BIN ALLOW: refuse a signed release older than the kinherd-node already installed (an
# attacker who controls the download location can only offer old signed releases; this stops that)
no_downgrade() {
  [ -x "$2" ] || return 0
  have=$("$2" version 2>/dev/null) || return 0
  rc=0
  version_older "$1" "$have" || rc=$?
  case $rc in
    0) [ "$3" = 1 ] || die "release $1 is older than the installed kinherd-node $have; refusing to downgrade (--allow-downgrade if you mean it)"
       say "    WARNING: downgrading kinherd-node $have to $1 (--allow-downgrade)" ;;
    1) ;;
    *) [ "$3" = 1 ] || die "cannot compare release $1 with the installed kinherd-node $have (not MAJOR.MINOR.PATCH[-pre]); refusing it as a possible downgrade (--allow-downgrade if you mean it)"
       say "    WARNING: cannot compare release $1 with the installed kinherd-node $have; installing anyway (--allow-downgrade)" ;;
  esac
}

# verify_sums SUMS SIG RELEASE KEYS WORKDIR INSTALLED_BIN: dies unless a trusted key signed SUMS
verify_sums() {
  r=$(sums_release "$2") || exit 1
  [ -z "$3" ] || [ "$r" = "$3" ] || die "SHA256SUMS.sig is for release $r, not $3 (an old or other release's files?)"
  for c in openssl macOS; do
    ed25519_works $c "$5" || continue
    kids=$(signers "$1" "$2" "$r" "$4" "$5" $c) || exit 1
    say "    SHA256SUMS: signed by $kids (release $r; checked with $c)"
    return 0
  done
  if [ -n "$6" ] && [ -x "$6" ] && "$6" verify-sums -h >/dev/null 2>&1; then
    args=
    for k in $4; do args="$args --pub $k"; done
    # shellcheck disable=SC2086 # keys are keyId=base64: no spaces or globs
    # --own-keys=false: the same keys as above (the --publisher filter applies), not the node's paired keys
    "$6" verify-sums --own-keys=false --release "$r" $args "$1" "$2" >/dev/null || die "SHA256SUMS.sig does not verify (checked with the installed $6); nothing was installed"
    say "    SHA256SUMS: signature ok (release $r; checked with the installed $6)"
    return 0
  fi
  return 2
}

detect_os() {
  case $(uname -s) in
    Linux) echo linux ;;
    Darwin) echo darwin ;;
    *) die "the node runs on Linux and macOS (this is $(uname -s))" ;;
  esac
}

detect_arch() {
  # under Rosetta a Mac with Apple silicon calls itself x86_64
  if [ "$(/usr/sbin/sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ]; then echo arm64; return; fi
  case $(uname -m) in
    x86_64 | amd64) echo amd64 ;;
    aarch64 | arm64) echo arm64 ;;
    *) die "unsupported architecture $(uname -m) (amd64 and arm64 are supported)" ;;
  esac
}

detect_distro() {
  if [ -r /etc/os-release ]; then
    # shellcheck disable=SC1091 # a system file
    . /etc/os-release
    echo "${PRETTY_NAME:-${ID:-linux} ${VERSION_ID:-}}"
  else
    echo "unknown Linux"
  fi
}

# glibc version as "2.35", or "" (musl, or unknown)
glibc_version() {
  v=$(getconf GNU_LIBC_VERSION 2>/dev/null | awk '{print $2}') || true
  if [ -z "$v" ] && command -v ldd >/dev/null 2>&1; then
    v=$(ldd --version 2>&1 | awk 'NR == 1 && /GNU|GLIBC/ { print $NF }')
  fi
  echo "$v"
}

version_ge() { # version_ge 2.35 2.31
  [ "$(printf '%s\n%s\n' "$1" "$2" | sort -t. -k1,1n -k2,2n | head -n1)" = "$2" ]
}

# trusted_keys EXTRA HUB BUILTIN IDS: the keys for SHA256SUMS.sig: --publisher-key (always: you named them), plus the
# hub's (else the built-in ones), of those only the ones whose keyIds --publisher lists when it is given.
trusted_keys() {
  out=
  for k in $1; do
    case $k in *=*) out="$out $k" ;; *) die "--publisher-key $k: want KEYID=BASE64" ;; esac
  done
  if [ -n "$2" ]; then all=$2; else all=$3; fi
  for k in $all; do
    case $k in *=*) ;; *) die "publisher key $k: want KEYID=BASE64" ;; esac
    if [ -n "$4" ]; then
      keep=0
      for id in $4; do [ "$id" != "${k%%=*}" ] || keep=1; done
      [ $keep = 1 ] || continue
    fi
    out="$out $k"
  done
  printf '%s' "${out# }"
}

has_systemd_user() {
  command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1
}

service_kind() { # what starts the node at every login here; "" when there is nothing
  if [ "$(uname -s)" = Darwin ]; then echo "launchd agent"
  elif has_systemd_user; then echo "systemd user service"; fi
}

has_launchd_agent() { # the node's agent, or the one from before the rename (label *.aigw-node)
  for f in "$HOME/Library/LaunchAgents/dev.kinherd.node.plist" "$HOME/Library/LaunchAgents/"*.aigw-node.plist; do
    [ ! -f "$f" ] || return 0
  done
  return 1
}

replaces() { # replaces OLD NEW: prints 1 when OLD exists and NEW differs from it, else 0
  if [ -f "$1" ] && [ "$(sha256_of "$1")" != "$(sha256_of "$2")" ]; then echo 1; else echo 0; fi
}

service_step() { # service_step BIN REPLACED: install (or refresh) the user service; restart it when REPLACED=1
  kind=$(service_kind)
  if [ -n "$kind" ]; then
    step "Installing the $kind"
    if [ "$2" = 1 ]; then
      say "    new files installed: restarting the node so the new version runs"
      "$1" install-service --restart </dev/null
    else
      "$1" install-service </dev/null
    fi
  else
    step "No systemd user session here: run the node yourself"
    say "    $1 run --always          (with --always it also answers on battery and while the computer is in use)"
    say "    It runs in the foreground, e.g. under your init system, tmux or a container entrypoint."
  fi
}

# ---- main ----

main() {
  hub=${AIGW_HUB:-}
  publishers=$(printf '%s' "${AIGW_PUBLISHER:-}" | tr ',' ' ')
  code=${AIGW_PAIR_CODE:-}
  name=${AIGW_NODE_NAME:-}
  cert=${AIGW_HUB_CERT_SHA256:-}
  fingerprint=${AIGW_HUB_FINGERPRINT:-}
  version=${AIGW_VERSION:-}
  base=${AIGW_RELEASE_URL:-}
  extra_keys=${AIGW_PUBLISHER_KEYS:-}
  allow_unsigned=0 allow_downgrade=0 explicit_base=0
  [ -z "$base" ] || explicit_base=1
  if [ "${AIGW_ALLOW_UNSIGNED:-}" = 1 ]; then
    allow_unsigned=1
    printf '\n!!! AIGW_ALLOW_UNSIGNED=1 is set in the environment: a release without a valid publisher signature check\n!!! may be installed. Unset it unless you set it on purpose.\n\n' >&2
  fi
  [ "${AIGW_ALLOW_DOWNGRADE:-}" != 1 ] || allow_downgrade=1
  do_pair=1 do_service=1 uninstall=0
  pin=

  while [ $# -gt 0 ]; do
    case $1 in
      --hub) hub=${2:?--hub needs a URL}; shift ;;
      --hub=*) hub=${1#*=} ;;
      --publisher) publishers="$publishers ${2:?--publisher needs a keyId}"; shift ;;
      --publisher=*) publishers="$publishers ${1#*=}" ;;
      --publisher-key) extra_keys="$extra_keys ${2:?--publisher-key needs KEYID=BASE64}"; shift ;;
      --publisher-key=*) extra_keys="$extra_keys ${1#*=}" ;;
      --allow-unsigned) allow_unsigned=1 ;;
      --allow-downgrade) allow_downgrade=1 ;;
      --code) code=${2:?--code needs a code}; shift ;;
      --code=*) code=${1#*=} ;;
      --name) name=${2:?--name needs a name}; shift ;;
      --name=*) name=${1#*=} ;;
      --cert-sha256) cert=${2:?--cert-sha256 needs a hash}; shift ;;
      --cert-sha256=*) cert=${1#*=} ;;
      --fingerprint) fingerprint=${2:?--fingerprint needs a value}; shift ;;
      --fingerprint=*) fingerprint=${1#*=} ;;
      --version) version=${2:?--version needs a tag}; shift ;;
      --version=*) version=${1#*=} ;;
      --base-url) base=${2:?--base-url needs a URL}; shift; explicit_base=1 ;;
      --base-url=*) base=${1#*=}; explicit_base=1 ;;
      --no-pair) do_pair=0 ;;
      --no-service) do_service=0 ;;
      --uninstall) uninstall=1 ;;
      -h | --help) usage; exit 0 ;;
      *) die "unknown option $1 (--help lists them)" ;;
    esac
    shift
  done

  # served by a hub: that hub is the default for pairing and downloads (an explicit --hub elsewhere drops its pin)
  if [ -n "$HUB_DEFAULT" ]; then
    if [ -z "$hub" ]; then
      hub=$HUB_DEFAULT
      [ -n "$cert" ] || cert=$HUB_CERT_DEFAULT
    fi
    [ -n "$publishers" ] || publishers=$(printf '%s' "$PUBLISHER_DEFAULT" | tr ',' ' ')
    if [ -z "$base" ] && [ "$hub" = "$HUB_DEFAULT" ]; then
      if [ -n "$version" ]; then base=$HUB_DEFAULT/downloads/$version; else base=$RELEASE_URL_DEFAULT; fi
    fi
    [ -n "$version" ] || version=$RELEASE_DEFAULT
  fi
  case $base in "$hub"/* | "$hub") pin=$cert ;; esac

  [ "$(id -u)" != 0 ] || die "do not run this as root: the node runs as your own user and installs into ~/.local"
  os=$(detect_os)
  [ -n "${HOME:-}" ] || die "HOME is not set"
  # fixed locations: the node looks for the runtime in ~/.local/lib/aigw-node, and `kinherd-node uninstall` removes
  # the binary only from ~/.local/bin
  prefix=$HOME/.local
  bindir=$prefix/bin
  libdir=$prefix/lib/aigw-node
  bin=$bindir/kinherd-node
  alias_bin=$bindir/aigw-node   # the name before the rename: kept as a link to kinherd-node for the transition
  # an install from before the rename has only aigw-node: use it to check the signature and the version
  installed=$bin
  [ -x "$installed" ] || [ ! -x "$alias_bin" ] || installed=$alias_bin

  if [ $uninstall = 1 ]; then
    step "Uninstalling kinherd-node"
    if [ -x "$installed" ]; then
      "$installed" uninstall --yes </dev/null || say "    (kinherd-node uninstall reported an error; removing files anyway)"
    fi
    rm -f "$bin" "$alias_bin"
    rm -rf "$libdir"
    say "Removed $bin and $libdir."
    exit 0
  fi

  arch=$(detect_arch)
  step "Checking this machine"
  runtime=1
  if [ "$os" = darwin ]; then
    macos=$(sw_vers -productVersion)
    say "    macOS $macos, darwin/$arch"
    version_ge "$macos" 13.0 || die "kinherd-node needs macOS 13 or newer"
    runtime=0   # image models run on Linux only; chat models need llama-server
  else
    say "    $(detect_distro), linux/$arch"
    glibc=$(glibc_version)
    if [ -z "$glibc" ]; then
      say "    no glibc found (musl?): the node can probe and pair, but the inference runtime needs glibc 2.35 or newer"
      runtime=0
    elif ! version_ge "$glibc" 2.35; then
      say "    glibc $glibc: the prebuilt inference runtime needs 2.35 or newer (Ubuntu 22.04, Debian 12, Raspberry Pi OS 12)"
      say "    installing the node anyway; build the runtime yourself (node-linux/README.md, Install) to serve models"
      runtime=0
    else
      say "    glibc $glibc"
    fi
  fi

  # a release location given by hand (--base-url, AIGW_RELEASE_URL, file://) must say which release it is, so an
  # older signed release cannot be passed off there
  if [ $explicit_base = 1 ] && [ -z "$version" ]; then
    die "--base-url / AIGW_RELEASE_URL needs --version TAG (the release you expect there, e.g. node-v0.2.0)"
  fi
  if [ -z "$base" ]; then
    [ -n "$REPO_URL" ] || die "no release location: install from your hub (curl -fsSL https://<your hub>/install.sh | sh), or pass --base-url URL --version TAG, or set AIGW_REPO_URL=https://github.com/OWNER/NAME"
    if [ -n "$version" ]; then
      base=$REPO_URL/releases/download/$version
    else
      base=$REPO_URL/releases/latest/download
    fi
  fi
  base=${base%/}

  tmp=$(mktemp -d "${TMPDIR:-/tmp}/aigw-install.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT INT TERM

  step "Downloading from $base"
  case $base in https://*) [ -z "$pin" ] || pinned_ok "$base" ;; esac
  fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS" || die "cannot download $base/SHA256SUMS"
  keys=$(trusted_keys "$extra_keys" "$PUBLISHER_KEYS_DEFAULT" "$BUILTIN_PUBLISHER_KEYS" "$publishers")
  if fetch "$base/SHA256SUMS.sig" "$tmp/SHA256SUMS.sig" 2>/dev/null; then
    mkdir "$tmp/verify"
    rc=0
    verify_sums "$tmp/SHA256SUMS" "$tmp/SHA256SUMS.sig" "$version" "$keys" "$tmp/verify" "$installed" || rc=$?
    case $rc in
      0) no_downgrade "$(sums_release "$tmp/SHA256SUMS.sig")" "$installed" "$allow_downgrade" ;;
      2)
        if [ $allow_unsigned = 1 ]; then
          say "    WARNING: cannot check SHA256SUMS.sig here (no openssl 3, no kinherd-node installed); --allow-unsigned: sha256 only"
          [ -z "$version" ] || no_downgrade "$version" "$installed" "$allow_downgrade"
        else
          [ "$os" = linux ] || die "cannot check the release signature: that takes macOS 14 or newer, or OpenSSL 3 or newer (brew install openssl, then run this again). Nothing was installed."
          die "cannot check the release signature: this machine has no openssl that verifies Ed25519 (OpenSSL 3 or newer) and no kinherd-node installed yet.
    Install openssl (apt install openssl, dnf install openssl, apk add openssl) and run this again,
    or pass --allow-unsigned to rely on SHA256SUMS over this connection only (not recommended)."
        fi
        ;;
      *) die "checking SHA256SUMS.sig failed unexpectedly (code $rc); nothing was installed" ;;
    esac
  elif [ $allow_unsigned = 1 ]; then
    say "    WARNING: $base has no SHA256SUMS.sig (an unsigned release); --allow-unsigned: sha256 only"
    [ -z "$version" ] || no_downgrade "$version" "$installed" "$allow_downgrade"
  else
    die "$base has no SHA256SUMS.sig: the release is not signed (published before signed SHA256SUMS, or not through tools/release-to-hub.sh).
    Pass --allow-unsigned to install it with sha256 checks only."
  fi
  node_asset=kinherd-node-$os-$arch
  # releases from before the rename name the binary aigw-node-linux-ARCH
  if ! awk -v n="$node_asset" '$2 == n || $2 == "*" n { f = 1 } END { exit !f }' "$tmp/SHA256SUMS"; then
    [ "$os" = linux ] || die "this release has no node for a Mac ($node_asset is not in its SHA256SUMS); nothing was installed"
    node_asset=aigw-node-linux-$arch
  fi
  lib_asset=libtensorflowlite_c-linux-$arch.so
  fetch "$base/$node_asset" "$tmp/$node_asset" || die "cannot download $node_asset"
  verify "$tmp/$node_asset" "$node_asset" "$tmp/SHA256SUMS"
  if [ $runtime = 1 ]; then
    fetch "$base/$lib_asset" "$tmp/$lib_asset" || die "cannot download $lib_asset"
    verify "$tmp/$lib_asset" "$lib_asset" "$tmp/SHA256SUMS"
  fi

  step "Installing into $prefix"
  mkdir -p "$bindir"
  [ $runtime = 0 ] || mkdir -p "$libdir"
  # an upgrade over a running node: the service has to be restarted to run the new files (install-service alone
  # restarts only when the unit file changed)
  replaced=$(replaces "$bin" "$tmp/$node_asset")
  if [ $runtime = 1 ] && [ "$replaced" = 0 ]; then replaced=$(replaces "$libdir/libtensorflowlite_c.so" "$tmp/$lib_asset"); fi
  chmod 0755 "$tmp/$node_asset"
  mv -f "$tmp/$node_asset" "$bin.new" && mv -f "$bin.new" "$bin"
  say "    $bin"
  # the old name keeps working (an existing service or script may call it); it replaces an old binary there
  ln -sf kinherd-node "$alias_bin.new" && mv -f "$alias_bin.new" "$alias_bin"
  say "    $alias_bin -> kinherd-node (old name, deprecated)"
  if [ $runtime = 1 ]; then
    chmod 0644 "$tmp/$lib_asset"
    mv -f "$tmp/$lib_asset" "$libdir/libtensorflowlite_c.so.new" && mv -f "$libdir/libtensorflowlite_c.so.new" "$libdir/libtensorflowlite_c.so"
    say "    $libdir/libtensorflowlite_c.so"
  fi
  v=$("$bin" version 2>/dev/null) || die "the installed binary does not start on this machine"
  say "    kinherd-node $v"
  "$bin" probe --summary --bench 0 2>/dev/null | grep -i 'usable compute' | sed 's/^ */    /' || true

  # pairing reads the terminal (key confirmation); under `curl | sh` stdin is the script, so use /dev/tty
  tty=/dev/null
  if [ -t 1 ] && (: </dev/tty) 2>/dev/null; then tty=/dev/tty; fi

  config_dir=${XDG_CONFIG_HOME:-$HOME/.config}/aigw-node   # the XDG directories keep the old name (pairing and keys survive the rename)
  [ -z "${AIGW_NODE_HOME:-}" ] || config_dir=$AIGW_NODE_HOME/config
  by_hand=0   # a Mac that was paired before and has no agent: its node is started by hand, and a second one must not join it
  if [ "$os" = darwin ] && [ -f "$config_dir/credentials.json" ] && ! has_launchd_agent; then by_hand=1 do_service=0; fi
  if [ $do_pair = 1 ]; then
    if [ -f "$config_dir/credentials.json" ]; then
      step "Already paired ($config_dir/credentials.json); skipping pairing (kinherd-node reset forgets it)"
    else
      if [ -n "$hub" ]; then
        step "Pairing with $hub"
      else
        step "Pairing with a hub on this network (pass --hub URL for a remote hub)"
      fi
      set --
      [ -z "$hub" ] || set -- "$@" --hub "$hub"
      for p in $publishers; do set -- "$@" --publisher "$p"; done
      [ -z "$code" ] || set -- "$@" --code "$code"
      [ -z "$name" ] || set -- "$@" --name "$name"
      [ -z "$cert" ] || set -- "$@" --cert-sha256 "$cert"
      [ -n "$hub" ] || [ -z "$fingerprint" ] || set -- "$@" --fingerprint "$fingerprint"
      if [ -z "$publishers" ]; then
        say "    no --publisher given: the node will show the hub's publisher keys and ask (compare them with the Recipes page of the dashboard)"
      fi
      if ! "$bin" pair "$@" <"$tty"; then
        [ -n "$hub" ] || say "    no hub found on this network: run the installer again with --hub URL"
        die "pairing failed; fix the problem above and run: $bin pair $*"
      fi
    fi
  fi

  [ $do_service = 0 ] || service_step "$bin" "$replaced"
  if [ $by_hand = 1 ]; then
    step "No launchd agent here, none added: start the node again by hand"
    say "    Stop the node that runs, if one does. Then start the installed version with the options it had, such as: $bin run --always"
    say "    Or let macOS start it now and at every login: $bin install"
  fi

  step "Status"
  "$bin" status 2>/dev/null || say "    (no status yet: the node writes it once it runs)"

  profile=.profile; [ "$os" = linux ] || profile=.zprofile
  case ":${PATH:-}:" in
    *":$bindir:"*) ;;
    *) say ""; say "Note: $bindir is not on your PATH. Add it, e.g.: echo 'export PATH=\"$bindir:\$PATH\"' >> ~/$profile" ;;
  esac
  say ""
  if [ "$os" = linux ]; then
    say "Updates come from the hub (kinherd-node update --check; \"autoUpdate\": false in config.json turns them off)."
  else
    say "A Mac does not update itself: $bin status says when there is a newer version and how to install it."
  fi
  # the rest of the three-command setup (pair, install, up; node-linux/README.md)
  say ""
  if [ ! -f "$config_dir/credentials.json" ]; then
    say "Next, the three setup commands:"
    say "    $bin pair [HUB]    approve the code it shows on the hub"
    say "    $bin install       the service (started now and at login)"
    say "    $bin up            chat models: finds llama-server and GGUF files, adds them, waits until the node is online"
  elif [ $do_service = 1 ] && [ -n "$(service_kind)" ]; then
    say "Next: $bin up   (finds llama-server and GGUF models, adds them as chat models, waits until the hub has the node online)"
  else
    say "Next: $bin up --no-service   (adds the chat models it finds; then start or restart: $bin run)"
  fi
  if [ -n "$HUB_DEFAULT" ]; then
    k=; case $HUB_DEFAULT in https://*) [ -z "$pin" ] || k=k ;; esac
    say "Done. Uninstall with: curl -fsSL$k $HUB_DEFAULT/install.sh | sh -s -- --uninstall"
  else
    say "Done. Uninstall with: $bin uninstall && rm -rf $libdir"
  fi
}

# AIGW_INSTALL_LIB=1: define the functions only (node-linux/test/install-verify.sh)
[ "${AIGW_INSTALL_LIB:-}" = 1 ] || main "$@"
