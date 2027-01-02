#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# A chat for credits on somebody else's computer, with the real programs: the hub, a node, and a llama-server that serves
# a tiny model from a signed package in its sandbox. The owner offers the model, another account asks for a sealed answer
# through `kinherd proxy` and pays once, and the offer ends with "stop offering everything". The publisher's key is made
# here and thrown away. Only loopback and free ports; needs Go, curl, openssl and python3.
#
#   scripts/llama-test.sh LLAMA_SERVER MODEL.gguf systemd|bwrap|sandbox-exec
#
# The last word is the sandbox llama-server has to get on this machine. The model needs a context of 1024 tokens, and 2 as
# the token that ends a text.
set -euo pipefail
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
usage="usage: llama-test.sh LLAMA_SERVER MODEL.gguf systemd|bwrap|sandbox-exec"
LLAMA=$(realpath "${1:?$usage}") GGUF=$(realpath "${2:?$usage}") SANDBOX=${3:?$usage}
[ "${LLAMA##*/}" = llama-server ] || { echo "llama-test: $LLAMA has to be called llama-server" >&2; exit 1; }
W=$(mktemp -d "$HOME/.llama-test.XXXXXX") # not in /tmp, which the sandboxes hide
NODE="" HUB="" FRONT="" PROXY=""
cleanup() {
  kill ${PROXY:+"$PROXY"} ${NODE:+"$NODE"} ${FRONT:+"$FRONT"} ${HUB:+"$HUB"} 2>/dev/null || true
  wait 2>/dev/null || true
  rm -rf "$W"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
fail() {
  echo "FAIL: $*" >&2
  for l in pair node hub front proxy; do
    echo "== last lines of $l.log" >&2
    { grep -v '"path":"/\(v1/models\|readyz\)"' "$W/$l.log" | tail -25; } >&2 2>/dev/null || true
  done
  exit 1
}
trap 'fail "line $LINENO"' ERR
wait_for() { # SECONDS COMMAND...: until the command succeeds
  local end=$((SECONDS + $1)); shift
  until "$@"; do [ $SECONDS -lt $end ] || return 1; sleep 0.2; done
}
value() { python3 -I -c 'import json, sys; d = json.load(sys.stdin); print(eval(sys.argv[1]))' "$1"; } # EXPRESSION of d, the JSON on stdin

echo "== build"
(cd "$repo/server" && CGO_ENABLED=0 go build -o "$W/" ./cmd/server ./cmd/kinherd)
(cd "$repo/node-linux" && CGO_ENABLED=0 go build -o "$W/" ./cmd/kinherd-node)

echo "== a signed package"
mkdir "$W/tiny-chat"
cp "$GGUF" "$W/tiny-chat/model.gguf"
# f16: a head of this model is narrower than a block of the q8_0 cache
cat >"$W/tiny-chat/manifest.json" <<'J'
{"schema": 1, "id": "tiny-chat", "version": "1", "name": "Tiny chat", "task": "chat", "file": "model.gguf", "runtime": "llama.cpp",
 "accelerators": ["cpu"], "memoryMB": 300, "llm": {"contextSize": 1024, "kvType": "f16"}}
J
adapter=linux
[ "$(uname)" != Darwin ] || adapter=mac
cat >"$W/recipe.yaml" <<Y
schema: 1
id: tiny-chat
version: 1
title: Tiny chat model
match: {os: {$adapter: ">=1"}}
node: {adapter: $adapter}
models: [{id: tiny-chat, version: "1"}]
author: test
Y
"$W/kinherd" keygen -out "$W" -name test >/dev/null
"$W/kinherd" sign -hash -key "$W/test.key" "$W/tiny-chat/manifest.json"
"$W/kinherd" sign -key "$W/test.key" "$W/recipe.yaml"

echo "== hub with credits"
read -r PORT METRICS FRONT_PORT PROXY_PORT < <(python3 -I -c 'import socket
s = [socket.socket() for _ in range(4)]
for x in s: x.bind(("127.0.0.1", 0))
print(*(x.getsockname()[1] for x in s))')
BASE=http://127.0.0.1:$PORT
ADMIN=$(openssl rand -hex 32)
AIGW_LISTEN=127.0.0.1:$PORT AIGW_PUBLIC_BASE=$BASE AIGW_METRICS_ADDR=127.0.0.1:$METRICS AIGW_LAN_LISTEN=off AIGW_DATA_DIR=$W/data \
  AIGW_ADMIN_KEY=$ADMIN AIGW_KEY_PEPPER=$(openssl rand -hex 32) AIGW_PUBLISHER_KEYS=$(cat "$W/test.pub") AIGW_TRUSTED_PROXIES=127.0.0.1 \
  AIGW_MARKETPLACE=on AIGW_MARKET_PRICE_TABLE=true AIGW_MARKET_MIN_PRICE=1 AIGW_MARKET_MAX_PRICE=100 AIGW_MARKET_FEE_PERCENT=15 \
  "$W/server" >"$W/hub.log" 2>&1 &
HUB=$!
ready() { curl -fsS "$1/readyz" >/dev/null 2>&1; }
wait_for 20 ready "$BASE" || fail "the hub did not start"
# The other account is on another network, as the hub's reverse proxy says: from one network nobody earns credits.
cat >"$W/front.py" <<'P'
import sys, urllib.error, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

class Front(BaseHTTPRequestHandler):
    def log_message(self, *args): pass

    def do_GET(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0))) or None
        try:
            res = urllib.request.urlopen(urllib.request.Request(sys.argv[2] + self.path, body, {**self.headers, "X-Forwarded-For": "203.0.113.7"}, method=self.command))
        except urllib.error.HTTPError as e:
            res = e
        answer = res.read()
        self.send_response(res.status)
        for k, v in res.headers.items():
            if k not in ("Content-Length", "Transfer-Encoding", "Connection"): self.send_header(k, v)
        self.send_header("Content-Length", str(len(answer)))
        self.end_headers()
        self.wfile.write(answer)

    do_POST = do_GET

ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), Front).serve_forever()
P
python3 -I "$W/front.py" "$FRONT_PORT" "$BASE" >"$W/front.log" 2>&1 &
FRONT=$!
wait_for 10 ready "http://127.0.0.1:$FRONT_PORT" || fail "the hub does not answer behind its reverse proxy"
admin() { curl -fsS -H "Authorization: Bearer $ADMIN" "$@"; }
export AIGW_HUB=$BASE
AIGW_ADMIN_KEY=$ADMIN "$W/kinherd" package push "$W/tiny-chat" >/dev/null
AIGW_ADMIN_KEY=$ADMIN "$W/kinherd" recipe push "$W/recipe.yaml" >/dev/null
admin -X PUT -d '{"version":"1","sizeMultipliers":{"S":1,"M":4,"L":16},"maxPrice":100,"models":{"tiny-chat":4}}' "$BASE/v1/admin/credits/prices" >/dev/null
SELLER=$(admin -d '{"name":"seller","scopes":["tiny-chat","listings:write"]}' "$BASE/v1/admin/keys" | value 'd["secret"]')
account=$(admin -d '{"name":"buyer"}' "$BASE/v1/admin/owners" | value 'd["owner"]["id"]')
admin -d '{"credits":"50"}' "$BASE/v1/admin/owners/$account/grant" >/dev/null
BUYER=$(admin -d '{"name":"buyer","scopes":["tiny-chat"],"reach":"market"}' "$BASE/v1/admin/owners/$account/keys" | value 'd["secret"]')

