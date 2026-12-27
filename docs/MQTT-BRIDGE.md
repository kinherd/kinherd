# MQTT bridge (an example integration)

*Design and reference, Nov 2026. Code: [`mqtt-bridge/`](../mqtt-bridge/). How-to: [HOME-ASSISTANT.md](HOME-ASSISTANT.md).*

One example of integrating the general gateway with an IoT system:
an MQTT message triggers a model on the owner's nodes, and the result goes back to MQTT. Home Assistant and Frigate
are the worked example because they are common at home; anything that speaks MQTT (Node-RED, Zigbee2MQTT scripts,
industrial brokers) uses the same request/result topics. The bridge is a small process between a broker and
the hub. It owns no IoT plumbing: it subscribes to a few topics, calls the hub's native API with its own client
key, and publishes results plus Home Assistant discovery so the entities appear on their own.

```
 Frigate ──frigate/events──┐                          ┌── GET /api/events/<id>/snapshot.jpg ── Frigate
 HA / Node-RED / scripts ──┤      ┌──────────────┐    │
   aigw/request/<model> ───┴────► │ aigw-mqtt-   │ ───┴── POST /v1/models/<id>/run ──► hub ──► own node
                                  │ bridge       │         (client key, X-Max-Price: 0)
 HA ◄── homeassistant/…/config ── │              │
 HA ◄── aigw/state|event|result ◄─┘──────────────┘
```

## Contents

