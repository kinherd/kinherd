#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# End-to-end test of the one-command installer (node-linux/install/install.sh) in Docker, against a simulated release
# and a local hub; nothing leaves this machine:
#   release container (python http.server with the files a node-v* release has, plus SHA256SUMS)
#   hub container     (server/ built for linux, a throwaway publisher key, a signed package and Linux recipe)
#   node containers   (plain ubuntu:22.04 + curl, unprivileged user, no systemd)
# Steps: curl … | sh (install + pair) → approve through the admin API → run → recipe applied → a real run through the
# hub → installer again (already paired; SHA256SUMS.sig checked by the installed kinherd-node instead of openssl) →
# tampered binary, tampered SHA256SUMS, missing SHA256SUMS.sig and no verifier refused → --uninstall removes everything.
#
#   node-linux/test/install-e2e.sh TFLITE_DIR [WORK_DIR] [PACKAGE_DIR]
# TFLITE_DIR holds libtensorflowlite_c-linux-<arch>.so (node-linux/release/build-tflite.sh). PLATFORM=linux/amd64 (or
# linux/arm64) picks the containers' architecture (default: this machine's). SERVER_DIR builds the hub from another
# checkout of server/. KEEP=1 leaves the containers running;
# afterwards remove the image with `docker rmi aigw-install-test`.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
nodedir=$(dirname "$here")
repo=$(dirname "$nodedir")
TFLITE_DIR=${1:?usage: install-e2e.sh TFLITE_DIR [WORK_DIR] [PACKAGE_DIR]}
WORK=${2:-$(mktemp -d)}
PKG=${3:-$repo/models/efficientnet-lite4-int8}
case ${PLATFORM:-} in
  linux/amd64) GOARCH=amd64 ;;
  linux/arm64) GOARCH=arm64 ;;
  "") case $(uname -m) in arm64 | aarch64) GOARCH=arm64 ;; *) GOARCH=amd64 ;; esac; PLATFORM=linux/$GOARCH ;;
  *) echo "PLATFORM must be linux/amd64 or linux/arm64" >&2; exit 2 ;;
esac
NET=aigw-inst; REL=aigw-inst-rel; HUB=aigw-inst-hub; NODE=aigw-inst-node; PORT=18081
BASE=http://127.0.0.1:$PORT
IMG=aigw-install-test
mkdir -p "$WORK"/{bin,keys,pkg,release}

cleanup() {
  if [ "${KEEP:-}" = 1 ]; then echo "KEEP=1: containers left running"; return; fi
  docker rm -f $REL $HUB $NODE $NODE-2 >/dev/null 2>&1 || true
  docker network rm $NET >/dev/null 2>&1 || true
}
trap cleanup EXIT
fail() { echo "FAIL: $*"; exit 1; }

