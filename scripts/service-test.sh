#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# What a stop does to a chat answer under way and to llama-server: the node as a systemd user service (stop, restart,
# crash) and run by hand (Ctrl-C, closed terminal, crash). The real hub and the real node; a stand-in for llama-server
# takes 8 seconds per answer. Every case runs; the ones that failed are named at the end.
#
#   scripts/service-test.sh systemd|bwrap    the sandbox llama-server has to get on this machine
#
# Needs a systemd user manager, Go, curl, openssl and python3. It installs the node for the user who runs it and
# removes it again, so it refuses to start where that user has a node.
set -euo pipefail
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
SANDBOX=${1:?usage: service-test.sh systemd|bwrap}
UNIT=kinherd-node.service
CONFIG=${XDG_CONFIG_HOME:-$HOME/.config}
die() { echo "service-test: $*" >&2; exit 1; }
wait_for() { # SECONDS COMMAND...: until the command succeeds
  local end=$((SECONDS + $1)); shift
  until "$@"; do [ $SECONDS -lt $end ] || return 1; sleep 0.1; done
}
for f in "$CONFIG/aigw-node" "$CONFIG/systemd/user/$UNIT"; do
  [ ! -e "$f" ] || die "this user has a node already ($f)"
done
manager() { systemctl --user show-environment >/dev/null 2>&1; }
wait_for 20 manager || die "no systemd user manager answers: $(systemctl --user show-environment 2>&1)"

W=$(mktemp -d "$HOME/.service-test.XXXXXX") # not in /tmp, which the sandboxes hide
NODE=$W/kinherd-node
HUB="" HAND="" ASKED=()
llm_units() { systemctl --user list-units --all --plain --no-legend 'kinherd-llm-*'; }
# the node and llama-server as they have to be between two cases: gone, however the last one ended
tidy() {
  [ ${#ASKED[@]} = 0 ] || { kill "${ASKED[@]}"; wait "${ASKED[@]}"; }
  [ -z "$HAND" ] || { kill -KILL "$HAND"; wait "$HAND"; }
  ASKED=() HAND=""
  timeout 60 systemctl --user stop "$UNIT" 'kinherd-llm-*'
  systemctl --user reset-failed
} 2>/dev/null
cleanup() {
  set +e
  tidy
  [ ! -x "$NODE" ] || timeout 60 "$NODE" uninstall --yes >/dev/null 2>&1
  [ -z "$HUB" ] || kill "$HUB" 2>/dev/null
  wait
  rm -rf "$W"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

echo "== build ($(systemctl --version | head -1))"
(cd "$repo/server" && CGO_ENABLED=0 go build -o "$W/hub" ./cmd/server)
(cd "$repo/node-linux" && CGO_ENABLED=0 go build -o "$NODE" ./cmd/kinherd-node)
# like llama-server it listens on a unix socket (the node looks for that text) and a signal cuts its answers
cat >"$W/llama-server.go" <<'G'
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"
)

func main() {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() { <-stop; os.Exit(0) }()
	host := slices.Index(os.Args, "--host") + 1
	l, err := net.Listen("unix", os.Args[host])
	if err != nil {
		fmt.Fprintln(os.Stderr, "--host takes the path of a UNIX socket:", err)
		os.Exit(1)
	}
	http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"status":"ok"}`) })
	http.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta, finish string) {
			fmt.Fprintf(w, `data: {"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", delta, finish)
			w.(http.Flusher).Flush()
		}
		for i := range 16 {
			send(fmt.Sprintf(`{"content":"%d"}`, i+1), "null")
			time.Sleep(500 * time.Millisecond)
		}
		send("{}", `"stop"`)
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	http.Serve(l, nil)
}
G
(cd "$W" && CGO_ENABLED=0 go build -o llama-server llama-server.go)
ANSWER="$(echo {1..16}) [DONE]"