echo "== node: pair, install the package, start llama-server"
export AIGW_NODE_HOME=$W/home
(umask 077 && mkdir -p "$W/home/config" && echo '{"benchBudgetSec":0,"autoUpdate":false}' >"$W/home/config/config.json")
"$W/kinherd-node" pair --hub "$BASE" --name computer --trust-offered-keys >"$W/pair.log" 2>&1 &
NODE=$!
code() { sed -n 's/^ *code  *\([A-Z2-7]\{4\}-[A-Z2-7]\{4\}\).*/\1/p' "$W/pair.log" | grep .; }
wait_for 20 code >/dev/null || fail "the node shows no pairing code"
id=$(admin "$BASE/v1/admin/device-auth?userCode=$(code)" | value 'd["request"]["id"]') || fail "the hub does not know the pairing code"
admin -X POST "$BASE/v1/admin/device-auth/$id/approve" >/dev/null || fail "the hub did not approve the device"
wait "$NODE" || fail "pairing"
PATH="$(dirname "$LLAMA"):$PATH" "$W/kinherd-node" run --always >"$W/node.log" 2>&1 &
NODE=$!
call() { curl -sS --max-time 30 -H "Authorization: Bearer $1" "${@:2}"; } # KEY CURL-ARGUMENTS...
listed() { call "$SELLER" "$BASE/v1/models" | grep -q '"tiny-chat"'; }
wait_for 120 listed || { "$W/kinherd-node" status >&2; fail "the hub does not list the node's model"; }