echo "== build (linux/$GOARCH)"
(cd "${SERVER_DIR:-$repo/server}" && CGO_ENABLED=0 GOOS=linux GOARCH=$GOARCH go build -o "$WORK/bin/server" ./cmd/server && go build -o "$WORK/bin/kinherd" ./cmd/kinherd)
(cd "$nodedir" && make $GOARCH VERSION=0.0.0-installtest >/dev/null)
docker build -q --platform "$PLATFORM" -t $IMG - >/dev/null <<'EOF'
FROM ubuntu:22.04@sha256:9abcaffc92a5279fff3a6a41635c0800ea33e528425fb389658806476e7defde
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends curl ca-certificates python3 openssl >/dev/null \
 && rm -rf /var/lib/apt/lists/* && useradd -m -u 1000 -s /bin/bash node
USER node
WORKDIR /home/node
EOF

echo "== simulated release"
R=$WORK/release
rm -f "$R"/*
cp "$nodedir/dist/kinherd-node-linux-$GOARCH" "$R/"
cp "$TFLITE_DIR/libtensorflowlite_c-linux-$GOARCH.so" "$R/" || fail "no libtensorflowlite_c-linux-$GOARCH.so in $TFLITE_DIR"
cp "$nodedir/install/install.sh" "$R/"
(cd "$R" && shasum -a 256 -- * > SHA256SUMS && cat SHA256SUMS)

echo "== publisher key, signed SHA256SUMS, signed package and recipe"
[ -f "$WORK/keys/test.key" ] || "$WORK/bin/kinherd" keygen -out "$WORK/keys" -name test >/dev/null
PUB=$(tr -d '\n' < "$WORK/keys/test.pub")
"$WORK/bin/kinherd" release manifest -release node-v0.0.0-installtest "$R" >/dev/null
"$WORK/bin/kinherd" release sign-sums -key "$WORK/keys/test.key" "$R" >/dev/null
"$WORK/bin/kinherd" release verify-sums -pub "$WORK/keys/test.pub" "$R"
P=$WORK/pkg/$(basename "$PKG"); rm -rf "$P"; mkdir -p "$P"
for f in "$PKG"/*; do case "$f" in *.md) ;; *) cp "$f" "$P/" ;; esac; done
"$WORK/bin/kinherd" sign -key "$WORK/keys/test.key" "$P/manifest.json" >/dev/null
KEYID=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["signature"]["keyId"])' "$P/manifest.json")
MID=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["id"])' "$P/manifest.json")
"$WORK/bin/kinherd" sign -key "$WORK/keys/test.key" -o "$WORK/recipe.yaml" "$repo/docs/examples/linux-cpu-efficientnet.yaml" >/dev/null

echo "== start release server and hub"
cleanup; trap cleanup EXIT
docker network create $NET >/dev/null
docker run -d --name $REL --network $NET --platform "$PLATFORM" -v "$R:/srv:ro" $IMG python3 -m http.server -d /srv 8000 >/dev/null
ADMIN=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
docker run -d --name $HUB --network $NET --platform "$PLATFORM" -p 127.0.0.1:$PORT:8080 -v "$WORK/bin:/opt/hub:ro" \
  -e AIGW_LISTEN=0.0.0.0:8080 -e AIGW_DATA_DIR=/tmp/data -e AIGW_ADMIN_KEY="$ADMIN" -e AIGW_KEY_PEPPER=install-test-pepper-0123456789abcdef \
  -e AIGW_NAME=install-hub -e AIGW_PUBLISHER_KEYS="$PUB" -e AIGW_TRUST_DEV_KEY=false $IMG /opt/hub/server >/dev/null
for _ in $(seq 100); do curl -fsS "$BASE/readyz" >/dev/null 2>&1 && break; sleep 0.2; done
curl -fsS "$BASE/healthz"; echo
export AIGW_HUB=$BASE AIGW_ADMIN_KEY=$ADMIN
"$WORK/bin/kinherd" package push "$P"
"$WORK/bin/kinherd" recipe push "$WORK/recipe.yaml"

echo "== install: curl -fsSL …/install.sh | sh -s -- --hub … --publisher $KEYID"
docker run -d --name $NODE --network $NET --platform "$PLATFORM" $IMG sleep infinity >/dev/null
RELTAG=node-v0.0.0-installtest
INSTALL="curl -fsSL http://$REL:8000/install.sh | AIGW_RELEASE_URL=http://$REL:8000 sh -s -- --version $RELTAG --hub http://$HUB:8080 --publisher $KEYID --publisher-key $KEYID=$PUB --name installer-test"
docker exec $NODE sh -c "$INSTALL > /home/node/install.log 2>&1" &
INST_PID=$!
CODE=""
for _ in $(seq 150); do
  CODE=$(docker exec $NODE sh -c 'sed -n "s/^ *code  *\([A-Z2-7]\{4\}-[A-Z2-7]\{4\}\).*/\1/p" /home/node/install.log' 2>/dev/null || true)
  [ -n "$CODE" ] && break; sleep 0.2
done
[ -n "$CODE" ] || { docker exec $NODE cat /home/node/install.log; fail "no user code"; }
RID=$(curl -fsS -H "Authorization: Bearer $ADMIN" "$BASE/v1/admin/device-auth?userCode=$CODE" | python3 -c 'import json,sys; print(json.load(sys.stdin)["request"]["id"])')
curl -fsS -H "Authorization: Bearer $ADMIN" -X POST "$BASE/v1/admin/device-auth/$RID/approve" >/dev/null
wait $INST_PID || { docker exec $NODE cat /home/node/install.log; fail "installer exited non-zero"; }
docker exec $NODE cat /home/node/install.log
LOG=$(docker exec $NODE cat /home/node/install.log)
for want in "SHA256SUMS: signed by $KEYID (release node-v0.0.0-installtest; checked with openssl)" "kinherd-node-linux-$GOARCH: sha256 ok" "libtensorflowlite_c-linux-$GOARCH.so: sha256 ok" "usable compute APIs: tflite" \
            "Paired with install-hub" "Trusting publisher key(s) $KEYID" "No systemd user session"; do
  grep -qF "$want" <<<"$LOG" || fail "installer output lacks: $want"
