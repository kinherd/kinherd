#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2016,SC2030,SC2031 # commands run inside the node container ($HOME there); GOARCH exported per build
# End-to-end test of hub-distributed installs and node self-updates (docs/UPDATES.md), in Docker; nothing leaves this
# machine except, with GH_RELEASE=TAG, the download of that GitHub release:
#   hub container   (server/ built for linux; trusts a throwaway publisher key, and the DEV key for GH_RELEASE)
#   node containers (plain ubuntu:22.04 + curl + openssl, unprivileged user, no systemd: a shell loop restarts the node
#                    like the systemd unit's Restart=on-failure)
# Steps:
#   0. (GH_RELEASE=node-vX) tools/release-to-hub.sh downloads the CI release, signs it with the DEV key and pushes it;
#      a node installs it with `curl http://hub:8080/install.sh | sh`
#   1. releases 0.1.1 / 0.1.2 built from this checkout, pushed with tools/release-to-hub.sh (throwaway key)
#   2. `curl -k https://hub:8443/install.sh | sh` over the hub's LAN listener installs 0.1.1 and pairs (LAN pin)
#   3. push 0.1.2: the running node finds it, downloads from the LAN listener, trial-runs it, swaps, restarts into it
#   4. push a broken 0.1.3 (passes `version`, crashes on `run`): the trial fails, the node stays on 0.1.2, never retries
#
#   node-linux/test/update-e2e.sh TFLITE_DIR [WORK_DIR]
# TFLITE_DIR holds libtensorflowlite_c-linux-<arch>.so. PLATFORM=linux/amd64|linux/arm64 (default: this machine's).
# GH_RELEASE=TAG also runs step 0 (needs gh and the DEV publisher private key: release-to-hub.sh's default key file, or
# PUBLISHER_KEY=FILE). TAG must be a CI release OLDER than the
# 0.1.x test releases of steps 1-4 (node-v0.1.0 was used and has since been deleted; none is published now), so step 0
# is normally skipped. KEEP=1 leaves the containers.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
nodedir=$(dirname "$here")
repo=$(dirname "$nodedir")
TFLITE_DIR=${1:?usage: update-e2e.sh TFLITE_DIR [WORK_DIR]}
WORK=${2:-$(mktemp -d)}
PKG=${PKG:-$repo/models/efficientnet-lite4-int8}
case ${PLATFORM:-} in
  linux/amd64) GOARCH=amd64 ;;
  linux/arm64) GOARCH=arm64 ;;
  "") case $(uname -m) in arm64 | aarch64) GOARCH=arm64 ;; *) GOARCH=amd64 ;; esac; PLATFORM=linux/$GOARCH ;;
  *) echo "PLATFORM must be linux/amd64 or linux/arm64" >&2; exit 2 ;;
esac
NET=aigw-upd; HUB=aigw-upd-hub; NODE=aigw-upd-node; NODE0=aigw-upd-node0; PORT=18091
BASE=http://127.0.0.1:$PORT
IMG=aigw-update-test
mkdir -p "$WORK"/{bin,keys,pkg}

cleanup() {
  if [ "${KEEP:-}" = 1 ]; then echo "KEEP=1: containers left running"; return; fi
  docker rm -f $HUB $NODE $NODE0 >/dev/null 2>&1 || true
  docker network rm $NET >/dev/null 2>&1 || true
}
trap cleanup EXIT
fail() { echo "FAIL: $*"; exit 1; }
nexec() { docker exec "$NODE" sh -c "$1"; }
wait_for() { # wait_for SECONDS DESCRIPTION COMMAND
  local n=$1 what=$2; shift 2
  for _ in $(seq "$n"); do if "$@" >/dev/null 2>&1; then return 0; fi; sleep 1; done
  echo "--- node run.log (tail)"; docker exec $NODE sh -c 'tail -40 /home/node/run.log' || true
  fail "timed out waiting for: $what"
}