- [Where the code lives](#where-the-code-lives)
- [Topics and payloads](#topics-and-payloads)
- [Frigate trigger](#frigate-trigger)
- [Home Assistant discovery](#home-assistant-discovery)
- [Auth and transport](#auth-and-transport)
- [Limits, backpressure, retries, idempotency](#limits-backpressure-retries-idempotency)
- [Privacy](#privacy)
- [Failure modes](#failure-modes)
- [Configuration](#configuration)
- [How it runs](#how-it-runs)
- [Libraries](#libraries)
- [Tests](#tests)
- [Live test (Nov 2026)](#live-test-nov-2026)
- [Possible later: the hub as a Frigate detector](#possible-later-the-hub-as-a-frigate-detector)
- [Open items](#open-items)

## Where the code lives

A separate Go module, `mqtt-bridge/` (`kinherd.dev/hub/mqtt-bridge`), not a `cmd` under `server/`:

- **It is a client of the hub, not part of it.** It only uses the public native API (`/v1/models/{id}/run`),
  exactly like `tools/gateway_client.py`. Nothing in `server/internal` is useful to it, and keeping it outside
  enforces that it never reaches into the hub's database or internals.
- **Dependencies stay out of the hub.** The MQTT client (and the test broker) would otherwise enter the hub's
  `go.sum`, its govulncheck surface and its image. The hub image stays what it is today.
- **It runs somewhere else.** The hub may be in the cloud or on the home server; the bridge belongs next to the
  broker and Frigate (same Docker network). Separate image, separate release cadence.
- Same pattern as `node-linux/`: own `go.mod`, own CI workflow with path filters, own Renovate group.

Layout: `cmd/kinherd-mqtt-bridge` (flags, signals) and `internal/bridge` (`config.go`, `hub.go` client, `fetch.go`
allow-listed fetcher + dedupe + rate limiter, `frigate.go`, `discovery.go`, `bridge.go` MQTT session, queue and
workers).

## Topics and payloads

`<p>` is `mqtt.topicPrefix` (default `aigw`). All results are JSON; images never appear in any published message.

| Topic | Direction | Retained | Content |
|---|---|---|---|
| `<p>/request/<model>` | in | no | raw image bytes (JPEG/PNG/WebP/…; the hub sniffs), or JSON `{"id"?, "image": "<base64 or data: URL>"}` (standard or URL alphabet; line breaks, spaces and tabs are ignored, so wrapped `base64` output works) or `{"id"?, "url": "http://allowed-host/…"}` |
| `<p>/result/<model>/<id>` | out | no | the result for one request or Frigate event (below), success or error |
| `<p>/rejected/<model>/<id>` | out | no | a request that reuses an id another request holds (`409 duplicate_request_running` or `duplicate_request_mismatch`, and also a malformed, oversize, busy, expired or fetch-failed request, or the answer of a correlation-data request, on that id) and that set no response topic; carries the refused payload's `payloadSha256`. After the id is released (after the dedupe window, or earlier when the store is full) answers use the result topic again, so check the digest |
| `<p>/response/…` (MQTT v5 response topic) | out | no | the same result, with the request's correlation data, when the request set a response topic **under `<p>/response/`**; any other response topic (discovery, status, state, request, wildcards, other prefixes) is ignored, so a requester cannot make the bridge publish with its broker rights where it could not (confused deputy) |
| `<p>/state/model/<model>` | out | **yes** | the last *successful* request result for that model (HA sensor state + attributes) |
| `<p>/state/frigate/<rule>/<camera>` | out | **yes** | the last successful Frigate result for that rule and camera |
| `<p>/event/model/<model>`, `<p>/event/frigate/<rule>/<camera>` | out | no | every result and error, with `"event_type": "result"\|"error"` (HA event entity) |
| `<p>/bridge/status` | out | **yes** | `online` / `offline` (Last Will), HA availability |
| `frigate/events` (`frigate.topic`) | in | — | Frigate's event stream |
| `homeassistant/status` | in | — | HA's birth message; `online` → the bridge announces again (one run at a time; births during a run add at most one more) |

**Request id.** `id` from the JSON body, else the MQTT v5 correlation data if it is a valid id, else a random one.
Ids are `[A-Za-z0-9._-]{1,64}` so they are safe as a topic level; anything else is a `bad_request`. Raw-bytes
requests without correlation data therefore get a generated id, and the caller subscribes to
`<p>/result/<model>/+` or uses a v5 response topic. Only a JSON `id` is an idempotency key (below); correlation
data only names the answer, because many clients send the same correlation data with every request.

**Payload digest.** Every result for a request carries `payloadSha256`, the hex SHA-256 of the request payload
it answers (the bytes as published). Anyone allowed to publish on the request topic can send an id first, so a
client without a v5 response topic should use unguessable ids (16+ random characters), subscribe to
`<p>/rejected/<model>/<id>` as well as the result topic, and check that a result's `payloadSha256` is the digest
of its own payload; a message on the rejected topic with its digest means the id was taken. The same holds for
every other answer under an id that another request holds (running, or finished within `dedupeTTLMin`): a
malformed request with that JSON id, or a request whose id comes from correlation data, is answered on its own
response topic if it set one, else on `<p>/rejected/<model>/<id>`, never on that id's result topic.

**Model.** Only models listed in `models` are accepted on the request topic (`"*"` accepts any; the hub key's
scopes still apply). Others get `404 model_not_allowed` without a hub call.

**Result:**

```json
{"ok": true, "id": "1700000000.5-abc", "model": "bird-classifier", "source": "frigate",
 "label": "robin", "score": 0.7, "labels": [{"label": "robin", "score": 0.7}, {"label": "sparrow", "score": 0.2}],
 "version": "3", "ms": 42, "backend": "npu", "servedBy": "tv",
 "camera": "garden", "rule": "birds", "frigateLabel": "bird", "ts": "2026-11-19T07:12:03.5Z"}
```

`labels` are sorted by score and cut to `topK` (default 5); `label`/`score` are the top one. Model outputs other
than labels (an `embedding`, …) are passed through under `output`. A request's result (not a Frigate one) also
carries `"payloadSha256": "<hex>"` (see **Payload digest**). Errors:

```json
{"ok": false, "id": "r-1", "model": "bird-classifier", "source": "request",
 "error": {"status": 503, "code": "unavailable", "message": "node offline"}, "ts": "…"}
```

`error.code` is the hub's code when the hub answered (`model_not_found`, `busy`, `unavailable`, `quota_exceeded`,
`rate_limited`, …), otherwise the bridge's: `payload_too_large` (413), `bad_request` (400), `empty_body` (411),
`model_not_allowed` (404), `url_not_allowed` (403), `image_not_found` / `fetch_failed` (502), `busy` (429, bridge
queue full), `expired` (504, waited too long), `hub_unavailable` / `hub_timeout` (status 0: hub not reached).

Order of publication per job: retained state (success only), event, result, response topic. Whoever waits for the
result finds the state already updated. Errors never overwrite the retained state, so a sensor keeps its last good
value and the error is visible through the event entity.

## Frigate trigger

The bridge subscribes to `frigate/events` (`{"type": "new"|"update"|"end", "before": {…}, "after": {…}}`) and
checks every rule against `after`:

| Rule field | Match |
|---|---|
| `on` | event `type` (default `new`, `update`) |
| `labels` | Frigate's object label (`bird`, `person`, `car`, …); empty = any |
| `cameras` | camera name; empty = any |
| `zones` | one of these in `current_zones` or `entered_zones`; empty = any |
| `minScore` | `max(top_score, score)` at least this |
| — | `false_positive: true` never matches |

The **first** matching message per (rule, event id) runs the model: the bridge fetches
`GET {frigate.url}/api/events/<id>/snapshot.jpg?crop=1&bbox=0&timestamp=0[&h=<height>]` (the best snapshot so far,
cropped to the object, which is what a classifier wants; it works while the event is still in progress), posts it
to the rule's model and publishes the result with `source: "frigate"`, `camera`, `rule` and `frigateLabel`. Later
`update`/`end` messages of the same event are ignored (idempotency below). One event can trigger several rules
(e.g. a bird classifier and a CLIP embedding).

Typical rules: species of a `bird` on the feeder camera, make/colour of a `car` in the driveway zone, "is this our
cat" for a `cat` at the door (a small classifier or CLIP + a reference embedding), package/no package for a
`person` at the door.

## Home Assistant discovery

On every (re)connect and when HA publishes `homeassistant/status` = `online`, the bridge publishes retained
discovery configs (`discovery.prefix`, default `homeassistant`; `discovery.nodeId`, default `aigw`):

| Topic | Entity |
|---|---|
| `homeassistant/sensor/aigw/model_<model>/config` | sensor: state = top label, attributes = the whole result, from `<p>/state/model/<model>` |
| `homeassistant/event/aigw/model_<model>/config` | event entity, `event_types: [result, error]`, from `<p>/event/model/<model>` |
| `homeassistant/sensor/aigw/frigate_<rule>_<camera>/config` | sensor for a Frigate rule on one camera |
| `homeassistant/event/aigw/frigate_<rule>_<camera>/config` | its event entity |

Every entity has `unique_id` `<nodeId>_<objectId>` (`_event` for event entities), `availability_topic`
`<p>/bridge/status`, an `origin` block and one shared device ("AI Gateway", model "MQTT bridge", `sw_version`), so
HA groups them under one device. Models listed in `models` and rule × listed camera are announced at start; a rule
without `cameras` announces a camera the first time one of its events matches, up to `discovery.maxDynamic`
(default 16, `-1` = never): anyone who can publish on `frigate/events` could otherwise invent cameras and fill the
broker with retained configs. Past the cap results are still published, only no entity is created (logged). With
discovery on, prefer listing `cameras` in every rule; checking camera names against Frigate's `/api/config` is an
open item. Removing an entity: delete it in HA,
or publish an empty retained payload to its config topic (not automated yet).

**Compact payloads for HA.** The state and event topics carry the result with every model output larger than 1 KB
of JSON replaced by `{"omitted": true, "bytes": n, "length": n}` (e.g. a 768-float CLIP embedding, ~16 KB, which
HA's recorder refuses to store: attributes are capped at 16 KB). `<p>/result/…` and the MQTT v5 response topic keep
the full output. A sensor for a model without labels (an embedding) has the state `ok` instead of an empty one.

## Auth and transport

| Link | How |
|---|---|
| Bridge → hub | `Authorization: Bearer <client key>` read from `hub.keyFile` (env `AIGW_BRIDGE_HUB_KEY_FILE`), never from the YAML itself, never logged. HTTPS with the system trust store (the hub has a public certificate), or `hub.caFile` for a private CA. Redirects are not followed (the key would travel with them). An `http://` URL is refused unless the host is loopback or `hub.allowPlainHTTP: true` is set; `mqtt.caFile`/`certFile`/`keyFile` with `mqtt://` or `ws://` are refused too (they would be ignored and the password sent in cleartext). |
| Own nodes only | `hub.ownNodesOnly: true` (default) sends `X-Max-Price: 0` on every run. Market listings cost at least `market.minPrice` (> 0) while the key owner's own nodes are free, so a 0 ceiling means only the owner's devices ever serve the bridge — and camera snapshots never reach a stranger's node, even if the market is switched on later. |
| Key scope | Create the key with `scopes` = exactly the models the bridge uses, a `ratePerMinute` and a `dailyQuota` ([SERVER.md](SERVER.md#keys)). A leaked bridge key can then run those models at that rate, nothing else. |
| Bridge → broker | MQTT v5. `mqtt://` on the Docker network, or `mqtts://` / `wss://` with TLS ≥ 1.2, system roots or `mqtt.caFile`, optional client certificate (`certFile`/`keyFile`). Username plus `passwordFile` (env `AIGW_BRIDGE_MQTT_PASSWORD_FILE`). Give the bridge its own broker user with an ACL: subscribe `aigw/request/+`, `frigate/events`, `homeassistant/status`; publish `aigw/#` and `homeassistant/+/aigw/#`. |
| Bridge → Frigate | `frigate.url` (the internal API port on the Docker network). The fetcher only talks to the Frigate host and `fetch.allowHosts` (below), and on the Frigate host only to the event snapshot path (below). |
| Secrets in URLs | `hub.url`, `mqtt.url` and `frigate.url` with `user:password@` are rejected at start (use the key and password files). Logs show only scheme and host of each URL; network errors published to MQTT carry neither URL nor address. |

## Limits, backpressure, retries, idempotency

- **Payload limit** `limits.maxPayloadKB` (default 8192; keep it ≤ the hub's `maxBodyMB`): raw requests, decoded
  base64 (the JSON is pre-checked at 4/3 of the limit plus room for line breaks) and fetched snapshots (`Content-Length` and a hard read
  limit). Oversize → `413 payload_too_large`, no hub call. At the protocol level the bridge announces an MQTT v5
  *Maximum Packet Size* of 2 × limit + 64 KB, so the broker never even delivers a huge publish.
- **Bounded queue** `limits.queueSize` (16) and `limits.workers` (2, matching the hub's per-node in-flight default).
  The MQTT receive path never blocks: it parses, checks and enqueues. Refusals and the discovery of a new camera
  are published by one background publisher with a queue of 64; when that is full, the refusal is dropped with a
  log line (and the camera is announced on its next event). The bridge sets the MQTT v5 *Receive Maximum* to
  `queueSize + workers` (at least 16), so the broker holds back further QoS 1 messages instead of the client
  buffering up to 65535 of them. With the queue full the request is answered
  `429 busy` at once (through the same background publisher) and its id is forgotten, so a later redelivery or Frigate update can try again.
- **Rate limit** `limits.ratePerMinute` (30, `-1` = unlimited; small burst allowed): workers wait for a slot before
  every hub call, retries included, so a burst fills the queue and the overflow is refused — the hub never sees more than the configured rate. Keep it at
  or below the key's `ratePerMinute`.
- **Staleness** `limits.maxQueueWaitSec` (30): a job that waited longer is answered `504 expired` instead of
  classifying a minutes-old doorbell snapshot after a hub outage.
- **Retries** `hub.retries` (2) on `429` (except `quota_exceeded`), `502`, `503`, `504` and network errors: backoff
  0.5 s, 1 s, … or the hub's `Retry-After` (capped at 10 s), then a rate-limit slot. A `hub_timeout` (no answer
  within `hub.timeoutSec`) is not retried: the node may still be running the job. Other errors (404 not found / out of scope, 400, 413,
  415) fail at once. Each attempt has `hub.timeoutSec` (30). Every attempt of one job carries the same
  `X-Request-ID`, so the hub's audit log shows them together.
- **Idempotency.** Ids are remembered for `limits.dedupeTTLMin` (10 min, at most `dedupeMax` = 10 000): a JSON
  request `id` per model (QoS 1 redeliveries, a script sending twice, a retry after an error) and a Frigate event id
  per rule run the model once. A request with an id that is already known is never run again; it is answered
  (on its own v5 response topic if it set one, else on `<p>/result/<model>/<id>`, never on the HA topics):
  - while the first still runs: `409 duplicate_request_running` (the first's result follows on the result topic);
    on the duplicate's own response topic, or without one on `<p>/rejected/<model>/<id>` (never on the result
    topic, where it would reach whoever waits there for the first request as its answer);
  - after the first finished: the first's answer, byte for byte, the same `ok`/`error`, `ts` included. Answers are
    kept up to 64 KB each and 8 MB in all, oldest dropped first; when it is no longer kept:
    `409 duplicate_request_done` (send a new id);
  - the same id with a different payload (another request reusing the id): `409 duplicate_request_mismatch`.
    "The same payload" means byte for byte: other whitespace, another key order or an extra field such as a
    timestamp makes it a different payload, so a client that resends must send the identical bytes. This 409 goes
    to the duplicate's own response topic, or without one to `<p>/rejected/<model>/<id>` with the refused
    payload's `payloadSha256` (so a publish under someone else's id cannot put an error on that id's result
    topic, and the owner of the id still sees that it was taken; see **Payload digest** above).

  A job that failed before the hub was called (`busy`, `expired`, a failed or refused image fetch, shutting down)
  did not run the model; its id is given back, so a retry with the same id runs. Correlation data and generated
  ids are not remembered (each such publish is its own request). Memory only: after a restart, or once an id is
  older than `dedupeTTLMin` or pushed out by `dedupeMax` newer ids, the same id runs again. A Frigate run that fails (snapshot fetch, hub error,
  `expired`) is run again on the event's next `update`, at most 3 runs per event and rule in all.
- **QoS.** Subscriptions and publishes use `mqtt.qos` (default 1). Sessions are clean (no broker-side queue while the
  bridge is down): stale camera events are not worth replaying.

## Privacy

- Images (request payloads, snapshots) live only in memory for the duration of one job and are dropped after it; the
  bridge has no volume and writes nothing to disk (the container runs `read_only`).
- Published results contain labels, scores and metadata only, never the image or its URL.
- Logs carry model, id, source, node and timings; never payloads, keys, passwords or URLs with query strings. Error
  messages published to MQTT have hosts and addresses scrubbed.
- `{"url": …}` requests can only fetch from the Frigate host and `fetch.allowHosts` (`http`/`https`, no userinfo,
  redirects only to allowed hosts): a message on the broker cannot make the bridge probe the LAN or cloud metadata
  endpoints (SSRF).
- On the Frigate host (its host name, any port) only `/api/events/<id>/snapshot.jpg` may be fetched, by the bridge
  itself and by `{"url": …}` requests: Frigate's internal port serves every camera's recordings, clips and its
  configuration without authentication. `frigate.allowedPaths` adds patterns (`*` is one id segment), for example
  `/api/events/*/thumbnail.jpg` or `/api/*/latest.jpg`; the last segment must be an image file name ending in
  `.jpg`, `.jpeg`, `.png` or `.webp` (so `/api/*` or `/*/*/*` are refused at start: they would open `/api/config`). The parsed path is matched segment by segment: any
  percent-encoding in the path, empty, `.` or `..` segments, and a query other than `bbox`, `crop`, `timestamp`,
  `h`, `quality` (each once, a number) are refused with `403 url_not_allowed`; so are redirects to such a path.
  Do not list the Frigate host under another name or address in `fetch.allowHosts`: the rule follows
  `frigate.url`'s host name. When `frigate.url` has a path (a reverse proxy, e.g. `https://nvr.lan/frigate` or
  `http://ha:8123/api/frigate`), the paths and patterns apply below it, and nothing outside it may be fetched
  from that host.
- Runs stay on the owner's own nodes (`X-Max-Price: 0`), so data stays in the house when the hub and nodes are.
  (With a cloud-hosted hub the snapshot still transits the hub over TLS.)

## Failure modes

| Situation | Behaviour |
|---|---|
| Broker down / restart | autopaho reconnects (2 s delay); on reconnect the bridge resubscribes, publishes `online`, announces discovery again. The Last Will marks entities unavailable meanwhile. Results finishing while disconnected wait up to 10 s for the connection, then are dropped (logged). |
| Broker refuses a subscription | Usually an ACL without `homeassistant/status` or `frigate/events`. The error log names the topic; the granted topics keep working, so the bridge still publishes `online` and announces, but `/healthz` answers 503 `subscription_refused` (container unhealthy) and the bridge subscribes to the refused topics again (5 s, doubling to 5 min) until the ACL allows them. |
| Hub unreachable | retries (not after a timeout), then an error result `hub_unavailable` / `hub_timeout`; the sensor keeps its last value, the event entity fires `error`. |
| Hub answers 5xx / node busy | retried with backoff / `Retry-After`, then the hub's error code is published. |
| Node offline / model not on any own node | the hub answers `404 model_not_found` (or `503`) → published as is, not retried. Note that out-of-scope models also look like `model_not_found`. |
| Daily quota used up | `429 quota_exceeded`, not retried. |
| Frigate API down or event gone | `fetch_failed` / `image_not_found` error result, no hub call. |
| Flood of events | bounded queue → `busy`; rate limit protects the hub; `expired` for jobs that waited too long. |
| HA restarted | HA's birth message → discovery republished; retained state and status are still on the broker. HA restores each event entity's last state, coming from `unavailable`: a state trigger on it fires again unless it has `not_from: unavailable` (the examples in HOME-ASSISTANT.md do). Same when the bridge reconnects. |
| Bridge stuck / disconnected | `GET /healthz` on `health.listen` answers 503; the container HEALTHCHECK (`kinherd-mqtt-bridge healthcheck`) turns the container unhealthy. |
| Bridge SIGTERM | stops taking new jobs, finishes running ones (up to 20 s), publishes `offline`, disconnects. The compose file sets `stop_grace_period: 25s` so Docker (default 10 s) does not kill it during the drain; keep that when you run the image another way. |
| Bad config or unreadable secret | exits 2 at start with every problem listed (`-check` validates without connecting). |

## Configuration

YAML (`-config` or `AIGW_BRIDGE_CONFIG`, default `/config/bridge.yaml` in the image). Unknown keys are rejected and
all problems are reported at once. Annotated example with every default:
[`mqtt-bridge/bridge.example.yaml`](../mqtt-bridge/bridge.example.yaml).

| Key | Default | Meaning |
|---|---|---|
| `hub.url` | — | hub base URL |
| `hub.keyFile` | — | client key file (env `AIGW_BRIDGE_HUB_KEY_FILE`) |
| `hub.caFile` | system roots | private CA for the hub |
| `hub.ownNodesOnly` | `true` | `X-Max-Price: 0` |
| `hub.timeoutSec` / `hub.retries` | 30 / 2 | per attempt / extra attempts |
| `hub.allowPlainHTTP` | false | allow an `http://` hub URL on a host that is not loopback (a trusted Docker network); otherwise refused, since the key would travel in cleartext |
| `mqtt.url` | — | `mqtt://`, `mqtts://`, `ws://`, `wss://` |
| `mqtt.clientId` | `kinherd-mqtt-bridge` | must be unique on the broker |
| `mqtt.username`, `mqtt.passwordFile` | none | broker credentials (env `AIGW_BRIDGE_MQTT_PASSWORD_FILE`) |
| `mqtt.caFile`, `mqtt.certFile`, `mqtt.keyFile` | none | TLS to the broker |
| `mqtt.topicPrefix` | `aigw` | |
| `mqtt.qos` | 1 | 0 or 1 |
| `mqtt.keepAliveSec` | 30 | |
| `limits.maxPayloadKB` | 8192 | |
| `limits.queueSize` / `workers` | 16 / 2 | |
| `limits.ratePerMinute` | 30 | `-1` = unlimited |
| `limits.maxQueueWaitSec` | 30 | |
| `limits.dedupeTTLMin` / `dedupeMax` | 10 / 10000 | |
| `models` | none | models accepted on the request topic and announced (`"*"` = any, not announced) |
| `topK` | 5 | labels kept per result |
| `discovery.enabled` / `prefix` / `nodeId` | `true` / `homeassistant` / `aigw` | |
| `discovery.maxDynamic` | 16 | entities created at run time for cameras a rule does not list (`-1` = none) |
| `frigate.url` | none (Frigate off) | Frigate API base; may carry a reverse proxy path prefix (`https://nvr.lan/frigate`) |
| `frigate.topic` | `frigate/events` | |
| `frigate.timeoutSec` | 10 | snapshot fetch |
| `frigate.rules[]` | — | `name`, `model`, `labels`, `cameras`, `zones`, `minScore`, `on`, `crop` (true), `height` |
| `frigate.allowedPaths` | none | Frigate paths `{"url": …}` requests may fetch beyond `/api/events/*/snapshot.jpg` (`*` = one segment; the last segment a literal `.jpg`/`.jpeg`/`.png`/`.webp` name) |
| `fetch.allowHosts` | none | extra hosts for `{"url": …}` requests |
| `health.listen` | `127.0.0.1:9101` | health endpoint for the healthcheck (`off` disables); inside the container only, not published |
| `logLevel` | `info` | JSON logs on stdout |

**Upgrading:** a bridge now checks its config more strictly. An existing config stops at start with exit code 2, and the
message names the setting, when:
- `hub.url` is an `http://` address on a host that is not loopback (for example `http://hub:8080`, the hub on the same
  Docker network): add `hub.allowPlainHTTP: true`, or use the hub's `https://` address;
- TLS files are set (`mqtt.caFile`, certificate or key) with an `mqtt://`, `tcp://` or `ws://` broker URL: use
  `mqtts://`, or remove the TLS files;
- a Frigate rule has a `height` outside 1-99999.

The Frigate path rule fails later, at run time, not at start: a `{"url": …}` request, or the bridge's own fetch, for a
Frigate path other than `/api/events/*/snapshot.jpg` (clips, the event list, other cameras) is answered with
`url_not_allowed`. Add the paths you need to `frigate.allowedPaths`.

If the hub runs from `server/docker-compose.yml`, it now listens on `127.0.0.1:8080` only. A bridge or a LAN client
that reaches it as `http://<host LAN address>:8080` also needs `AIGW_LISTEN=:8080` in the hub's `.env`.

## How it runs

- **Docker on the home server** (now): `mqtt-bridge/Dockerfile` builds a static binary on distroless/static, uid
  65532, no ports, no volume; `mqtt-bridge/docker-compose.yml` mounts the config read-only and the secrets directory,
  with `read_only`, `cap_drop: ALL`, `no-new-privileges`. Put it on the same Docker network as Mosquitto and Frigate.
  **Healthcheck:** the image has no shell or curl, so the binary checks itself: `kinherd-mqtt-bridge healthcheck`
  (Dockerfile `HEALTHCHECK`, compose `healthcheck:`) reads `health.listen` from the config (no secrets needed) and
  asks `GET /healthz`: 200 `{"status":"ok","mqtt":true,"queue":n}` while connected and subscribed, else 503 (`disconnected`, or `subscription_refused` when the broker refused a topic).
  For Docker Swarm, add a service next to the hub's with the key and the MQTT password as swarm secrets.
- **Binary** (for development): `go run ./cmd/kinherd-mqtt-bridge -config bridge.yaml`.

## Libraries

| Library | Version | Why |
|---|---|---|
| [`github.com/eclipse/paho.golang`](https://github.com/eclipse/paho.golang) (`autopaho`) | v0.23.0 (Sep 2025) | Eclipse Paho's MQTT **v5** client, the actively developed Paho Go line. `autopaho` handles reconnect and resubscribe (in `OnConnectionUp`); v5 gives us response topic / correlation data for request–response, Maximum Packet Size, and clean reason codes. Pre-1.0, so the API can still move: pinned, Renovate PRs reviewed by hand. |
| `github.com/eclipse/paho.mqtt.golang` | not used | v1.5.1 (Sep 2025) is maintained but MQTT 3.1.1 only and in maintenance mode; no response topics or packet-size negotiation. A fallback if a user's broker cannot do v5 (Mosquitto ≥ 1.6, EMQX, HiveMQ and the HA add-on all can). |
| [`github.com/mochi-mqtt/server/v2`](https://github.com/mochi-mqtt/server) | v2.7.9 (Mar 2025), **tests only** | embeddable MQTT v5 broker with an inline client: the tests run a real broker in process, no Mosquitto container. It is in `go.mod` but not linked into the binary. |
| `go.yaml.in/yaml/v3` | v3.0.4 | the same YAML library as the hub (strict `KnownFields`). |

No other dependencies (standard library HTTP, TLS, slog).

## Tests

`go test -race ./...` in `mqtt-bridge/` (CI: `.github/workflows/mqtt-bridge.yml`). Each test starts a mochi broker
on `127.0.0.1:0`, an `httptest` hub and an `httptest` Frigate, and the bridge between them:

| Test | Covers |
|---|---|
| `TestRequestResult` | JSON + base64 request → hub (key, `X-Max-Price: 0`, exact body) → result topic, event, retained state; raw bytes get a generated id |
| `TestFrigateEventSnapshotResult` | Frigate event → snapshot fetch (`crop=1`) → hub receives the snapshot → result with camera/rule/label, retained Frigate state, event |
| `TestFrigateDuplicateEventIgnored` | `new` + two `update`s of one event id → one fetch, one hub call, one result |
| `TestFrigateFilters`, `TestFrigateSnapshotMissing` | score/label/camera/type filters, invalid ids; missing snapshot → error, no hub call |
| `TestDiscovery` | status `online`, sensor and event configs (unique ids, topics, availability, device), lazy camera announce, re-announce on HA birth |
| `TestOversizePayloadRejected` | raw and base64 over the limit → `payload_too_large`, error event, no hub call, state untouched |
| `TestHubErrorResult`, `TestHubDown` | 503 → retried then the hub's code; 404 not retried; unreachable hub → `hub_unavailable` without the address |
| `TestDuplicateRequestIDRunsOnce`, `TestDuplicateWhileRunning` | same request id twice → one run; a duplicate while it runs gets `409 duplicate_request_running` on its response topic only (nothing on the result topic without one), then the stored answer; another payload with that id gets `409 duplicate_request_mismatch` on its response topic only |
| `TestReusedIDOnOtherPathsNotOnResultTopic` | a malformed request and a correlation-data request that reuse a held id answer on their response topic or the rejected topic, nothing on the holder's result topic; a free id still answers on the result topic |
| `TestSquattedIDIsReportedOnRejectedTopic` | an id sent first by someone else: the real request gets `409 duplicate_request_mismatch` on `<p>/rejected/<model>/<id>` with its digest, nothing on the first requester's result topic, and every request result carries `payloadSha256` |
| `TestRetrySameIDAfterHubFailure`, `TestRetrySameIDAfterFailureBeforeHub` | a retry after a hub error gets the first (error) answer, also on its own response topic with its correlation data, without a second hub call; a retry after a failure before the hub runs |
| `TestConstantCorrelationData`, `TestReqStore` | the same correlation data on every request: each runs and is answered; the id store's TTL, byte caps and bound (running ids are never dropped) |
| `TestRequestRefusals`, `TestRequestByAllowedURL` | model not in the list, URL outside the allow-list (metadata IP), bad id, bad JSON; URL on the Frigate host works |
| `TestFrigateURLPathsRestricted`, `TestFrigateRedirectToRefusedPath`, `TestFrigateAllowedPathsWiden` | on the Frigate host only the snapshot path: config, clips, `..`, encoded or double-encoded paths, extra query keys, a forged event id `..` and redirects are refused; `frigate.allowedPaths` widens it |
| `TestQueueFullBusy` | 1 running + 16 queued → the 18th gets `busy` |
| `TestBrokerCredentials` | broker with an auth ledger; username + password file |
| `TestResponseTopicRestricted` | response topics outside `<p>/response/` (discovery, status, request, wildcards) are not published to; a valid one gets the result and correlation id |
| `TestDynamicEntitiesCapped` | forged Frigate cameras past `discovery.maxDynamic` get results but no discovery config |
| `TestEmbeddingCompactForHomeAssistant` | a 768-float embedding stays whole on the result topic, is summarised (`omitted`, `length`) on the state and event topics, small outputs pass |
| `TestHealthEndpoint`, `TestHealthOffAndNothingListening`, `TestHealthListenFromConfig`, `TestHealthListenValidated` | `/healthz` 200 while connected, 503 when not; `off`; the healthcheck reads only `health.listen` (no secrets); validation |
| `TestHealthcheckCommand` (cmd) | the `healthcheck` subcommand: exit 0 healthy, 1 unhealthy / `off` / missing config / nothing listening, 2 bad flag; reads only `health.listen` |
| config/unit tests | defaults, every validation error, example config parses, Retry-After honoured, `quota_exceeded` not retried, dedupe TTL and bound, limiter spacing, snapshot URL |

## Live test (Nov 2026)

Run against the live hub with a throwaway Mosquitto 2 and Home Assistant (container `stable`, 2026.11) in a Lima VM,
the bridge natively on the Mac, a fake Frigate API serving a sample JPEG, and a dedicated client key (home owner,
scopes `clip-l14-336` and `efficientnet-lite4-int8`, revoked afterwards). Results:

- Discovery: one device "AI Gateway" with 4 sensors and 4 event entities, ids as in HOME-ASSISTANT.md.
- Raw and JSON requests, MQTT v5 response topic with correlation data, idempotent request ids, refusal of a model
  not in `models`: all as specified. `clip-l14-336` ran on the phone (1.5–17 s; the first call loads the model).
- Frigate `new` + `update` of one event → one snapshot fetch (`crop=1`), one run; `efficientnet-lite4-int8` with
  the TV asleep → `model_not_found` error event → the error automation fired.
- Hub over its LAN address (`http://<LAN>:<port>`) and over `https://<public host>` both worked from the bridge (an `http://` LAN URL now needs `hub.allowPlainHTTP: true`).
- Bridge stop → entities `unavailable` (Last Will / `offline`); restart → `online`, re-announced.

Bugs found and fixed: HA's recorder refused the sensor attributes of an embedding model (> 16 KB) and the sensor
state was empty (→ compact HA payloads, state `ok`); the example automations re-fired on every HA restart and
bridge reconnect (→ `not_from: unavailable`); the car-log example failed on a model without `label`/`score`
(→ `default` filters). Screenshots: [`docs/assets/ha-test/`](assets/ha-test/).

## Possible later: the hub as a Frigate detector

Not planned. A Frigate *detector* would run object detection on every analysed frame (tens of inferences per second,
a ~20–30 ms budget per call), unlike the bridge's one classification per event. Frigate already has native detectors
for the always-on hardware that meets that budget (Coral, Hailo, OpenVINO), while phones and TVs are not always on,
so the value is low. It would need the direct path from a Python plugin, a binary tensor request type, a local
fallback and aggregated usage instead of one audit row per frame first.

## Open items

- Cleanup of discovery configs for removed models/rules (empty retained payloads).
- A Prometheus `/metrics` listener (queue depth, busy/expired counts, hub latency).
- Persistent dedupe across restarts (only matters with QoS 1 sessions, which are off).
- A ready-made swarm service definition (and, if there is demand, Home Assistant add-on packaging).
- MQTT 3.1.1 fallback (paho.mqtt.golang) if a user's broker lacks v5.
- Frigate auth (port 8971, JWT) for a Frigate that is not on the same Docker network.
- Validate Frigate camera names against `GET /api/config` before announcing them.