done
docker exec $NODE sh -c 'test -x ~/.local/bin/kinherd-node && test -f ~/.local/lib/aigw-node/libtensorflowlite_c.so && stat -c "%a %n" ~/.config/aigw-node/credentials.json ~/.local/bin/kinherd-node ~/.local/lib/aigw-node/libtensorflowlite_c.so'

echo "== run the node; the recipe installs the package"
docker exec -d $NODE sh -c '$HOME/.local/bin/kinherd-node run --idle-minutes 0 > /home/node/run.log 2>&1'
CLIENT=$(curl -fsS -H "Authorization: Bearer $ADMIN" -d '{"name":"install-client","scopes":["*"]}' "$BASE/v1/admin/keys" | python3 -c 'import json,sys; print(json.load(sys.stdin)["secret"])')
for _ in $(seq 120); do curl -fsS -H "Authorization: Bearer $CLIENT" "$BASE/v1/models" | grep -q "\"$MID\"" && break; sleep 1; done
curl -fsS -H "Authorization: Bearer $CLIENT" "$BASE/v1/models" | grep -q "\"$MID\"" || { docker exec $NODE tail -30 /home/node/run.log; fail "model never listed"; }
python3 - "$WORK/photo.png" <<'PY'
import sys, struct, zlib
w=h=64
rows=b''.join(b'\x00'+b''.join(bytes([x*4,y*4,128]) for x in range(w)) for y in range(h))
def chunk(t,d): return struct.pack('>I',len(d))+t+d+struct.pack('>I',zlib.crc32(t+d)&0xffffffff)
open(sys.argv[1],'wb').write(b'\x89PNG\r\n\x1a\n'+chunk(b'IHDR',struct.pack('>IIBBBBB',w,h,8,2,0,0,0))+chunk(b'IDAT',zlib.compress(rows))+chunk(b'IEND',b''))
PY
RUN=$(curl -fsS -H "Authorization: Bearer $CLIENT" --data-binary @"$WORK/photo.png" "$BASE/v1/models/$MID/run")
echo "$RUN"
grep -q '"via":"install-hub"' <<<"$RUN" || fail "run not routed through the hub"
docker exec $NODE sh -c '$HOME/.local/bin/kinherd-node status' | tee "$WORK/status.txt"
grep -q "Runtime:  tflite 2.18" "$WORK/status.txt" || fail "the node did not load the release's TFLite library"

echo "== installer again: already paired, binary replaced in place; no openssl, so the installed kinherd-node checks the signature"
docker exec $NODE sh -c "curl -fsSL http://$REL:8000/install.sh | AIGW_OPENSSL=/nonexistent AIGW_RELEASE_URL=http://$REL:8000 sh -s -- --version $RELTAG --hub http://$HUB:8080 --publisher $KEYID --publisher-key $KEYID=$PUB" > "$WORK/again.log" 2>&1 \
  || { cat "$WORK/again.log"; fail "second install failed"; }
grep -q "Already paired" "$WORK/again.log" || { cat "$WORK/again.log"; fail "second install tried to pair again"; }
grep -q "SHA256SUMS: signature ok (release node-v0.0.0-installtest; checked with the installed" "$WORK/again.log" || { cat "$WORK/again.log"; fail "the installed node did not verify"; }
# the installed node is paired with (and trusts) $KEYID, but install.sh does not let it add its own keys: without
# --publisher-key the only candidate is the built-in release key, which --publisher filters out
if docker exec $NODE sh -c "curl -fsSL http://$REL:8000/install.sh | AIGW_OPENSSL=/nonexistent AIGW_RELEASE_URL=http://$REL:8000 sh -s -- --version $RELTAG --hub http://$HUB:8080 --publisher $KEYID" > "$WORK/again.log" 2>&1; then
  cat "$WORK/again.log"; fail "the installed node verified with its own paired keys"
