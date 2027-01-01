#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# End-to-end check on this machine: build → start the hub → create keys → start a fake node →
# GET /v1/models, POST /v1/models/{id}/run, POST /openai/v1/embeddings. Needs go and curl only.
#   server/scripts/e2e.sh            (PORT=18080 by default)
set -euo pipefail
cd "$(dirname "$0")/.."
PORT=${PORT:-18080}
BASE=http://127.0.0.1:$PORT
WORK=$(mktemp -d)
cleanup() { kill ${NODE_PID:-} ${HUB_PID:-} 2>/dev/null || true; wait 2>/dev/null || true; rm -rf "$WORK"; }
trap cleanup EXIT

echo "== build"
CGO_ENABLED=0 go build -o "$WORK/server" ./cmd/server
CGO_ENABLED=0 go build -o "$WORK/fakenode" ./cmd/fakenode

ADMIN=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
echo "== start hub on :$PORT"
AIGW_LISTEN=127.0.0.1:$PORT AIGW_DATA_DIR="$WORK/data" AIGW_ADMIN_KEY="$ADMIN" AIGW_KEY_PEPPER=e2e-pepper-0123456789abcdef0123456789 \
  AIGW_NAME=e2e-hub METRICS_ADDR=127.0.0.1:$((PORT + 1)) "$WORK/server" >"$WORK/hub.log" 2>&1 &
HUB_PID=$!
for _ in $(seq 50); do curl -fsS "$BASE/readyz" >/dev/null 2>&1 && break; sleep 0.1; done
curl -fsS "$BASE/healthz"; echo

secret() { sed -n 's/.*"secret":"\(sk-aigw-[A-Za-z0-9]*\)".*/\1/p'; }
echo "== create keys"
NODE_KEY=$(curl -fsS -H "Authorization: Bearer $ADMIN" -d '{"name":"fake-tv","kind":"node"}' "$BASE/v1/admin/keys" | secret)
CLIENT_KEY=$(curl -fsS -H "Authorization: Bearer $ADMIN" -d '{"name":"e2e-client","scopes":["stub-*"],"ratePerMinute":60}' "$BASE/v1/admin/keys" | secret)
[ -n "$NODE_KEY" ] && [ -n "$CLIENT_KEY" ] || { echo "key creation failed"; cat "$WORK/hub.log"; exit 1; }

echo "== start fake node"
"$WORK/fakenode" -hub "ws://127.0.0.1:$PORT" -token "$NODE_KEY" -name "Fake TV" >"$WORK/node.log" 2>&1 &
NODE_PID=$!
for _ in $(seq 50); do
  curl -fsS -H "Authorization: Bearer $CLIENT_KEY" "$BASE/v1/models" | grep -q '"stub-embed"' && break; sleep 0.1
done

echo "== GET /v1/models"
curl -fsS -H "Authorization: Bearer $CLIENT_KEY" "$BASE/v1/models"; echo

JPEG_B64='/9j/2wCEABALDA4MChAODQ4SERATGCgaGBYWGDEjJR0oOjM9PDkzODdASFxOQERXRTc4UG1RV19iZ2hnPk1xeXBkeFxlZ2MBERISGBUYLxoaL2NCOEJjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY2NjY//AABEIAAQABAMBIgACEQEDEQH/xAGiAAABBQEBAQEBAQAAAAAAAAAAAQIDBAUGBwgJCgsQAAIBAwMCBAMFBQQEAAABfQECAwAEEQUSITFBBhNRYQcicRQygZGhCCNCscEVUtHwJDNicoIJChYXGBkaJSYnKCkqNDU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6g4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2drh4uPk5ebn6Onq8fLz9PX29/j5+gEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoLEQACAQIEBAMEBwUEBAABAncAAQIDEQQFITEGEkFRB2FxEyIygQgUQpGhscEJIzNS8BVictEKFiQ04SXxFxgZGiYnKCkqNTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqCg4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2dri4+Tl5ufo6ery8/T19vf4+fr/2gAMAwEAAhEDEQA/AH2elWn2df3dT/2Vaf8APOprP/j3Wp6wlVnd6joVqns4+89j/9k='
printf '%s' "$JPEG_B64" | base64 -d >"$WORK/photo.jpg" 2>/dev/null || printf '%s' "$JPEG_B64" | base64 -D >"$WORK/photo.jpg"

echo "== POST /v1/models/stub-embed/run"
RUN=$(curl -fsS -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: image/jpeg' --data-binary @"$WORK/photo.jpg" "$BASE/v1/models/stub-embed/run")
echo "$RUN"
echo "$RUN" | grep -q '"via":"e2e-hub"' || { echo "FAIL: run not routed through the hub"; exit 1; }

echo "== POST /openai/v1/embeddings"
EMB=$(curl -fsS -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json' \
  -d "{\"model\":\"stub-embed\",\"input\":[{\"type\":\"image_url\",\"image_url\":{\"url\":\"data:image/jpeg;base64,$JPEG_B64\"}}]}" \
  "$BASE/openai/v1/embeddings")
echo "$EMB"
echo "$EMB" | grep -q '"object":"embedding"' || { echo "FAIL: no embedding"; exit 1; }

echo "== text input is a clear 400"
CODE=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $CLIENT_KEY" -d '{"model":"stub-embed","input":"a cat"}' "$BASE/openai/v1/embeddings")
echo "$CODE"
[ "$CODE" = 400 ] || { echo "FAIL: text input is not refused with 400"; exit 1; }

echo "== registry has the fake node's benchmark"
REG=$(curl -fsS -H "Authorization: Bearer $CLIENT_KEY" "$BASE/v1/registry?model=stub-embed")
echo "$REG" | grep -q '"submittedBy":"fake-tv"' || { echo "FAIL: no benchmark of the fake node"; exit 1; }

echo "== metrics on the separate listener"
curl -fsS "http://127.0.0.1:$((PORT + 1))/metrics" | grep -E '^aigateway_(nodes_online|requests_total)' | head -5
echo "E2E OK"