echo "== others may use it: the node and the hub say so"
loaded() { "$W/kinherd-node" status >"$W/status" && grep -q "^  tiny-chat  *loaded" "$W/status"; }
wait_for 30 loaded || fail "the node's status does not say that the model is loaded: $(cat "$W/status")"
sed -n '/^Chat:/,$p' "$W/status"
says() { grep -Eq -- "$1" "$W/status" || fail "the node's status does not say: $1"; }
says "^    sandbox: $SANDBOX, unix socket \(mode auto"
if [ "$SANDBOX" = sandbox-exec ]; then # macOS has no memory cap
  says "active: .*listens only on its unix socket"
else
  says "active: .*no network: own network namespace \(checked\)"
  says "active: .*memory cap [0-9]+ MB"
fi
! grep "only you may use it" "$W/status" || fail "the node keeps the model for its owner"
# without a pin the proxy only tells which devices the hub names to the other account
devices() { KINHERD_KEY=$BUYER "$W/kinherd" proxy -hub "http://127.0.0.1:$FRONT_PORT" >"$W/devices" 2>&1 || true; }
no_device() { devices; grep -q "The hub names no device" "$W/devices" || fail "$1: $(cat "$W/devices")"; }
no_device "offered before its owner said so"

echo "== offered for credits"
call "$SELLER" -X PUT -d '{"node":"computer","model":"tiny-chat","visibility":"market"}' "$BASE/v1/listings"
echo
devices
PIN=$(sed -n 's/^ *-pin "\(.*\)"$/\1/p' "$W/devices")
[ -n "$PIN" ] || fail "the hub names no device to the other account: $(cat "$W/devices")"
echo "the other account gets $PIN"

echo "== a sealed chat"
KINHERD_KEY=$BUYER "$W/kinherd" proxy -hub "http://127.0.0.1:$FRONT_PORT" -port "$PROXY_PORT" -pin "$PIN" >"$W/proxy.log" 2>&1 &
PROXY=$!
listening() { curl -sS "http://127.0.0.1:$PROXY_PORT" >/dev/null 2>&1; }
wait_for 10 listening || fail "the proxy did not start"
# asks for more than another account gets, and the model may not end its text by itself
ask() {
  curl -sS --max-time 120 -H 'Content-Type: application/json' "http://127.0.0.1:$PROXY_PORT/openai/v1/chat/completions" \
    -d '{"model":"tiny-chat","max_tokens":900,"logit_bias":{"2":-100},"messages":[{"role":"user","content":"Once upon a time"}]}'
}
balance() { call "$1" "$BASE/v1/credits" | value '"%s available, %s held, %s pending" % (d["available"], d["held"], d["pending"])'; }
paid() { call "$BUYER" "$BASE/v1/credits/history" | value '[e["amount"] for e in d["entries"] if e["kind"] == "spend"]'; }
balances() { # WHEN: as one answer for 4 credits leaves them, 15 percent of it the fee
  echo "the buyer has $(balance "$BUYER"); the seller has $(balance "$SELLER")"
  [ "$(balance "$BUYER")" = "46 available, 0 held, 0 pending" ] || fail "$1: the buyer's credits"
  [ "$(balance "$SELLER")" = "3.4 available, 0 held, 0 pending" ] || fail "$1: the seller's credits"
  [ "$(paid)" = "[-4]" ] || fail "$1: the buyer's payments are $(paid)"
}
ask >"$W/answer"
value '"%s tokens, finish_reason %s: %r" % (d["usage"]["completion_tokens"], d["choices"][0]["finish_reason"], d["choices"][0]["message"]["content"][:200])' \
  <"$W/answer" || fail "no answer: $(cat "$W/answer")"
[ "$(value 'd["usage"]["completion_tokens"] == 400 and d["choices"][0]["finish_reason"] == "length" and d["choices"][0]["message"]["content"].strip() != ""' <"$W/answer")" = True ] ||
  fail "the answer does not end at 400 tokens: $(cat "$W/answer")"
balances "after the answer"

echo "== stop offering everything"
[ "$(call "$SELLER" -X POST "$BASE/v1/credits/stop" | value 'len(d["stopped"])')" = 1 ] || fail "the stop did not end the one offer"
no_device "still offered after the stop"
ask >"$W/answer"
grep -q '"code":"model_not_found"' "$W/answer" || fail "the next request after the stop: $(cat "$W/answer")"
cat "$W/answer"
echo
balances "after the stop"
echo "LLAMA OK"
