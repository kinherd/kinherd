#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# End-to-end test of the Linux node against a local hub, all in Docker on this machine (no production hub):
#   hub container (server/ built for linux) + node container (Debian + libtensorflow-lite) on a private network.
# Steps: build → test publisher key → sign a model package and a linux recipe → start hub → push both →
# node probe → device-flow pairing (approved through the admin API) → run → recipe applied → one real run through
# the hub → registry has the node's benchmark.
#
#   node-linux/test/e2e.sh [WORK_DIR] [PACKAGE_DIR] [IMAGE.jpg]
# PACKAGE_DIR defaults to models/efficientnet-lite4-int8 of the main checkout. KEEP=1 leaves containers running.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
nodedir=$(dirname "$here")
repo=$(dirname "$nodedir")
WORK=${1:-$(mktemp -d)}
PKG=${2:-$repo/models/efficientnet-lite4-int8}
IMG=${3:-}
ARCH=$(uname -m); case $ARCH in arm64|aarch64) GOARCH=arm64 ;; *) GOARCH=amd64 ;; esac
NET=aigw-e2e; HUB=aigw-e2e-hub; NODE=aigw-e2e-node; PORT=18080
BASE=http://127.0.0.1:$PORT
mkdir -p "$WORK"/{bin,keys,pkg}