echo "== build (linux/$GOARCH)"
(cd "$repo/server" && CGO_ENABLED=0 GOOS=linux GOARCH=$GOARCH go build -o "$WORK/bin/server" ./cmd/server && go build -o "$WORK/bin/kinherd" ./cmd/kinherd)
AIGW=$WORK/bin/kinherd
mkrel() { # mkrel VERSION [broken]
  local v=$1 d=$WORK/rel-$1
  rm -rf "$d"; mkdir -p "$d"
  if [ "${2:-}" = broken ]; then
    # shellcheck disable=SC2016
    printf '#!/bin/sh\n# a broken release: reports its version, crashes on run\n[ "$1" = version ] && { echo %s; exit 0; }\necho "segfault (simulated)" >&2; exit 139\n' "$v" > "$d/kinherd-node-linux-$GOARCH"
    chmod 755 "$d/kinherd-node-linux-$GOARCH"
  else
    (cd "$nodedir" && export CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" && go build -trimpath -ldflags "-s -w -X main.Version=$v" -o "$d/kinherd-node-linux-$GOARCH" ./cmd/kinherd-node)
  fi
  cp "$TFLITE_DIR/libtensorflowlite_c-linux-$GOARCH.so" "$d/"
  cp "$nodedir/install/install.sh" "$d/"
  (cd "$d" && shasum -a 256 -- * > SHA256SUMS)
}
mkrel 0.1.1; mkrel 0.1.2; mkrel 0.1.3 broken
docker build -q --platform "$PLATFORM" -t $IMG - >/dev/null <<'EOF'
FROM ubuntu:22.04@sha256:9abcaffc92a5279fff3a6a41635c0800ea33e528425fb389658806476e7defde
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends curl ca-certificates python3 openssl procps >/dev/null \
 && rm -rf /var/lib/apt/lists/* && useradd -m -u 1000 -s /bin/bash node
USER node
WORKDIR /home/node
EOF

echo "== throwaway publisher key, signed package and recipe"
[ -f "$WORK/keys/test.key" ] || "$AIGW" keygen -out "$WORK/keys" -name test >/dev/null
PUB=$(tr -d '\n' < "$WORK/keys/test.pub")
HAVE_PKG=0
if [ -f "$PKG/manifest.json" ]; then
  HAVE_PKG=1
  P=$WORK/pkg/$(basename "$PKG"); rm -rf "$P"; mkdir -p "$P"
  for f in "$PKG"/*; do case "$f" in *.md) ;; *) cp "$f" "$P/" ;; esac; done
  "$AIGW" sign -key "$WORK/keys/test.key" "$P/manifest.json" >/dev/null
  "$AIGW" sign -key "$WORK/keys/test.key" -o "$WORK/recipe.yaml" "$repo/docs/examples/linux-cpu-efficientnet.yaml" >/dev/null
fi

echo "== hub (public :8080 over http, LAN listener :8443 TLS)"
cleanup; trap cleanup EXIT
docker network create $NET >/dev/null
ADMIN=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
docker run -d --name $HUB --network $NET --platform "$PLATFORM" -p 127.0.0.1:$PORT:8080 -v "$WORK/bin:/opt/hub:ro" \
  -e AIGW_LISTEN=0.0.0.0:8080 -e AIGW_DATA_DIR=/tmp/data -e AIGW_ADMIN_KEY="$ADMIN" -e AIGW_KEY_PEPPER=update-test-pepper-0123456789abcdef \
  -e AIGW_NAME=update-hub -e AIGW_PUBLISHER_KEYS="$PUB" -e AIGW_TRUST_DEV_KEY=true -e AIGW_MDNS=off \
  -e AIGW_LAN_LISTEN=0.0.0.0:8443 -e AIGW_LAN_URLS=wss://$HUB:8443/v1/nodes/connect $IMG /opt/hub/server >/dev/null
for _ in $(seq 100); do curl -fsS "$BASE/readyz" >/dev/null 2>&1 && break; sleep 0.2; done
curl -fsS "$BASE/healthz"; echo
export AIGW_HUB=$BASE AIGW_ADMIN_KEY=$ADMIN
if [ $HAVE_PKG = 1 ]; then "$AIGW" package push "$P" >/dev/null; "$AIGW" recipe push "$WORK/recipe.yaml" >/dev/null; fi
curl -fsS "$BASE/install.sh" >/dev/null 2>&1 && fail "install.sh served before any release"

approve() { # approve CONTAINER LOGFILE
  local code=""
  for _ in $(seq 300); do
    code=$(docker exec "$1" sh -c "sed -n 's/^ *code  *\([A-Z2-7]\{4\}-[A-Z2-7]\{4\}\).*/\1/p' $2" 2>/dev/null || true)
    [ -n "$code" ] && break; sleep 0.2
  done
  [ -n "$code" ] || { docker exec "$1" cat "$2"; fail "no user code"; }
  local rid
  rid=$(curl -fsS -H "Authorization: Bearer $ADMIN" "$BASE/v1/admin/device-auth?userCode=$code" | python3 -c 'import json,sys; print(json.load(sys.stdin)["request"]["id"])')
  curl -fsS -H "Authorization: Bearer $ADMIN" -X POST "$BASE/v1/admin/device-auth/$rid/approve" >/dev/null
}

