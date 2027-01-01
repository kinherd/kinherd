#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Publish a GitHub node release to a hub, which then distributes installs and updates itself (docs/UPDATES.md):
#
#   AIGW_HUB=https://hub.example.com tools/release-to-hub.sh node-v0.2.0   download, sign, push to $AIGW_HUB
#   tools/release-to-hub.sh node-v0.2.0 --hub http://localhost:8080   through a tunnel: ssh -L 8080:localhost:8080 <hub host>
#   tools/release-to-hub.sh --dir ./rel node-v0.2.0         use files already in ./rel (no download)
#
# Steps: gh release download TAG (the files node-release.yml built, with an UNSIGNED release.json) → check SHA256SUMS
# → kinherd release manifest (only when the release has no release.json: releases before the manifest existed) → kinherd
# release sign-sums (SHA256SUMS.sig, listed in release.json) → kinherd sign release.json with the publisher key → kinherd
# release push. The publisher keys stay on this machine; CI never sees them.
#
# Options / environment:
#   --hub URL              AIGW_HUB                hub admin API, required (no default). A CDN may cap a request
#                                                  (Cloudflare: 100 MB): push a large release through an SSH tunnel
#                                                  (above) or a LAN reverse proxy with a valid certificate. Not to port
#                                                  8443, which is for nodes only. https:// is required (the admin key is
#                                                  sent with it); http:// only for localhost / 127.0.0.0/8 / ::1
#   --key FILE             AIGW_PUBLISHER_KEY_FILE publisher private key (default tools/secrets/dev-publisher.key): signs
#                                                  release.json and SHA256SUMS
#   --cosign-key FILE                              also sign SHA256SUMS with this key (repeatable): the dual-signing period
#                                                  of a key rotation (docs/UPDATES.md)
#   --upload-github                                also put the signed set on the GitHub release, so that installs straight
#                                                  from GitHub verify too: SHA256SUMS, release.json, the release APKs and,
#                                                  last, SHA256SUMS.sig. Then download the release and check it
#   (no option)           AIGW_GITHUB_REPO        the GitHub repository of the release (OWNER/NAME; default kinherd/kinherd)
#   --admin-key-file FILE  AIGW_ADMIN_KEY_FILE     hub admin key (or AIGW_ADMIN_KEY)
#   --dir DIR                                      work directory (default: a new temporary one, removed afterwards)
#   --version-code N                               the APKs' versionCode when release.json has to be generated and aapt2
#                                                  is not found
#   --latest / --replace                           passed to kinherd release push
#   --no-push                                      stop after signing (inspect DIR)
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(dirname "$here")
REPO=${AIGW_GITHUB_REPO:-kinherd/kinherd}

hub=${AIGW_HUB:-}
key=${AIGW_PUBLISHER_KEY_FILE:-$repo/tools/secrets/dev-publisher.key}
admin_file=${AIGW_ADMIN_KEY_FILE:-}
dir="" tag="" vcode="" push_flags=() push=1 cosign=() gh_upload=0

die() { echo "release-to-hub: $*" >&2; exit 1; }
while [ $# -gt 0 ]; do
  case $1 in
    --hub) hub=${2:?}; shift ;;
    --key) key=${2:?}; shift ;;
    --cosign-key) cosign+=("${2:?}"); shift ;;
    --upload-github) gh_upload=1 ;;
    --admin-key-file) admin_file=${2:?}; shift ;;
    --dir) dir=${2:?}; shift ;;
    --version-code) vcode=${2:?}; shift ;;
    --latest) push_flags+=(-latest) ;;
    --replace) push_flags+=(-replace) ;;
    --no-push) push=0 ;;
    -h | --help) sed -n '3,33p' "$0"; exit 0 ;;
    -*) die "unknown option $1" ;;
    *) [ -z "$tag" ] || die "one tag only"; tag=$1 ;;
  esac
  shift