cleanup() {
  if [ "${KEEP:-}" = 1 ]; then echo "KEEP=1: containers $HUB $NODE left running"; return; fi
  docker rm -f $HUB $NODE >/dev/null 2>&1 || true
  docker network rm $NET >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "== build (linux/$GOARCH)"
(cd "$repo/server" && CGO_ENABLED=0 GOOS=linux GOARCH=$GOARCH go build -o "$WORK/bin/server" ./cmd/server && go build -o "$WORK/bin/kinherd" ./cmd/kinherd)
(cd "$nodedir" && make $GOARCH >/dev/null)
docker build -q -t kinherd-node-test "$here" >/dev/null

echo "== test publisher key, signed package and recipe"
[ -f "$WORK/keys/e2e.key" ] || "$WORK/bin/kinherd" keygen -out "$WORK/keys" -name e2e >/dev/null
PUB=$(tr -d '\n' < "$WORK/keys/e2e.pub")
rm -rf "$WORK/pkg/$(basename "$PKG")"; mkdir -p "$WORK/pkg/$(basename "$PKG")"
for f in "$PKG"/*; do case "$f" in *.md) ;; *) cp "$f" "$WORK/pkg/$(basename "$PKG")/" ;; esac; done
MF="$WORK/pkg/$(basename "$PKG")/manifest.json"
"$WORK/bin/kinherd" sign -key "$WORK/keys/e2e.key" "$MF" >/dev/null
KEYID=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["signature"]["keyId"])' "$MF")
MID=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["id"])' "$MF")
MVER=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["version"])' "$MF")
cat > "$WORK/recipe.yaml" <<EOF
schema: 1
id: e2e-linux-docker
version: 1
title: Linux node in Docker — $MID on XNNPACK (CPU)
match:
  os: {linux: ">=5"}
  abi: [aarch64, x86_64]
node:
  adapter: linux
  config: {queueSize: 4}
models:
  - id: $MID
    version: "$MVER"
    accelerators: [cpu]
    tweaks: {numThreads: 4}
verify:
  benchmark:
    model: $MID
    expect: {p50InvokeMs: "<5000"}
knownIssues: ["test recipe made by node-linux/test/e2e.sh"]
author: e2e
EOF
"$WORK/bin/kinherd" sign -key "$WORK/keys/e2e.key" "$WORK/recipe.yaml" >/dev/null

echo "== start hub (container $HUB, published on 127.0.0.1:$PORT only)"
cleanup; trap cleanup EXIT
docker network create $NET >/dev/null
ADMIN=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
docker run -d --name $HUB --network $NET -p 127.0.0.1:$PORT:8080 -v "$WORK/bin:/opt/hub:ro" \
  -e AIGW_LISTEN=0.0.0.0:8080 -e AIGW_DATA_DIR=/tmp/data -e AIGW_ADMIN_KEY="$ADMIN" -e AIGW_KEY_PEPPER=e2e-pepper-0123456789abcdef0123456789 \
  -e AIGW_NAME=e2e-hub -e AIGW_PUBLIC_BASE=http://$HUB:8080 -e AIGW_PUBLISHER_KEYS="$PUB" -e AIGW_TRUST_DEV_KEY=false \
  -e AIGW_METRICS_ADDR=127.0.0.1:9102 kinherd-node-test /opt/hub/server >/dev/null
for _ in $(seq 100); do curl -fsS "$BASE/readyz" >/dev/null 2>&1 && break; sleep 0.2; done
curl -fsS "$BASE/healthz"; echo
export AIGW_HUB=$BASE AIGW_ADMIN_KEY=$ADMIN
"$WORK/bin/kinherd" package push "$(dirname "$MF")" | head -c 300; echo
"$WORK/bin/kinherd" recipe push "$WORK/recipe.yaml" | head -c 300; echo

echo "== node container: probe"
docker run -d --name $NODE --network $NET -v "$nodedir/dist:/opt/aigw:ro" -e AIGW_NODE_HOME=/home/node/aigw kinherd-node-test sleep infinity >/dev/null
NODEBIN=/opt/aigw/kinherd-node-linux-$GOARCH
docker exec $NODE $NODEBIN probe --bench 30s > "$WORK/probe.json"
python3 -c 'import json,sys; p=json.load(open(sys.argv[1])); print(p["cpu"]["model"], p["cpu"]["isa"], p["bench"]["runtimes"][0])' "$WORK/probe.json"

echo "== pair (device flow); approve through the admin API"
docker exec $NODE sh -c "$NODEBIN pair --hub http://$HUB:8080 --publisher $KEYID --name e2e-linux > /home/node/pair.log 2>&1" &
PAIR_PID=$!
CODE=""
for _ in $(seq 50); do
  CODE=$(docker exec $NODE sh -c 'sed -n "s/^ *code  *\([A-Z2-7]\{4\}-[A-Z2-7]\{4\}\).*/\1/p" /home/node/pair.log' 2>/dev/null || true)
  [ -n "$CODE" ] && break; sleep 0.2
done
[ -n "$CODE" ] || { docker exec $NODE cat /home/node/pair.log; echo "FAIL: no user code"; exit 1; }
echo "user code $CODE"
REQ=$(curl -fsS -H "Authorization: Bearer $ADMIN" "$BASE/v1/admin/device-auth?userCode=$CODE")
echo "$REQ" | head -c 400; echo
RID=$(echo "$REQ" | python3 -c 'import json,sys; print(json.load(sys.stdin)["request"]["id"])')
curl -fsS -H "Authorization: Bearer $ADMIN" -X POST "$BASE/v1/admin/device-auth/$RID/approve" >/dev/null
wait $PAIR_PID
docker exec $NODE cat /home/node/pair.log
docker exec $NODE sh -c 'stat -c "%a %n" /home/node/aigw/config/credentials.json'

echo "== run the node"
docker exec -d $NODE sh -c "$NODEBIN run --idle-minutes 0 > /home/node/run.log 2>&1"
for _ in $(seq 120); do
  if curl -fsS -H "Authorization: Bearer $ADMIN" "$BASE/v1/admin/recipes/e2e-linux-docker" | grep -q '"status":"applied"'; then break; fi
  sleep 1
done
curl -fsS -H "Authorization: Bearer $ADMIN" "$BASE/v1/admin/recipes/e2e-linux-docker" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(json.dumps(d.get("status"), indent=1))'

echo "== a run through the hub"
CLIENT=$(curl -fsS -H "Authorization: Bearer $ADMIN" -d '{"name":"e2e-client","scopes":["*"]}' "$BASE/v1/admin/keys" | sed -n 's/.*"secret":"\(sk-aigw-[A-Za-z0-9]*\)".*/\1/p')
if [ -z "$IMG" ]; then IMG="$WORK/photo.jpg"; python3 - "$IMG" <<'PY'
import sys, struct, zlib
# a 64x64 gradient PNG (named .jpg is fine: the node sniffs the format)
w=h=64
rows=b''.join(b'\x00'+b''.join(bytes([x*4,y*4,128]) for x in range(w)) for y in range(h))
def chunk(t,d): return struct.pack('>I',len(d))+t+d+struct.pack('>I',zlib.crc32(t+d)&0xffffffff)
open(sys.argv[1],'wb').write(b'\x89PNG\r\n\x1a\n'+chunk(b'IHDR',struct.pack('>IIBBBBB',w,h,8,2,0,0,0))+chunk(b'IDAT',zlib.compress(rows))+chunk(b'IEND',b''))
PY
fi
for _ in $(seq 30); do curl -fsS -H "Authorization: Bearer $CLIENT" "$BASE/v1/models" | grep -q "\"$MID\"" && break; sleep 1; done
curl -fsS -H "Authorization: Bearer $CLIENT" "$BASE/v1/models" | head -c 600; echo
RUN=$(curl -fsS -H "Authorization: Bearer $CLIENT" -H 'Content-Type: image/jpeg' --data-binary @"$IMG" "$BASE/v1/models/$MID/run")
echo "$RUN" > "$WORK/run.json"
echo "$RUN"
echo "$RUN" | grep -q '"via":"e2e-hub"' || { echo "FAIL: run not routed through the hub"; docker exec $NODE tail -40 /home/node/run.log; exit 1; }

echo "== guest policy: CPU load from another process pauses the node; the hub stops routing to it"
NCPU=$(docker exec $NODE nproc)
docker exec -d $NODE sh -c "for i in \$(seq $NCPU); do timeout 25 sh -c 'while :; do :; done' & done; wait"
for _ in $(seq 20); do docker exec $NODE $NODEBIN status | grep -q 'PAUSED' && break; sleep 1; done
docker exec $NODE $NODEBIN status | grep '^Policy'
sleep 3 # the pause heartbeat reaches the hub
if curl -fsS -H "Authorization: Bearer $CLIENT" "$BASE/v1/models" | grep -q "\"$MID\""; then echo "FAIL: paused model still listed"; exit 1; fi
CODE_PAUSED=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $CLIENT" -H 'Content-Type: image/jpeg' --data-binary @"$IMG" "$BASE/v1/models/$MID/run")
echo "run while paused: HTTP $CODE_PAUSED"
[ "$CODE_PAUSED" != 200 ] || { echo "FAIL: served while paused"; exit 1; }
for _ in $(seq 60); do curl -fsS -H "Authorization: Bearer $CLIENT" "$BASE/v1/models" | grep -q "\"$MID\"" && break; sleep 1; done
docker exec $NODE $NODEBIN status | grep '^Policy'
curl -fsS -H "Authorization: Bearer $CLIENT" "$BASE/v1/models" | grep -q "\"$MID\"" || { echo "FAIL: did not resume"; exit 1; }
echo "resumed after the load ended"

echo "== registry (benchmark from the node)"
curl -fsS -H "Authorization: Bearer $CLIENT" "$BASE/v1/registry?model=$MID" | head -c 800; echo
echo "== node status"
docker exec $NODE $NODEBIN status
docker exec $NODE tail -25 /home/node/run.log
echo "E2E OK (work dir $WORK)"