echo "== pair"
read -r PORT METRICS < <(python3 -I -c 'import socket
s = [socket.socket() for _ in range(2)]
for x in s: x.bind(("127.0.0.1", 0))
print(*(x.getsockname()[1] for x in s))')
BASE=http://127.0.0.1:$PORT
ADMIN=$(openssl rand -hex 32)
AIGW_LISTEN=127.0.0.1:$PORT AIGW_PUBLIC_BASE=$BASE AIGW_METRICS_ADDR=127.0.0.1:$METRICS AIGW_LAN_LISTEN=off \
  AIGW_DATA_DIR=$W/data AIGW_ADMIN_KEY=$ADMIN AIGW_KEY_PEPPER=$(openssl rand -hex 32) "$W/hub" >"$W/hub.log" 2>&1 &
HUB=$!
ready() { curl -fsS "$BASE/readyz" >/dev/null 2>&1; }
wait_for 20 ready || die "the hub did not start: $(tail "$W/hub.log")"
# two models: one in the sandbox of this machine, one without (both in a unit of their own, with a memory cap)
model() { touch "$W/$1.gguf"; printf '{"id":"%s","model":"%s","binary":"%s","gpuLayers":0,"sandbox":"%s"}' "$1" "$W/$1.gguf" "$W/llama-server" "$2"; }
(umask 077 && mkdir -p "$CONFIG/aigw-node" && printf '{"policy":{"requireAC":false,"requireIdle":false},"benchBudgetSec":0,"autoUpdate":false,"llm":[%s,%s]}\n' \
  "$(model boxed auto)" "$(model plain off)" >"$CONFIG/aigw-node/config.json")
"$NODE" pair --hub "$BASE" --name service-test --trust-offered-keys >"$W/pair.log" 2>&1 &
PAIR=$!
code() { sed -n 's/^ *code  *\([A-Z2-7]\{4\}-[A-Z2-7]\{4\}\).*/\1/p' "$W/pair.log" | grep .; }
wait_for 20 code >/dev/null || die "the node shows no pairing code: $(cat "$W/pair.log")"
admin() { curl -fsS -H "Authorization: Bearer $ADMIN" "$@"; }
id=$(admin "$BASE/v1/admin/device-auth?userCode=$(code)" | python3 -I -c 'import json, sys; print(json.load(sys.stdin)["request"]["id"])')
admin -X POST "$BASE/v1/admin/device-auth/$id/approve" >/dev/null
wait "$PAIR" || die "pairing: $(cat "$W/pair.log")"
KEY=$(admin -d '{"name":"service-client","scopes":["boxed","plain"]}' "$BASE/v1/admin/keys" | python3 -I -c 'import json, sys; print(json.load(sys.stdin)["secret"])')

# serves: the hub offers both models, and each llama-server runs in the sandbox it has to and in a unit of its own with
# a memory cap. Says why not in $W/why.
serves() {
  "$NODE" status --json | python3 -I -c '
import json, sys
sandbox = sys.argv[1]
want = {"boxed": (sandbox, "service" if sandbox == "systemd" else "scope"), "plain": ("none", "scope")}
s = json.load(sys.stdin)
if not s["running"]: sys.exit("the node does not run")
for m in s["status"]["llm"]:
    if m["state"] != "loaded": sys.exit("%s is %s: %s %s" % (m["id"], m["state"], m.get("error", ""), m.get("lastOutput", "")))
    kind, unit = want[m["id"]]
    group = open("/proc/%d/cgroup" % m["enginePID"]).read().strip().split("::")[-1]
    if m["sandbox"]["kind"] != kind or not group.endswith("/kinherd-llm-%s.%s" % (m["id"], unit)):
        sys.exit("%s has to run with sandbox %s in a %s of its own, but: %s in %s" % (m["id"], kind, unit, m["sandbox"], group))
    if open("/sys/fs/cgroup%s/memory.max" % group).read().strip() == "max": sys.exit(m["id"] + " has no memory cap")
' "$SANDBOX" >"$W/why" 2>&1 || return 1
  curl -sS -H "Authorization: Bearer $KEY" "$BASE/v1/models" >"$W/why"
  grep -q '"boxed"' "$W/why" && grep -q '"plain"' "$W/why"
}
# the llama-servers, one process each: the programs that start them have another name in front
engines() { pgrep -f "^$W/llama-server --model $W/${1:-}" || true; }

# ---- the cases ----

FAILED=() CASE="" OK=1
bad() { echo "FAIL: $CASE: $*"; OK=0; }
ask() { # has both models answer, and returns in the middle of it
  local m
  for m in boxed plain; do
    curl -sSN --max-time 60 -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -o "$W/$m.answer" \
      -d '{"model":"'$m'","stream":true,"messages":[{"role":"user","content":"count"}]}' "$BASE/openai/v1/chat/completions" &
    ASKED+=($!)
  done
  wait_for 10 answering || { bad "no answers under way: $(head -c 300 "$W"/*.answer)"; return 1; }
}
answering() { grep -qs '"content":"3"' "$W/boxed.answer" && grep -qs '"content":"3"' "$W/plain.answer"; }
whole() { # both answers came to their end
  local m got
  wait "${ASKED[@]}"
  ASKED=()
  for m in boxed plain; do
    got=$(python3 -I -c 'import json, sys
out = []
for line in sys.stdin:
    if line.startswith("data: "):
        data = line[6:].strip()
        c = {} if data == "[DONE]" else json.loads(data)
        out += [x["delta"].get("content") for x in c["choices"]] if "choices" in c else [data]
print(*filter(None, out))' <"$W/$m.answer")
    [ "$got" = "$ANSWER" ] || bad "the answer of $m was cut: ${got:-nothing}"
  done
}
none_left() { [ -z "$(engines)$(llm_units)" ]; }
gone() { # SECONDS: every llama-server has ended by then, and its unit too
  wait_for "$1" none_left || bad "left $1 s after the node: $(llm_units; engines | while read -r p; do tr '\0' ' ' <"/proc/$p/cmdline"; cat "/proc/$p/cgroup"; done)"
}
node_pid() { systemctl --user show -p MainPID --value "$UNIT"; }

stopped() {
  ask || return
  timeout 60 systemctl --user stop "$UNIT" || bad "systemctl stop failed"
  [ -z "$(engines)" ] || bad "the node ended before its llama-server"
  gone 2
  whole
}
restarted() {
  ask || return
  local old; old=$(engines)
  timeout 60 systemctl --user restart "$UNIT" || bad "systemctl restart failed"
  whole
  one_each "$old"
}
one_each() { # OLD: the service is back with one new llama-server per model
  wait_for 60 serves || { bad "the service is not back: $(cat "$W/why")"; return; }
  [ "$(engines boxed | wc -l) $(engines plain | wc -l)" = "1 1" ] || bad "more than one llama-server per model: $(engines)"
  ! engines | grep -qxF "$1" || bad "a llama-server of the node before still runs"
}
crashed() { # the service starts the node again after 15 s
  ask || return
  local old; old=$(engines)
  kill -KILL "$(node_pid)"
  gone 14
  one_each "$old"
}
crashed_then_stopped() {
  ask || return
  kill -KILL "$(node_pid)"
  sleep 1
  timeout 60 systemctl --user stop "$UNIT" || bad "systemctl stop failed"
  gone 14
}
ended() { ! kill -0 "$HAND" 2>/dev/null; }
interrupted() {
  ask || return
  kill -INT -- "-$HAND"
  wait_for 40 ended || bad "the node still runs 40 s after Ctrl-C"
  [ -z "$(engines)" ] || bad "the node ended before its llama-server"
  gone 2
  whole
}
interrupted_twice() { # does not wait for the answers
  ask || return
  kill -INT -- "-$HAND"
  sleep 1
  kill -INT -- "-$HAND"
  wait_for 5 ended || bad "the node still runs 5 s after the second Ctrl-C"
  gone 2
}
hung_up() {
  ask || return
  kill -HUP -- "-$HAND"
  wait_for 40 ended || bad "the node still runs 40 s after its terminal went"
  gone 14
}
killed() {
  ask || return
  kill -KILL "$HAND"
  gone 14
}

node_log() { # service|by_hand SINCE
  if [ "$1" = service ]; then journalctl --user -u "$UNIT" --since "@$2" -o cat --no-pager 2>&1; else cat "$W/node.log"; fi | tail -25
}
service() { systemctl --user start "$UNIT"; }
by_hand() { # in a process group of its own, like a command in a terminal
  set -m
  "$NODE" run --always >"$W/node.log" 2>&1 &
  HAND=$!
  set +m
}
run() { # HOW FUNCTION NAME: start the node, then the case
  CASE=$3 OK=1
  local since=$EPOCHSECONDS
  echo "== $CASE"
  rm -f "$W"/*.answer "$W/node.log"
  "$1"
  if wait_for 60 serves; then "$2"; else bad "the node does not serve: $(cat "$W/why")"; fi
  if [ $OK = 1 ]; then
    echo "ok ($((EPOCHSECONDS - since)) s)"
  else
    FAILED+=("$CASE")
    echo "-- the node's log"
    node_log "$1" "$since"
  fi
  tidy || true
}

"$NODE" install
wait_for 60 serves || { node_log service 0; die "the node does not serve as it has to here: $(cat "$W/why")"; }
set +e # from here on a failed step fails its case, not the run
run service stopped "systemctl stop: the answers arrive whole, then llama-server ends, then the node"
run service restarted "systemctl restart: the same, and the node comes back"
run service crashed "the node crashes: llama-server ends before the service is back"
run service crashed_then_stopped "the node crashes and the service is stopped for good: llama-server ends"
run by_hand interrupted "Ctrl-C: the answers arrive whole, then llama-server ends, then the node"
run by_hand interrupted_twice "Ctrl-C twice: the node does not wait for the answers, llama-server ends"
run by_hand hung_up "the terminal is closed: llama-server ends with the node"
run by_hand killed "a node run by hand crashes: llama-server ends"
[ ${#FAILED[@]} = 0 ] || { printf '\n%s cases failed:\n' ${#FAILED[@]}; printf '  %s\n' "${FAILED[@]}"; exit 1; }
echo "SERVICE OK"