done
[ -n "$tag" ] || die "usage: release-to-hub.sh [options] node-vX.Y.Z"
[ -n "$hub" ] || [ "$push" = 0 ] || die "no hub: pass --hub URL or set AIGW_HUB"
[[ $tag =~ ^node-v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || die "tag $tag is not node-vX.Y.Z"
# The admin key goes with the push: never in clear text over the network (kinherd's CLI refuses this as well).
loopback_host() {
  local h=$1
  case $h in
    \[*\]*) h=${h#[}; h=${h%%]*} ;;
    *) h=${h%%:*} ;;
  esac
  h=$(printf '%s' "$h" | tr '[:upper:]' '[:lower:]')
  [ "$h" = localhost ] || [ "$h" = ::1 ] || [[ $h =~ ^127\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$ ]]
}
if [ "$push" = 1 ]; then
  case $hub in
    https://*) ;;
    http://*)
      hostport=${hub#http://}; hostport=${hostport%%/*}; hostport=${hostport%%\?*}; hostport=${hostport%%\#*}; hostport=${hostport##*@}
      loopback_host "$hostport" || die "refusing to send the admin key over plain http to $hostport: use --hub https:// with a valid certificate, or an SSH tunnel (ssh -L 8080:localhost:8080 <hub host>) and --hub http://localhost:8080"
      ;;
    *) die "hub URL $hub must start with https:// (http:// only for localhost)" ;;
  esac
fi
[ -f "$key" ] || die "no publisher key at $key (--key)"
for k in ${cosign[@]+"${cosign[@]}"}; do [ -f "$k" ] || die "no key at $k (--cosign-key)"; done
version=${tag#node-v}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
if [ -z "$dir" ]; then dir=$tmp/$tag; fi
mkdir -p "$dir"

echo "== kinherd CLI from this checkout"
(cd "$repo/server" && go build -o "$tmp/kinherd" ./cmd/kinherd)
cli=$tmp/kinherd

if [ -z "$(ls -A "$dir")" ]; then
  [ -n "$REPO" ] || die "set AIGW_GITHUB_REPO=OWNER/NAME (the repository of the release; no default), or pass --dir with the files"
  echo "== download $tag from $REPO"
  gh release download "$tag" -R "$REPO" -D "$dir"
fi
echo "== check SHA256SUMS"
(cd "$dir" && shasum -a 256 -c SHA256SUMS)

if [ ! -f "$dir/release.json" ]; then
  echo "== no release.json in $tag (built before the update manifest existed): generating it"
  if [ -z "$vcode" ]; then
    sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}
    [ -n "$sdk" ] || sdk=$(sed -n 's/^sdk.dir=//p' "$repo/local.properties" 2>/dev/null || true)
    aapt2=$(find "$sdk/build-tools" -name aapt2 -type f 2>/dev/null | sort -V | tail -n1 || true)
    apk=$(find "$dir" -maxdepth 1 -name "app-*-release.apk" 2>/dev/null | head -n1 || true)
    if [ -n "$aapt2" ] && [ -n "$apk" ]; then
      vcode=$("$aapt2" dump badging "$apk" | sed -n "s/.*versionCode='\([0-9]*\)'.*/\1/p" | head -n1)
    fi
    [ -n "$vcode" ] || die "cannot read the APKs' versionCode (no aapt2): pass --version-code N"
  fi
  "$cli" release manifest -release "$tag" -version "$version" -version-code "$vcode" -notes "Node $tag" "$dir"
fi
echo "== sign SHA256SUMS (SHA256SUMS.sig)"
"$cli" release sign-sums -key "$key" "$dir"
for k in ${cosign[@]+"${cosign[@]}"}; do "$cli" release sign-sums -append -key "$k" "$dir"; done
echo "== sign release.json (key $key)"
"$cli" sign -key "$key" "$dir/release.json"
if [ $gh_upload = 1 ]; then
  [ -n "$REPO" ] || die "--upload-github needs AIGW_GITHUB_REPO=OWNER/NAME (no default)"
  # The signature alone would break every install when files were added after CI wrote its SHA256SUMS. It goes last:
  # until then an installer finds no valid signature and stops. One call per file, gh uploads those of one call together.
  for f in "$dir/SHA256SUMS" "$dir/release.json" "$dir"/app-*-release.apk "$dir/SHA256SUMS.sig"; do
    [ -f "$f" ] || continue # no APKs
    echo "== upload ${f##*/} to the GitHub release $tag"
    gh release upload "$tag" -R "$REPO" --clobber "$f" ||
      die "upload of ${f##*/} failed: the GitHub release is not complete. Run this again"
  done
  echo "== download the GitHub release again and check it"
  gh release download "$tag" -R "$REPO" -D "$tmp/github" || die "the set is uploaded, but not checked: the download failed. Run this again"
  on_github() {
    for f in SHA256SUMS release.json SHA256SUMS.sig; do cmp "$dir/$f" "$tmp/github/$f" || return 1; done
    (cd "$tmp/github" && shasum -a 256 -c SHA256SUMS)
  }
  on_github || die "the GitHub release is not the signed set, installs from it fail. Find out why, or take the signature back: gh release delete-asset $tag SHA256SUMS.sig -R $REPO"
fi
# kinherd sign re-verifies the signature it made and refuses when a file does not match release.json; the hub checks
# both again against its own trusted keys on upload
if [ $push = 0 ]; then echo "signed release in $dir (not pushed)"; trap - EXIT; exit 0; fi

echo "== push to $hub"
args=(-hub "$hub")
[ -z "$admin_file" ] || args+=(-admin-key-file "$admin_file")
"$cli" release push "${args[@]}" ${push_flags[@]+"${push_flags[@]}"} "$dir"
at=$hub
hostport=${hub#*://}; hostport=${hostport%%/*}
if loopback_host "${hostport##*@}"; then at="<address of your hub>"; fi # localhost is another computer for the next node
echo "done: nodes on $hub's channel now see $tag (curl -fsSL $at/install.sh | sh installs it)"