if [ -n "${GH_RELEASE:-}" ]; then
  echo "== 0. $GH_RELEASE from GitHub → tools/release-to-hub.sh (DEV key) → curl http://$HUB:8080/install.sh | sh"
  rm -rf "$WORK/gh"; mkdir -p "$WORK/gh"
  keyopt=(); [ -z "${PUBLISHER_KEY:-}" ] || keyopt=(--key "$PUBLISHER_KEY")
  "$repo/tools/release-to-hub.sh" --dir "$WORK/gh" --hub "$BASE" ${keyopt[@]+"${keyopt[@]}"} "$GH_RELEASE"
  docker run -d --name $NODE0 --network $NET --platform "$PLATFORM" $IMG sleep infinity >/dev/null
  docker exec $NODE0 sh -c "curl -fsSL http://$HUB:8080/install.sh | sh -s -- --name gh-release-node --no-service > /home/node/install.log 2>&1" &
  pid=$!
  approve $NODE0 /home/node/install.log
  wait $pid || { docker exec $NODE0 cat /home/node/install.log; fail "installing $GH_RELEASE from the hub failed"; }
  docker exec $NODE0 cat /home/node/install.log
  got=$(docker exec $NODE0 sh -c '$HOME/.local/bin/kinherd-node version')
  [ "$got" = "${GH_RELEASE#node-v}" ] || fail "installed $got, expected ${GH_RELEASE#node-v}"
  docker exec $NODE0 sh -c 'grep -q "Paired with update-hub" install.log' || fail "$GH_RELEASE node did not pair"
  docker rm -f $NODE0 >/dev/null
fi

echo "== 1. releases 0.1.1 and 0.1.2 (this checkout) → tools/release-to-hub.sh"
"$repo/tools/release-to-hub.sh" --dir "$WORK/rel-0.1.1" --hub "$BASE" --key "$WORK/keys/test.key" --version-code 1 node-v0.1.1
"$AIGW" release list
curl -fsS "$BASE/updates/manifest.json" | grep -q '"version": "0.1.1"' || fail "the hub does not offer 0.1.1"

echo "== 2. install over the LAN listener: curl -fsSLk https://$HUB:8443/install.sh | sh"
docker run -d --name $NODE --network $NET --platform "$PLATFORM" $IMG sleep infinity >/dev/null
docker exec $NODE sh -c "curl -fsSLk https://$HUB:8443/install.sh | sh -s -- --name update-test --no-service > /home/node/install.log 2>&1" &
pid=$!
approve $NODE /home/node/install.log
wait $pid || { nexec 'cat /home/node/install.log'; fail "installer exited non-zero"; }
nexec 'cat /home/node/install.log'
LOG=$(nexec 'cat /home/node/install.log')
for want in "Downloading from https://$HUB:8443/downloads/node-v0.1.1" "kinherd-node-linux-$GOARCH: sha256 ok" "kinherd-node 0.1.1" \
            "Paired with update-hub" "Trusting publisher key(s)"; do
  grep -qF "$want" <<<"$LOG" || fail "installer output lacks: $want"
