#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The real hub and the real node together: build both, pair, chat, stream, restart the hub, lose the node and get it
# back. A stub stands in for the model server. Only loopback and free ports; needs Go, curl, openssl and python3.
#
#   scripts/joint-test.sh
#
# The hub's own tests use a fake node and the node's own tests a fake hub: this one fails when the two no longer
# understand each other.
set -euo pipefail
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
W=$(mktemp -d)
NODE="" HUB="" STUB=""
cleanup() {
  kill ${NODE:+"$NODE"} ${HUB:+"$HUB"} ${STUB:+"$STUB"} 2>/dev/null || true
  wait 2>/dev/null || true
  rm -rf "$W"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
fail() {
  echo "FAIL: $*" >&2
  for l in pair node hub; do
    echo "== last lines of $l.log" >&2
    { grep -v '"path":"/\(v1/models\|readyz\)"' "$W/$l.log" | tail -25; } >&2 2>/dev/null || true
  done
  exit 1
}
wait_for() { # SECONDS COMMAND...: until the command succeeds
  local end=$((SECONDS + $1)); shift
  until "$@"; do [ $SECONDS -lt $end ] || return 1; sleep 0.1; done
}

echo "== build"
(cd "$repo/server" && CGO_ENABLED=0 go build -o "$W/hub" ./cmd/server)
(cd "$repo/node-linux" && CGO_ENABLED=0 go build -o "$W/node" ./cmd/kinherd-node)

# a chat model that repeats the last message, whole or as a stream of two pieces
cat >"$W/stub.py" <<'P'
import json, sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

USAGE = {"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5}

class Stub(BaseHTTPRequestHandler):
    def log_message(self, *args): pass

    def send(self, body, kind="application/json"):
        self.send_response(200)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self): self.send(b'{"status":"ok"}')

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        text = "echo " + req["messages"][-1]["content"]
        if not req.get("stream"):
            return self.send(json.dumps({"id": "c", "object": "chat.completion", "usage": USAGE, "choices": [
                {"index": 0, "message": {"role": "assistant", "content": text}, "finish_reason": "stop"}]}).encode())
        def chunk(delta, finish=None, **more):
            return "data: " + json.dumps({"id": "c", "object": "chat.completion.chunk", "choices": [
                {"index": 0, "delta": delta, "finish_reason": finish}], **more}) + "\n\n"
        body = chunk({"content": text[:4]}) + chunk({"content": text[4:]}) + chunk({}, "stop", usage=USAGE)
        self.send((body + "data: [DONE]\n\n").encode(), "text/event-stream")

server = ThreadingHTTPServer(("127.0.0.1", 0), Stub)
print(server.server_port, flush=True)
server.serve_forever()
P
python3 -I "$W/stub.py" >"$W/stub.port" &
STUB=$!
wait_for 10 test -s "$W/stub.port" || fail "the stub did not start"
# the hub keeps its port over the restart, so it needs fixed ones
read -r PORT METRICS < <(python3 -I -c 'import socket
s = [socket.socket() for _ in range(2)]
for x in s: x.bind(("127.0.0.1", 0))
print(*(x.getsockname()[1] for x in s))')
BASE=http://127.0.0.1:$PORT
ADMIN=$(openssl rand -hex 32) PEPPER=$(openssl rand -hex 32)

ready() { curl -fsS "$BASE/readyz" >/dev/null 2>&1; }
start_hub() {
  AIGW_LISTEN=127.0.0.1:$PORT AIGW_PUBLIC_BASE=$BASE AIGW_METRICS_ADDR=127.0.0.1:$METRICS AIGW_LAN_LISTEN=off \
    AIGW_DATA_DIR=$W/data AIGW_ADMIN_KEY=$ADMIN AIGW_KEY_PEPPER=$PEPPER "$W/hub" >>"$W/hub.log" 2>&1 &
  HUB=$!
  wait_for 20 ready || fail "the hub did not start"
}
start_node() { "$W/node" run --always >>"$W/node.log" 2>&1 & NODE=$!; }
admin() { curl -fsS -H "Authorization: Bearer $ADMIN" "$@"; }
client() { curl -sS --max-time 30 -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' "$@"; }
listed() { client "$BASE/v1/models" | grep -q '"joint-chat"'; }
chat() { client -d '{"model":"joint-chat","messages":[{"role":"user","content":"hello"}]'"${1:-}"'}' "$BASE/openai/v1/chat/completions"; }
# the pieces of text in a stream and its end, one after the other with | between them
pieces() {
  python3 -I -c 'import json, sys
data = [l[6:].strip() for l in sys.stdin if l.startswith("data: ")]
print(*(t for d in data for t in ([d] if d == "[DONE]" else [c["delta"].get("content") for c in json.loads(d)["choices"]]) if t), sep="|")'
}
answers() { [[ $(chat) == *'"content":"echo hello"'* ]]; }

echo "== pair"
start_hub
export AIGW_NODE_HOME=$W/home
(umask 077 && mkdir -p "$W/home/config" && printf '{"llm":[{"id":"joint-chat","url":"http://127.0.0.1:%s"}],"benchBudgetSec":0,"autoUpdate":false}\n' \
  "$(cat "$W/stub.port")" >"$W/home/config/config.json")
"$W/node" pair --hub "$BASE" --name joint --trust-offered-keys >"$W/pair.log" 2>&1 &
NODE=$!
code() { sed -n 's/^ *code  *\([A-Z2-7]\{4\}-[A-Z2-7]\{4\}\).*/\1/p' "$W/pair.log" | grep .; }
wait_for 20 code >/dev/null || fail "the node shows no pairing code"
id=$(admin "$BASE/v1/admin/device-auth?userCode=$(code)" | python3 -I -c 'import json, sys; print(json.load(sys.stdin)["request"]["id"])') || fail "the hub does not know the pairing code"
admin -X POST "$BASE/v1/admin/device-auth/$id/approve" >/dev/null || fail "the hub did not approve the device"
wait "$NODE" || fail "pairing"
KEY=$(admin -d '{"name":"joint-client","scopes":["joint-chat"]}' "$BASE/v1/admin/keys" | sed -n 's/.*"secret":"\([^"]*\)".*/\1/p') && [ -n "$KEY" ] || fail "no client key"

echo "== chat"
start_node
wait_for 30 listed || fail "the hub does not list the node's model"
answers || fail "chat: $(chat)"

echo "== streamed chat"
chat ',"stream":true' >"$W/stream"
[ "$(pieces <"$W/stream")" = "echo| hello|[DONE]" ] || fail "stream: $(cat "$W/stream")"

echo "== hub restart"
kill -TERM "$HUB"
wait "$HUB" || fail "the hub ended with an error after SIGTERM"
start_hub
wait_for 30 listed || fail "the node did not come back after the hub's restart"
answers || fail "chat after the hub's restart: $(chat)"

echo "== node killed, then back"
kill -KILL "$NODE"
wait "$NODE" 2>/dev/null || true
gone() { [[ $(chat) == *'"model_not_found"'* ]]; }
wait_for 20 gone || fail "no clear answer while the node is away: $(chat)"
start_node
wait_for 30 listed || fail "the node did not come back"
answers || fail "chat after the node's restart: $(chat)"
echo "JOINT OK"