fi
grep -q "no publisher keys to verify with" "$WORK/again.log" || { cat "$WORK/again.log"; fail "no own-keys refusal"; }

echo "== tampered releases: refused, nothing installed"
docker run -d --name $NODE-2 --network $NET --platform "$PLATFORM" $IMG sleep infinity >/dev/null
FILES="install.sh SHA256SUMS SHA256SUMS.sig kinherd-node-linux-$GOARCH libtensorflowlite_c-linux-$GOARCH.so"
refused() { # refused NAME EXPECTED-MESSAGE SETUP [ENV]
  docker exec $NODE-2 sh -c "rm -rf rel && mkdir -p rel && cd rel && for f in $FILES; do curl -fsSO http://$REL:8000/\$f; done && $3"
  if docker exec $NODE-2 sh -c "${4:-} AIGW_RELEASE_URL=file:///home/node/rel sh rel/install.sh --version $RELTAG --no-pair --publisher-key $KEYID=$PUB" > "$WORK/tamper.log" 2>&1; then
    cat "$WORK/tamper.log"; fail "installer accepted $1"
  fi
  grep -qF "$2" "$WORK/tamper.log" || { cat "$WORK/tamper.log"; fail "$1: no \"$2\" message"; }
  docker exec $NODE-2 sh -c 'test ! -e ~/.local/bin/kinherd-node' || fail "binary installed despite $1"
  echo "    $1: refused ($2)"
}
refused "a tampered binary" "checksum mismatch" "echo evil > kinherd-node-linux-$GOARCH"
refused "a tampered SHA256SUMS" "does not verify" "awk '{ printf \"%064d  %s\\n\", 0, \$2 }' SHA256SUMS > s && mv s SHA256SUMS"
refused "an unsigned release" "has no SHA256SUMS.sig" "rm SHA256SUMS.sig"
refused "no verifier" "cannot check the release signature" "true" "AIGW_OPENSSL=/nonexistent"
docker exec $NODE-2 sh -c 'rm -rf rel && mkdir rel'
for f in $FILES; do docker exec $NODE-2 sh -c "cd rel && curl -fsSO http://$REL:8000/$f"; done
if docker exec $NODE-2 sh -c "AIGW_RELEASE_URL=file:///home/node/rel sh rel/install.sh --version $RELTAG --no-pair" > "$WORK/tamper.log" 2>&1; then
  cat "$WORK/tamper.log"; fail "installer accepted a release signed by a key it does not trust"
fi
grep -q "signed only by keys this installer does not trust" "$WORK/tamper.log" || { cat "$WORK/tamper.log"; fail "no untrusted-key message"; }
if docker exec $NODE-2 sh -c "AIGW_RELEASE_URL=file:///home/node/rel sh rel/install.sh --no-pair --publisher-key $KEYID=$PUB" > "$WORK/tamper.log" 2>&1; then
  cat "$WORK/tamper.log"; fail "installer accepted a release location without --version"
fi
grep -q "needs --version" "$WORK/tamper.log" || { cat "$WORK/tamper.log"; fail "no --version message"; }
echo "    a release URL without --version: refused"
echo "== root is refused"
if docker exec -u 0 $NODE-2 sh /home/node/rel/install.sh --no-pair > "$WORK/root.log" 2>&1; then fail "installer ran as root"; fi
grep -q "do not run this as root" "$WORK/root.log" || { cat "$WORK/root.log"; fail "no root refusal"; }

echo "== uninstall"
docker exec $NODE sh -c "curl -fsSL http://$REL:8000/install.sh | sh -s -- --uninstall"
docker exec $NODE sh -c 'for p in ~/.local/bin/kinherd-node ~/.local/lib/aigw-node ~/.config/aigw-node ~/.local/share/aigw-node ~/.local/state/aigw-node; do test ! -e "$p" || { echo "left behind: $p"; exit 1; }; done' \
  || fail "uninstall left files"
sleep 3
if curl -fsS -H "Authorization: Bearer $CLIENT" "$BASE/v1/models" | grep -q "\"$MID\""; then fail "the node still serves after uninstall"; fi
echo "INSTALL E2E OK ($PLATFORM, work dir $WORK)"
