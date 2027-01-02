---
title: "Node protocol"
description: "The WebSocket protocol between model nodes and the hub: frames, close codes, reconnect and the hub side."
---

<!-- Imported from docs/NODE_PROTOCOL.md by pnpm sync:docs. Edit the source. -->

A **node** (a computer, a phone, a TV) connects **outbound** to the **hub** over one persistent WebSocket and receives
jobs on it. Nodes may be behind NAT or on mobile data, and this link needs no inbound port. A phone that runs as a
[stand-alone LAN server](https://github.com/kinherd/kinherd/blob/main/app/README.md#self-registration) uses an older way instead: its nodes register over HTTPS
and it calls them back.

Implemented by the Android node in `app/src/main/java/dev/kinherd/app/node/`, the Linux node in
`node-linux/internal/hub` ([node-linux/README.md](https://github.com/kinherd/kinherd/blob/main/node-linux/README.md)), and by the hub in
`server/internal/protocol` and `server/internal/nodes`.

## Connection

```
GET wss://<hub-host>/v1/nodes/connect
Authorization: Bearer <node token>
```

- **TLS:** the system trust store with host-name verification (a public certificate, e.g. through Cloudflare). For a
  self-hosted hub with a self-signed certificate the node may pin the leaf instead (`"certSha256"`, SHA-256 of the
  DER); then only that certificate is accepted and the host name is not checked.
- **Auth:** the node token identifies the node; the hub names the node after it (the `name` in `hello` is a label).
  When the public URL refuses the upgrade with HTTP 401/403, the node retries at the slowest backoff; a refusal by a LAN
  address says nothing about the token ([LAN-first](#lan-first)).
- **Keep-alive:** both sides send WebSocket pings (the node every 20 s), so dead connections (NAT timeouts, a lost
  Wi-Fi) are noticed within about 20–40 s.
- **Frames:** JSON text frames, each an object with a `"type"`. Binary frames are not used. Unknown types and unknown
  fields are ignored by both sides; fields may be added (optional) but never renamed or removed.

## Messages

### node → hub `hello` (first frame)

```json
{"type": "hello", "name": "pixel-7-pro", "appVersion": "0.3-litert2",
 "models": [{"id": "clip-l14-336", "version": "1", "task": "image-embedding", "backend": "litert-gpu", "state": "loaded"}],
 "device": {"manufacturer": "Google", "model": "Pixel 7 Pro", "soc": "Google Tensor G2", "os": "Android 16 (API 36)",
            "ramMB": 11683, "accelerators": ["gpu", "npu", "cpu"]}}
```

- `models[]`: `id`, `version`, `task`, `backend` (null until the model has loaded), `state`
  (`unloaded` | `loading` | `loaded` | `error`). Optional extras: `name`, `memoryMB`, `input`, `output`, `local` (`true`: for
  the owner only now; a chat model from a local file that no signed package backs, and on a Linux or Mac node also one from a
  signed package until it is loaded and while its llama-server may not serve others, [LLM.md](/docs/reference/chat-models/#sandbox)), `manifestSha256` (the SHA-256 of
  the signed `manifest.json` the model was loaded from; the hub offers a chat model to other owners only when it
  equals the manifest of that id and version in its package store; it is the node's claim, not an attestation,
  [LLM.md](/docs/reference/chat-models/#3-what-the-node-does)). The Linux and Mac node and the Android app send it for every
  model from a signed package, except one that is `local` now. On a hub with credits, accounts that do not know the device get a model of any kind only
  when it equals that manifest; from an Android device a picture model without it stays on offer until the operator sets
  `market.requirePackageDigest` ([CREDITS.md](https://github.com/kinherd/kinherd/blob/main/docs/CREDITS.md#only-the-hubs-packages)). For everybody else a picture model is
  offered, priced and routed the same with it, without it, and when the hub does not have that package. An entry of a
  revocation list that names one manifest is compared with it, too ([REVOCATION.md](/docs/reference/revocation/)).
- `device`: `soc` is `Build.SOC_MANUFACTURER + SOC_MODEL` (API 31+), else `ro.board.platform`, else
  `Build.HARDWARE`. `accelerators` are those of the build flavor's runtime (`litert2`: gpu, npu, cpu;
  `nnapi`: npu, cpu). Optional extras, used to match recipes ([RECIPES.md](/docs/reference/recipes/)): `abi` (the primary ABI,
  `Build.SUPPORTED_ABIS[0]`, or the whole list as an array), `osVersion` (`Build.VERSION.RELEASE`, e.g. `"14"`),
  `sdkInt` (`Build.VERSION.SDK_INT`), `cpus`, `diskReadMBps` (the read speed of the node's model volume in MB/s;
  the Linux and macOS node send it when they have chat models).
  The Linux node sends `manufacturer`/`model` from DMI or the device tree (`Generic` / `Linux <arch>` when there is
  none), `soc` = the device-tree SoC and/or the CPU model, `os` = `"Linux <kernel> (<distro>)"`, `osVersion` = the
  kernel version, `abi` = `["aarch64","arm64"]` or `["x86_64","amd64"]`, `accelerators: ["cpu"]`
  ([DEVICE_PROBE.md](https://github.com/kinherd/kinherd/blob/main/docs/DEVICE_PROBE.md), *Hello device facts*).
- `probe` (optional): the node's full device probe, [DEVICE_PROBE.md](https://github.com/kinherd/kinherd/blob/main/docs/DEVICE_PROBE.md) (`probeVersion`, OS, CPU
  and ISA extensions, memory, GPUs/NPUs, usable compute APIs, power, thermal, micro-benchmarks). Sent by the Linux
  node in `hello` only (not in heartbeats); a few KB. It carries no host name, user, serial numbers or addresses.
  The hub validates and sanitises it (≤ 64 KB, `probeVersion` 1, unknown fields dropped), keeps the latest per
  node for its estimator and the anonymous registry aggregate ([DEVICE_PROBE.md](https://github.com/kinherd/kinherd/blob/main/docs/DEVICE_PROBE.md), *Hub*); a bad
  probe is logged and ignored, never a reason to refuse the hello. Older hubs ignore the field. `device` stays the
  matching fingerprint, the probe is extra detail.
- `direct` (optional): the node's LAN HTTPS endpoints for direct connections,
  `{"endpoints":["https://192.0.2.2:9443"],"certSha256":"<64 hex of the DER cert>","subnets":["192.0.2.0/24"]}`
  ([DIRECT.md](https://github.com/kinherd/kinherd/blob/main/docs/DIRECT.md)).
- `protections` (optional): the owner protections this node enforces and whether it serves now, see *Owner
  protections* below. Older hubs ignore it; a hub with the credits module on offers a node's models to other owners
  only when its hello carried this object.
- `features` (optional): protocol extensions the node supports, e.g. `["chat-stream","cancel"]` (see *Chat models
  and streaming* below). A hub uses a feature only with nodes that list it; older hubs ignore the field and older
  nodes simply do not send it. `seal-alias`: the node opens a sealed run bound to the welcome's `sealAlias`
  when the run's `bind` is `"alias"`, and to its `node` otherwise, never trying the other name, and reports the
  bound name as `servedBy` inside sealed answers ([E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md) §3, *Seller alias*). `per-buyer-keys` (with
  `seal-alias`): the node answers `jobKeyFor` with a job key and device key derived for that buyer pseudonym, and
  opens a sealed run that carries `buyer` with that buyer's keys only, bound to the run's `alias` only
  ([E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md) §3, *Per-buyer keys*). `sealed-chat`: the node answers sealed runs of its chat models. The Linux
  and macOS node lists it in versions after 0.3.8. When its `device.os` starts with `Linux ` or `macOS` and the feature
  is missing, the hub does not name the node to clients that want to seal a chat; any other node counts as able to,
  because the Android app answers sealed chats and does not list the feature. `sealed-others`: the node runs a chat of
  another owner only when it came sealed, and answers 403 to an unsealed one. The hub then sends it no unsealed chat of
  another owner and takes the next device. The Android app lists it in versions after 0.3.8; an older app names no package for
  its chat models, so they stay with their owner. The Linux and macOS node runs unsealed chats too.
- `jobKey` (optional): the node's current job key for end-to-end sealing, signed by its device key
  (`{"v":1,"kid","pub","iat","exp","device":{"alg","pub"},"sig"}`, [E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md) §2). The hub verifies it and
  ignores an invalid one; only nodes with a valid job key get sealed runs. Older hubs ignore it. The welcome then
  carries `sealingNonce`; the node answers `{"type":"jobKeyProof","kid","sig"}` (its device key's signature over
  the welcome's hub name, the nonce and the kid, E2E.md §2) and the hub replies
  `{"type":"jobKeyStatus","kid","status":"active"|"refused","reason"}`; only an active job key is routed to.

### hub → node `welcome`

```json
{"type": "welcome", "hub": "home-hub", "heartbeatSec": 30, "node": "phone", "maxInFlight": 4}
```

`heartbeatSec` is clamped by the node to 5–300 (default 30). Optional: `node` (the name the hub registered the node
under, shown on the node's status screen) and `maxInFlight` (the node then runs at most that many jobs at once).
Optional `pending: true`: the node was paired but an admin has not approved it ([PAIRING.md](https://github.com/kinherd/kinherd/blob/main/docs/PAIRING.md)); it gets
no runs and no recipes until the hub sends `{"type": "approval", "status": "approved"}`.
Optional `tickets` (`{"keyId","publicKey":"<base64>"}`, the key that signs direct-connection tickets now) and
`ticketKeys` (every ticket key to accept, active first); absent when direct connections are off ([DIRECT.md](https://github.com/kinherd/kinherd/blob/main/docs/DIRECT.md)).
Optional `lan` (`[{"url":"wss://<lan-ip>:8443/v1/nodes/connect","certSha256":"<64 hex>"}]`, at most 4): the
hub's LAN endpoints, see *LAN-first* below. Absent = the hub advertises none (a node then forgets any it saved).
Optional `sealAlias` (only to a node that listed `seal-alias`): the opaque name other accounts know this node by
([E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md) §3, *Seller alias*); the node never shows it as its own name.
Optional `routesOnServing: true`: this hub routes jobs and lists market offers only to nodes whose `protections`
say `serving: true` (*Owner protections* below), so a paused node may keep reporting its models. Older hubs do not
send it and route to any node that lists a model.
Optional `revocations: true`: this hub publishes signed revocation lists, so the node refuses jobs for other owners
while its list is missing or stale ([REVOCATION.md](/docs/reference/revocation/)). Once sent, it is sent on every welcome.
A node that gets no welcome within 20 s closes and reconnects. The welcome is the first frame the
hub sends on a connection; a node may end a connection that starts with anything else.

### hub → node `jobKeyFor` and node → hub `buyerJobKey` (feature `per-buyer-keys`)

```json
{"type": "jobKeyFor", "buyer": "k3v7…26 characters…", "nonce": "<16 random bytes, base64>"}
{"type": "buyerJobKey", "buyer": "k3v7…", "nonce": "<the same>", "jobKey": {"v": 2, "kid", "pub", "iat", "exp", "device": {"alg": "ed25519", "pub"}, "sig"}, "sig": "<base64>"}
{"type": "buyerJobKey", "buyer": "k3v7…", "nonce": "<the same>", "error": "why there is none"}
```

Sent only to nodes that listed `per-buyer-keys` and `seal-alias`, by a hub with `market.perBuyerKeys` on, the first
time a buyer account needs the node's bundle (and again a day before it expires). `buyer` is the hub's pseudonym for
that buyer account and this node key (16–64 of `[a-z0-9]`; the node learns nothing else about the buyer). The
answer's `jobKey` is a **bundle `v` 2** (the v1 fields, `sig` over `"aigw-jobkey-v2\n" kid "\n" pub "\n" iat "\n"
exp`) signed by the device key the node derived for that pseudonym, and `sig` that key's signature over
`"aigw-buyer-pop-v1\n" hub "\n" nonce "\n" buyer "\n" kid` (*hub* = the welcome's hub name). The hub refuses a
bundle that is not v2, does not verify, or reuses the node's own or another buyer's kid or device key; an
unanswered request times out (`market.perBuyerTimeoutMs`) and the node is then left out of that buyer's key list.
Derivation, lifetimes and caching: [E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md) §3, *Per-buyer keys*.

### node → hub `heartbeat` (every `heartbeatSec`)

```json
{"type": "heartbeat", "models": [ … as in hello … ], "queue": 0}
```

A node that pauses (a computer on battery or while somebody uses it) sends a heartbeat at once, so the hub
stops routing to it without dropping the connection: with `protections.serving: false` (see below; the hub routes
only to nodes that report no protections or `serving: true`), or, from nodes without protections, with
`"models": []`. A run that still arrives while paused gets 503 `unavailable` with `retryAfter`.

`queue`: requests waiting in the node's model queues (all callers, including same-device apps).
Optional `direct` as in `hello`: missing = unchanged, `{}` or empty `endpoints` = withdrawn.
Optional `protections` as in `hello`: missing = unchanged (both nodes send it in every heartbeat).
Optional `jobKey` as in `hello`: missing = unchanged; a node sends it when it rotated its job key.

### hub → node `run`

```json
{"type": "run", "id": "<request id>", "model": "clip-l14-336", "contentType": "image/jpeg", "bodyB64": "<base64 image>"}
```

`id`: 1–128 characters (a number is accepted too). `bodyB64`: standard base64 (line breaks tolerated).
Optional `path` (hubs with the path indicator): how the request reached this node, `"hub-lan"` (the client reached
the hub over the LAN and this node's link is on the LAN, e.g. through the LAN listener) or `"hub-public"` (either
half used the public URL / Cloudflare). Purely informational, for a "Local ✓ / Not on your network" display; nodes ignore
unknown values ([SERVER.md](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#local-only-and-the-path-indicator)). A link through the LAN listener is what
makes relayed jobs eligible for *local only* keys.
Optional `stream: true`: only to nodes whose hello listed `chat-stream`, for a chat model; the node answers with
`chunk` frames and then the usual `result` (*Chat models and streaming*).

**Sealed runs** ([E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md)): `contentType` `application/aigw-sealed` means `bodyB64` is a sealed request
envelope addressed to the node's job key (the hub sends these only to the node whose advertised `kid` it names).
The node opens it with the binding (its own name, `model`, empty jti), checks freshness and replay, runs the inner
body as usual, and answers `body: {"sealed": "<base64 response envelope>"}`; on an error after opening it answers
the status with `{"error":{"code":"<code>","message":"sealed"},"sealed":"…"}` (the full error object sealed).
Envelope problems before opening are plain errors: 400 `sealed_invalid` / `sealed_stale`, 409 `sealed_replay` /
`job_key_unknown`. `usage` stays outside the ciphertext. A run of a chat model is answered in one piece, without `chunk`
frames; a node that cannot do that answers a plain 415 `unsupported_media_type` before it opens the envelope.
Optional `bind` (only to nodes whose hello listed `seal-alias`, only on sealed runs): the one name the request was
bound to, `"alias"` (the welcome's `sealAlias`: the buyer is another account) or `"name"` (the welcome's `node`).
The node opens the envelope with that name only and must not fall back to the other: a node that tried both would
let any buyer confirm a guessed real name, since a run that does not open is never charged. Absent means `"name"`.
Optional `buyer` and `alias` (only to nodes whose hello listed `per-buyer-keys`, only on sealed runs, with `bind`
`"alias"`): the request is sealed to that buyer pseudonym's per-buyer job key and bound to `alias`, that buyer's
alias for the node. The node opens it with that buyer's current or previous derived job key only and that name only
(not the welcome's `sealAlias`, not its own job key); anything else is 409 `job_key_unknown` or 400
`sealed_invalid`.
`otherOwner` (always sent, `true` or `false`, by hubs with revocation lists; older hubs omit it): `true` when the
request comes from another owner than the node's (groups, credits), or when the hub cannot tell whose it is. A node
whose revocation list is missing or stale answers 503 `unavailable`; once it holds a list, a run without the field
counts as another owner's ([REVOCATION.md](/docs/reference/revocation/)). The hello feature `revocations` says the node applies lists; once the hub publishes lists, only such nodes get
other owners' jobs.

### node → hub `result` (one per run)

```json
{"type": "result", "id": "<request id>", "status": 200, "body": { … native run JSON … }}
{"type": "result", "id": "<request id>", "status": 429, "body": {"error": {"code": "busy", "message": "…"}}, "retryAfter": 1}
```

`body` is exactly what `POST /v1/models/{id}/run` on the node would answer: on success
`{"model":{"id","version"},"output":{…},"ms","backend","servedBy","timings"}`, otherwise the error object with the same
status and code as the [HTTP API](/docs/api/native/). Optional `retryAfter` (seconds)
accompanies 429 and 503.

Optional `usage` reports the tokens the run consumed, for models that count them (text models; vision models
simply omit it):

```json
{"type": "result", "id": "<request id>", "status": 200, "body": { … }, "usage": {"input_tokens": 12, "output_tokens": 0}}
```

Both fields are non-negative integers (at most 100 000 000; other values are ignored). The hub counts them against
the key's and team's `tpmLimit` and returns them to the client (`usage` on the run answer, `usage.prompt_tokens` /
`total_tokens` on `/openai/v1/embeddings`, the full OpenAI `usage` on `/openai/v1/chat/completions`). Hubs that predate the field ignore it, and nodes that do not send it
keep working unchanged. HTTPS-registered nodes may put the same object at the top level of their answer body.

The job goes through the node's normal API path: model id check (404 `model_not_found`), body size limit
(413 `payload_too_large`, empty body 411), image decode (415), the model's scheduler queue (429 `busy` when full),
load failures (503 `unavailable`), `requestTimeoutSeconds` (504), metrics and the audit log (client = the hub's name
from `welcome`, ip `hub-link`, method `WS`). The node runs several jobs concurrently, up to
`models × (queueSize + 1)` (capped at 64, and at the welcome's `maxInFlight`); beyond that it answers 429 `busy` at
once. The Linux node refuses a photo that is too large to decode. From version 0.3.8 it answers 413, and the limit
is 400 MB of memory: about 100 megapixels at 8 bit, 50 at 16 bit, and for a progressive JPEG about 53 (4:2:0) or 26
(4:4:4). Before, it was 100 megapixels for every photo, answered with 500. A malformed run whose `id` is readable gets a
400 `bad_request` result; without an id it is dropped. Results for a connection that has since dropped are discarded
(the hub has already failed those requests).

### Chat models and streaming

A node advertises a chat (LLM) model with `"task": "chat"` in `models[]`, like any other model:

```json
{"id": "qwen2.5-1.5b-instruct", "version": "q4_k_m", "task": "chat", "backend": "llama.cpp-metal", "state": "loaded"}
```

The hub lists it on `GET /openai/v1/models` and routes `POST /openai/v1/chat/completions` for it to the node as a
`run` with `contentType: "application/json"` and, as the body, the client's OpenAI chat completion request
(`model`, `messages`, `temperature`, `tools`, … unchanged) **without** `stream` and `stream_options`, and with
`max_tokens` (or `max_completion_tokens`) capped at the hub's `openai.maxTokens` (set when the client sent none).
Tool calling is passed through: `tools` (at most 128, 256 KiB, checked by the hub), `tool_choice`,
`parallel_tool_calls`, assistant `tool_calls` and `tool` messages arrive as the client sent them; the answer's
`message.tool_calls` / streamed `delta.tool_calls` (with `index`) and `finish_reason: "tool_calls"` go back unchanged
([LLM.md](/docs/reference/chat-models/#tool-calls)).
A node must not offer a model id that is one of the hub's OpenAI aliases (`openai.models`); the hub ignores it.
Images are only inline `image_url` data URLs (`data:image/…;base64,…`); the hub refuses remote URLs, so a node never
has to fetch anything.

The `result` body is an OpenAI `chat.completion` object (`id`, `created`, `choices[]` with `message` and
`finish_reason`, `usage` with `prompt_tokens` / `completion_tokens`); the node should also put the counts in the
result's `usage` (`input_tokens` = prompt, `output_tokens` = completion). The hub counts them against the key's and
team's token limits and returns them in OpenAI's `usage`. Errors are the usual error results (`model_not_found`,
`busy`, `unavailable`, `timeout`, …).

**Streaming (feature `chat-stream`).** When the client asks for `"stream": true` and the node listed `chat-stream`,
the run carries `"stream": true` and the node sends any number of

```json
{"type": "chunk", "id": "<request id>", "data": {"id": "chatcmpl-…", "object": "chat.completion.chunk", "created": 1767225605,
 "model": "qwen2.5-1.5b-instruct", "choices": [{"index": 0, "delta": {"content": "Hel"}, "finish_reason": null}]}}
```

in order, then the `result` as above (its body may be the assembled completion or just `{"object":"chat.completion",
"usage":{…}}`; the hub uses only its status and usage). `data` is one OpenAI chunk object; chunks without `choices`
(e.g. a usage-only chunk) are dropped, and the hub sends its own usage chunk when the client asked for
`stream_options.include_usage`. A `result` with an error status before any chunk is a normal error answer; after
chunks it ends the client's stream with an error event. The hub buffers at most 8 MiB of chunks per run for a slow
client, then cancels the run.

A node without `chat-stream` gets `stream` never set and answers in one piece; the hub turns that answer into
server-sent events itself, so clients can always stream.

**Cancel (feature `cancel`).** When the client goes away (or the hub's request timeout passes) the hub sends
`{"type": "cancel", "id": "<request id>"}` to nodes that listed `cancel`; the node stops generating and should
still send its `result` (any status, e.g. 499) with the `usage` spent so far: the hub waits up to 2 s for it and
counts the larger of that report and its own estimate (also used when a node reports no usage at all, or a run is
lost midway). Request ids are unique among a node's running runs; the Android node refuses a `run` whose id is
still running there with 409 `duplicate_run` (the running one keeps its cancel).

**Disconnects.** A link that drops before the first chunk is a transport failure like any other (the hub retries
another node with the model). After a chunk was relayed the hub does not retry (the answer would start over): the
client's stream ends with an error event (`peer_unavailable`) and no `data: [DONE]`.

### node → hub `benchmark`

```json
{"type": "benchmark", "results": [
  {"model": "clip-l14-336", "version": "1", "backend": "litert-gpu", "status": "works", "p50ms": 1412.3, "p95ms": 1530.8, "notes": "", "samples": 64},
  {"model": "efficientnet-lite4", "version": "1", "backend": "xnnpack-cpu", "status": "tweaks", "p50ms": 95.1, "p95ms": 110.2, "notes": "fell back, skipped npu: …"},
  {"model": "yolo", "version": "2", "backend": null, "status": "fails", "p50ms": null, "p95ms": null, "notes": "no accelerator could load yolo (…)"}]}
```

- `p50ms` / `p95ms`: nearest-rank percentiles of the scheduler's last 64 runner times on that backend (render,
  pack, invoke, readout, postprocess: no queueing or load), 0.1 ms resolution.
- `status`: `works` = loaded on the manifest's first-choice accelerator; `tweaks` = it loaded only after falling back
  (`notes` lists the skipped accelerators and why); `fails` = the model failed to load (`notes` has the error).
- When: after a model has 5 runs on its backend (so after its first successful loads), and for a load failure;
  checked after the welcome and after every heartbeat. At most every 6 h per model, except straight after a model
  goes from `fails` to working. The last results are sent again after each welcome, because the earlier connection may
  have been dead already. Optional extra: `samples`.
- On demand: the hub may send `{"type": "benchmark"}` (hub → node, optional); the node answers with every model
  that has at least one run or a load failure, ignoring the 6 h limit.

### hub → node `recipes`

```json
{"type": "recipes", "recipes": [{"schema": 1, "id": "tcl-smart-tv-pro-mt9689", "version": 1, …, "signature": {"keyId": "…", "sig": "…"}}]}
```

The signed recipes that match the node's `device`, best match first (possibly empty), sent after the welcome and
again whenever the hub's recipes change. Each element is the recipe document exactly as signed (canonical JSON);
the node verifies it with its trusted publisher keys. Format and apply steps: [RECIPES.md](/docs/reference/recipes/).

### hub → node `trust`

```json
{"type": "trust", "updates": [{"type": "trustUpdate", "schema": 1, "serial": 1, "prev": 0, …, "signatures": [{"keyId": "…", "sig": "…"}]}, …]}
```

The hub's chain of signed publisher trust updates, oldest first, as stored (canonical JSON). The hub sends it right
after the welcome, **before** `recipes` (so recipes signed by a key the chain adds verify), and again to every
connected node when an admin uploads an update. A hub without updates sends no `trust` frame; nodes that do not
know the frame ignore it. Pending nodes get it too: it carries no work, only keys. When the hub cannot read its updates
it sends none at first and tries again on the same connection, after 30 seconds and then up to every 5 minutes; then
`revocations` and `recipes` follow once more, because a key in the updates may have signed them.

The node applies, in serial order, each update newer than the serial it has applied, under the rules in
[RECIPES.md](/docs/reference/recipes/) (*Rotating the publisher key with a trust update*): prev chained to the applied serial (any
prev for a node that never applied one), inside `notBefore`/`notAfter`, signed by enough keys the node trusted
before the update. It saves the new key set and serial together (atomically) before trusting them, logs every
applied or refused update, and sends nothing back. Updates it has already applied are skipped silently; a frame
with nothing new is a no-op. The same list is in the pairing answers (`trustUpdates`) and at `GET /v1/trust`
(node key).

### hub → node `revocations`

```json
{"type": "revocations", "list": {"type": "revocations", "schema": 1, "serial": 7, …, "signature": {"keyId": "…", "sig": "…"}}}
```

The hub's current signed revocation list (canonical JSON), or `"list": null`. Sent after the welcome (after `trust`,
before `recipes`) once the hub publishes lists, and to every connected node after an upload. The node takes it under
the rules in [REVOCATION.md](/docs/reference/revocation/) and sends nothing back. The same list is at `GET /v1/revocations` (node
key), which nodes also poll.

### node → hub `recipeStatus`

```json
{"type": "recipeStatus", "recipe": "tcl-smart-tv-pro-mt9689", "version": 1, "status": "applied", "notes": "p50 invoke 31 ms"}
```

`status`: `applied` (installed, configured, and the verify benchmark met its expectations), `failed`, `skipped`
(the node chose not to apply it), or `revoked` (the recipe, a package it names or its signer is no longer trusted,
[REVOCATION.md](/docs/reference/revocation/)). Send the usual `benchmark` frame as well. The Android app adds `request`, the id of the
[provision request](https://github.com/kinherd/kinherd/blob/main/docs/PROVISION.md) the recipe was installed for; the hub does not read it.

### hub → node `approval`

`{"type": "approval", "status": "approved"}`: a pending node was approved; runs and recipes follow.

### hub → node `tickets` (optional)

`{"type": "tickets", "tickets": {"keyId", "publicKey"}, "ticketKeys": [ … ]}`: the ticket keys changed (an admin
rotated them); replace the welcome's keys. A node that ignores it gets the new keys on its next welcome.

### node → hub `directUsage`

```json
{"type": "directUsage", "items": [{"jti": "…", "seq": 1, "sub": "7", "model": "clip-l14-336", "status": 200, "ms": 41, "bytes": 182344, "at": 1767225605,
  "receipt": "1.4VfiqOYEaknkKBZJkN5NcglGT5Of61SVvkbdtSyGXn_zRk0_cJdtCaDrNTDGwg2tDhQdnmV1tECxMuOyBlCzAw", "bodySha256": "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"}]}
```

Requests the node served directly for hub tickets, batched (at most 512 items per frame; `at` in unix seconds).
`seq` is the use number of the ticket (1 … `uses`; 1 for single-use tickets). `receipt` is the client's
`X-Use-Receipt` request header, copied verbatim (omit when the request had none), and `bodySha256` the lower-case
hex SHA-256 of the request body the node received; the node verifies the receipt against the ticket's `rpk`
before serving (401 `invalid_receipt` otherwise) and the hub charges a priced use only when it verifies.
Each `(jti, seq)` is recorded once, so a batch may be resent after a reconnect. An item may carry the same optional
`usage` object as a `result`; its tokens count against the key's token limits. `bytes` is the size of the request
body; the optional `bytesOut` the size of the response body the node sent. Both count in the owner's usage
(`directBytesIn`, `directBytesOut`). Details: [DIRECT.md](https://github.com/kinherd/kinherd/blob/main/docs/DIRECT.md) §5.

## Close codes (hub)

| Code | Meaning | Node reaction |
|---|---|---|
| 1001 | hub shutting down | reconnect with backoff |
| 4400 | first frame was not a valid hello | slowest backoff (60 s) |
| 4408 | no traffic for the hub's offline period | reconnect with backoff |
| 4409 | the same node connected again; this connection is superseded | slowest backoff |
| 4429 | node limit reached | slowest backoff |
| 4401 | the node token was revoked, or its key or account is switched off (also mid-handshake) | slowest backoff (the Android app tries once more and then slows down on the 401); a revoked token never works again, a new one is needed; a switched-off one works again once it is switched on |

## Reconnect

Exponential backoff with equal jitter: attempt *n* waits a uniform time between half and all of
`min(60 s, 1 s · 2ⁿ)`, never under 1 s (1 s, 1–2 s, 2–4 s, … 30–60 s), so nodes do not reconnect in lock-step after a
hub restart. The counter resets on `welcome`. The node pauses while the device has no network (no attempts at all)
and reconnects at once, with the counter reset, when the default network returns or changes (Wi-Fi ↔ mobile data);
a socket on the old network would only time out. After an app restart or reboot the node reconnects when the
service starts (it remembers Start/Stop).

## Owner protections

A node pauses serving whenever its owner's rules are not met, so lending the device never costs its owner battery,
responsiveness, heat or mobile data. Paused, it stays connected, sends a heartbeat with `"serving": false` at once,
withdraws its direct advertisement (`"direct": {}`), and answers any run (relayed or direct) with 503 `unavailable`,
`retryAfter` 60. The hub routes no job to a node whose last `protections` say `serving: false`, whatever models its
heartbeat lists: it lists them (the owner's pages show them as not serving now) but leaves the node out of
`GET /v1/models` and the market, and wakes waiting requests when a heartbeat says `"serving": true` again. Such a
hub says `"routesOnServing": true` in its welcome. The Android app and, after version 0.3.8, the Linux and Mac node keep
reporting their models while paused only to a hub that says so (the hello goes out before the welcome, so it carries
`"models": []` while paused and a heartbeat with the full list follows the welcome at once); to an older hub, which would
still route jobs to a node that lists a model, they send `"models": []` while paused and the full list on resume, as older
builds do.

Each model keeps its true `state` while paused: a chat model whose memory was given back is `unloaded`, with `backend`
null, and a model that stays in memory is `loaded`. On a Linux or Mac node a model whose last start failed, a revoked one
and one whose publisher is no longer trusted are not listed, and a node that stops lists none. After a pause such a node
reports `"serving": false` with the reason `starting: the chat model loads` until one of its models answers; a chat model
that loads beside a model that answers is left out until it is loaded.

```json
"protections": {"requireCharging": true, "requireIdle": true, "idleMinutes": 5, "screenOff": true,
                "maxThermal": "moderate", "allowMetered": false, "serving": false, "reason": "on battery; screen on"}
```

| Field | Android (Settings → *Owner protections*) | Linux (`config.json` `policy`) |
|---|---|---|
| `requireCharging` | only while plugged in (BatteryManager; no battery = always plugged) | `requireAC` |
| `requireIdle`, `idleMinutes` | only after the screen has been off this long (`screenOff: true`; PowerManager.isInteractive, ACTION_SCREEN_OFF) | `requireIdle`, `idleMinutes` (no input, no CPU load by others) |
| `maxThermal` | pauses at this PowerManager thermal status or worse (`light` … `severe`; omitted = never) | — |
| `maxTempC` | — | `maxTempC` |
| `allowMetered` | false: pauses while the default network is metered (mobile data, metered hotspot) | always `true` (not detected) |
| `serving`, `reason` | the current decision; `reason` only while paused | same |

Android defaults: **phone / tablet** charging only, screen off for 5 min, pause from thermal `moderate`, no
mobile data; **TV / no battery** (always plugged, and serving while people watch is the point) only thermal
`severe` and no metered data. Before the first check a node reports `serving: false` ("checking the device").
The dashboard shows the state on the *Owner protections* card; the hub shows it on *Nodes* and in `GET /v1/nodes`
(`protections`, `null` when the node reports none).

## LAN-first

So that home inference keeps working when the internet or Cloudflare is down, a node dials the hub's LAN endpoints
before the public URL it was paired with. It is **zero-config**: a normal install (`server/docker-compose.yml`, a
Swarm stack, or the binary on a host) needs no address, port or firewall setting.

- **The hub's LAN listener** is on by default: a second, TLS-only listener that serves only `/healthz`/`/livez`/
  `/readyz`, the pairing endpoints and node-key paths (no dashboard, no client API). Port **8443**, else the port
  it used last time or the next free one (8444–8453, then any), remembered in `<dataDir>/lan-tls/port`. Its
  certificate is self-signed and generated once in `<dataDir>/lan-tls/` (nodes pin it, no CA needed). In the
  default (auto) mode it binds **only the hub's private LAN addresses**, never the wildcard, so a hub that also has a
  public interface does not expose it; inside a bridge/overlay container it binds the container's wildcard (the
  host publishes the port). Whatever it binds, it closes connections from peers that are not private (RFC 1918,
  ULA), loopback or link-local, and it ignores `X-Forwarded-For`/`CF-Connecting-IP` (nothing proxies it).
  Pairing through it has a global cap (30 code redemptions, 30 device-flow starts, 1200 polls per 10 min) on top
  of the per-IP limit.
- **Address detection.** The hub advertises `wss://<addr>:<port>/v1/nodes/connect` for each private address of its
  interfaces: IPv4 RFC 1918 first, then IPv6 ULA (fc00::/7); loopback, link-local (169.254/16, fe80::/10: no stable
  or zone-free address), CGNAT/VPN (100.64/10) and public addresses are skipped, as are interfaces of container/VM/
  VPN plumbing (`docker*`, `br-*`, `veth*`, `virbr*`, `cni*`, `flannel*`, `cali*`, `vxlan*`, `tun*`/`tap*`, `wg*`,
  `tailscale*`, `zt*`, …; a Proxmox `vmbr0` or a NAS `br0` carrying the LAN address is kept). At most 4, re-detected
  every minute (DHCP changes reach nodes with their next welcome and mDNS at once; new addresses get a socket).
  - *Host, or a container with host networking* (`network_mode: host`, the shipped compose file): the hub sees the
    host's interfaces.
  - *Container with bridge/overlay networking* (`/.dockerenv` present and no host-only interface such as `docker0`
    visible): its own addresses are useless to the LAN, so it detects none and relies on `AIGW_HOST_ADDRS`
    (addresses or names, optional `:port` when the published port differs). A Swarm stack publishes 8443 in host
    mode; the deployment fills `AIGW_HOST_ADDRS` by running the image's `/server -lan-addrs` with host networking
    on the target host (same detection rules), and the stack also passes Swarm's `{{.Node.Hostname}}` as
    `AIGW_HOST_NAME`, resolved best effort. The Docker host gateway (172.17.0.1, host.docker.internal) is no LAN
    address, so it is not used.
  - Overrides, all optional: `AIGW_LAN_URLS` replaces the detected list, `AIGW_LAN_LISTEN=off` disables the
    listener, `AIGW_LAN_LISTEN=:9443` fixes the port (binds what it says, also the wildcard; no fallback).
- **mDNS / DNS-SD.** The hub announces itself as `_aigw._tcp` (instance = hub name; SRV = LAN port, A/AAAA = the
  detected addresses; TXT `v=1`, `name`, `fp` = the LAN certificate's SHA-256, `id` = its first 16 hex digits,
  `pub` = public URL, `port`, `api`/`apitls` = main listener, `ver`). No secrets. `AIGW_MDNS=off` disables it. It
  only reaches the hub's own network segment (multicast does not cross VLANs or leave a bridge-networked container).
- **Discovery at pairing.** Without a hub address, `kinherd-node pair` and the app's *Find the hub on this network*
  list the announced hubs, full fingerprint first (all 64 hex digits in groups of four, the value the dashboard's
  *Add device* page shows), then the addresses, then the name (plain text; names with control or bidi characters,
  or over 63 bytes, are dropped). The user compares the whole fingerprint and confirms, or passes
  `--fingerprint <full SHA-256>`; a pin already given (`--cert-sha256`, a payload's `hubCertSha256`) must match.
  Pairing then goes to the hub's **LAN listener over TLS pinned to that certificate** (code or device flow as
  usual), never to the announced `pub` URL or plain http: an impostor announcing the real fingerprint cannot
  complete the handshake. The answer, authenticated by the pin, may name the hub's public `wss://` URL as the link
  (then checked against the system trust store); the LAN endpoints are saved pinned. Discovery never pairs or
  trusts by itself: the pairing code or the admin's approval still decides.
- **Learning the list.** The hub lists its LAN endpoints in every welcome (`lan`). The node keeps the last list
  (Android: `hub-lan.json` in app storage, bound to the paired hub URL; Linux: `lan` in `credentials.json`; both
  are dropped by a new pairing), so a start with the internet down still finds the hub.
- **Order and fallback.** Each round tries every LAN endpoint in order, then the public URL. A dial that fails before
  the welcome (refused, unreachable, TLS pin mismatch, no welcome within **5 s**) moves to the next candidate at
  once; only when every candidate failed does the normal backoff apply, and the next round starts again with the
  LAN. From version 0.3.8 a LAN address that refuses with an HTTP status, 401 and 403 included, moves to the next
  candidate like any other failure: only the public URL decides whether a token is rejected. Before, a 401/403 ended the
  round. A slow close code (4400/4409/4429, on the Linux and Mac node also 4401) still ends it.
- **Stale list.** When every remembered LAN endpoint failed, the node asks mDNS (2–3 s, at most once a minute;
  `AIGW_MDNS=off` on the Linux node disables it) before the public URL, and dials only answers **pinned to a
  certificate the hub already advertised** over the authenticated link (a hub that moved to another address or
  port). With no known pin nothing found is dialled.
- **Failback.** While connected over the public URL, every 2 min (doubling after each round in which no LAN
  endpoint answered and, from version 0.3.8, after each switch that did not end in a welcome on the LAN, up to 30 min; a
  new LAN list or a welcome on the LAN starts at 2 min again) the node checks `GET https://<lan>/healthz` (TLS
  against the pin, **no token**). When a LAN endpoint answers 200 and no job is running, the node closes the public
  connection (1000) and reconnects, LAN first. A job in flight postpones the switch to the next check.
- **Security.** LAN endpoints must be `wss://`; `ws://` entries are ignored by nodes and refused by the hub's
  config, so the node token never crosses the LAN in clear. With `certSha256` the node accepts exactly that leaf
  certificate; without it, the system trust store and host-name check apply. The pin arrives over an authenticated
  link (the public link, or the pinned discovery pairing), so someone on a café Wi-Fi that happens to use
  the same address gets a TLS handshake failure and never the token. Package/recipe downloads still use the public URL.
- **Status.** Android shows "connected to home-hub (LAN)" and the endpoint in use; `kinherd-node status` shows
  `(lan, wss://…)` or `(public, …)`. The app logs each NSD browse under the logcat tag `aigw-mdns`.

### Segmented networks / VLANs (outside the normal flow)

When nodes live on another VLAN or subnet than the hub (an IoT VLAN, a guest network):

- Allow **TCP <LAN port> (default 8443) from the node VLAN to the hub's address** on the router/firewall (for
  example a pass rule on the node VLAN's interface, destination the hub, port 8443). Without it nodes simply use the public
  URL.
- mDNS does not cross VLANs. Either run an mDNS reflector (the router's Avahi package with reflection between the two
  interfaces, or `avahi-daemon` with `enable-reflector=yes`), or pair with the hub address / QR code instead of
  discovery. Already paired nodes do not need mDNS: the hub's welcome tells them its LAN endpoints, which work
  across VLANs once the port is allowed.
- The public URL keeps working as the fallback either way.

## Hub side (server edition)

What `server/` does with this protocol (deployment: [SERVER.md](/docs/getting-started/hub/)):

- **URLs:** `wss://<hub-host>/v1/nodes/connect` from anywhere, or on the LAN
  `wss://<hub LAN address>:8443/v1/nodes/connect` with the hub's certificate pinned. The plain `ws://` port 8080
  answers only on the hub's own computer as the Compose files set it up; [SERVER.md](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#connecting-nodes) says
  how to open it on a LAN you trust. Node tokens are virtual keys with `"kind": "node"` (dashboard *Keys*, or
  `POST /v1/admin/keys {"name":"tv","kind":"node"}`); the key's name becomes the node's name. Before the upgrade
  the hub answers 401 (bad key), 403 (not a node key) or 429 in the usual error schema.
- **Limits:** the hello must arrive within 15 s; frames from a node up to 16 MiB (a larger one ends the connection, so a
  Linux or Mac node answers 502 `internal` instead of a larger `result`; `run` frames the hub sends are at most
  ~13.4 MiB, a 10 MB image in base64, so a node's read limit must be at least that); no compression. The hub sends a
  message over 256 KB as a fragmented WebSocket message, in pieces of 256 KB, so a node needs a client library that
  joins fragments, as the usual ones do.
- **Slow links:** the hub ends a connection when a message to the node makes no progress for 30 s or takes longer than
  2 minutes in total. Pings are answered between two pieces, within 5 s on a link of about 0.4 Mbit/s or more. The
  state frames (`trust`, `revocations`, `recipes`, `approval`, `tickets`) go out in order after the message in
  progress; when the connection ends first, the next one brings the current state. A Linux or Mac node sends its
  messages to the hub in the same pieces and under the same two limits.
- **Liveness:** the hub pings every 20 s and closes with 4408 after 90 s without frames or pongs.
- **Routing:** among online nodes with the model: `state` `loaded` first, then the lowest EWMA round-trip latency for
  that model, then the fewest jobs in flight. A node that failed on the model (`state` `error`, or a 500 or 502 in the
  last 30 s) comes last. When the best node is busy, a free one with the same load state goes first, unless it is more
  than twice as slow. At most `maxInFlight` (default 2) jobs per node, further requests wait up to 10 s for a slot, then
  get 429 `busy`.
- **Retries:** if the connection drops with jobs in flight they are retried on another node with the model, else the
  client gets 503. A node's own 429 or 503 is retried too when another node with the model is free, else the client gets
  that answer. Neither happens once a part of the answer was delivered, nor for a sealed run, which only its node can
  open. Every other answer of a node and a hub timeout (`requestSec`, 504) are final.
- **Answers:** a 200 `body` is passed to the client with `servedBy` = the node's name and `via` = the hub's name.
  Errors pass through unchanged except 401/403 and non-object bodies (502 `peer_unavailable`); `model_not_found`
  drops that model from the node until its next heartbeat. `retryAfter` becomes `Retry-After`.
- **Benchmarks** go into the compatibility registry (`GET /v1/registry`) with the hello's `device`,
  `source: "auto"` and the node's name; a newer automatic result for the same model, version, device and backend
  replaces the older one. `manufacturer` and `model` in `device` are required for this. The estimator
  (`GET /v1/nodes/{name}/estimate`) uses a node's own results first, then those of the same device model. The hub does not send the
  optional on-demand `{"type":"benchmark"}` request yet.
- **Owner protections:** kept per node from `hello` and heartbeats. With the credits module on, the models of nodes that
  reported none (older apps) are not offered to other owners (routing, `/v1/route`, `/public/v1/market`); their
  own owner keeps using them.
- **Recipes:** after the welcome (and after every recipe upload or delete) the hub sends `recipes`;
  `recipeStatus` is recorded per recipe version and node, and counted per device on the public registry.
- **Pending nodes:** keys created by pairing start pending when `requireNodeApproval` is on; they connect but are
  never routed ([PAIRING.md](https://github.com/kinherd/kinherd/blob/main/docs/PAIRING.md)).
- **Revocation:** revoking a node key closes its sessions with 4401 at once, including one still in its handshake,
  and live sessions are re-checked against the key store every 60 s.
- **Direct connections:** `direct` advertisements are kept per node (admin-only in `GET /v1/nodes` and the
  dashboard), the welcome carries the ticket keys, and `directUsage` items go into the audit log and usage with
  `source: "direct"` ([DIRECT.md](https://github.com/kinherd/kinherd/blob/main/docs/DIRECT.md)).
- **Chat:** `task: "chat"` models are served on `/openai/v1/chat/completions` (nodes first, then any configured
  cloud provider), and, translated by the hub to the same chat run, on `/openai/v1/responses` and
  `/anthropic/v1/messages` (the node sees an ordinary chat request); chunks are relayed to the client as they arrive ([SERVER.md](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#openai-compatible-api-base_url--httpshubexamplecomopenaiv1)).
- **Test node:** `server/cmd/fakenode` speaks this protocol with stub models (`-models stub-llm:chat` adds an echoing chat model that
  streams; `-seal` advertises a job key and proves a device key, so sealed runs reach it; `-device-key FILE` keeps
  that device key in a file, created with mode 0600 when missing, so the node keeps its fingerprint across restarts
  and when it pairs with another hub; `-per-buyer` with `-seal` lists `seal-alias` and `per-buyer-keys` and answers
  `jobKeyFor`); `server/scripts/e2e.sh` runs hub +
  fake node + requests end to end.