done
# check every 18 s (first check 18 s after start) instead of 6 h
nexec 'python3 - <<EOF
import json, os
p = os.path.expanduser("~/.config/aigw-node/config.json")
c = json.load(open(p)); c["updateCheckHours"] = 0.005
json.dump(c, open(p, "w"), indent=2)
EOF'
nexec 'grep -q "\"autoUpdate\": true" ~/.config/aigw-node/config.json' || fail "autoUpdate is not on by default"
docker exec -d $NODE sh -c 'while :; do $HOME/.local/bin/kinherd-node run --idle-minutes 0 >> /home/node/run.log 2>&1; echo "== node exited $?" >> /home/node/run.log; sleep 2; done'
connected() { nexec 'python3 -c "import json,os,sys; s=json.load(open(os.path.expanduser(\"~/.local/state/aigw-node/status.json\"))); sys.exit(0 if s[\"link\"][\"state\"]==\"connected\" and s[\"version\"]==\"'"$1"'\" else 1)"'; }
wait_for 90 "0.1.1 connected" connected 0.1.1
if [ $HAVE_PKG = 1 ]; then
  loaded() { nexec 'python3 -c "import json,os,sys; s=json.load(open(os.path.expanduser(\"~/.local/state/aigw-node/status.json\"))); sys.exit(0 if any(m[\"state\"]==\"loaded\" for m in s.get(\"models\") or []) else 1)"'; }
  wait_for 240 "the recipe's model loaded" loaded
fi
nexec '$HOME/.local/bin/kinherd-node update --check' | tee "$WORK/check.txt"
grep -q "up to date" "$WORK/check.txt" || fail "update --check: expected up to date"

echo "== 3. push 0.1.2: the node updates itself (LAN download, trial, swap, restart)"
"$repo/tools/release-to-hub.sh" --dir "$WORK/rel-0.1.2" --hub "$BASE" --key "$WORK/keys/test.key" --version-code 1 node-v0.1.2
wait_for 300 "0.1.2 installed and connected" connected 0.1.2
nexec '$HOME/.local/bin/kinherd-node version' | grep -qx 0.1.2 || fail "binary is not 0.1.2"
nexec '$HOME/.local/bin/kinherd-node.prev version' | grep -qx 0.1.1 || fail "previous binary not kept"
nexec 'grep -E "update available: downloading|update: trial|update trial: healthy|update: installed" /home/node/run.log' | tee "$WORK/update.log"
grep -q "from=https://$HUB:8443" "$WORK/update.log" || fail "the update did not come from the LAN listener"
wait_for 30 "0.1.2 marked healthy" nexec 'grep -q "\"healthy\": true" ~/.local/state/aigw-node/update.json'
nexec '$HOME/.local/bin/kinherd-node status' | tee "$WORK/status.txt"
grep -q "kinherd-node 0.1.2" "$WORK/status.txt" || fail "status does not show 0.1.2"
grep -q "Updates:  channel stable, automatic on" "$WORK/status.txt" || fail "status lacks the update line"

echo "== 4. push a broken 0.1.3: the trial fails, the node stays on 0.1.2 and does not retry it"
"$repo/tools/release-to-hub.sh" --dir "$WORK/rel-0.1.3" --hub "$BASE" --key "$WORK/keys/test.key" --version-code 1 node-v0.1.3
wait_for 300 "0.1.3 refused" nexec 'grep -q "\"0.1.3\"" ~/.local/state/aigw-node/update.json'
wait_for 90 "0.1.2 serving again" connected 0.1.2
nexec '$HOME/.local/bin/kinherd-node version' | grep -qx 0.1.2 || fail "the broken release was installed"
nexec 'cat ~/.local/state/aigw-node/update.json'
nexec 'grep -E "failed its trial|update trial failed|segfault" /home/node/run.log | head -5'
sleep 40 # two more checks: 0.1.3 must not be downloaded again
n=$(nexec 'grep -c "update available: downloading.*0.1.3" /home/node/run.log' || true)
[ "$n" = 1 ] || fail "0.1.3 was tried $n times"
nexec '$HOME/.local/bin/kinherd-node update --check' 2>&1 | tee "$WORK/check2.txt" || true
grep -q "rolled back" "$WORK/check2.txt" || fail "update --check does not report the refused version"
echo "UPDATE E2E OK ($PLATFORM, work dir $WORK)"
