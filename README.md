# Kinherd

Kinherd is free, open-source software that runs AI models on the phones, TVs and computers you already own, through
one small hub you run yourself. Your devices connect to the hub as nodes and run the models; your apps call the hub
with an OpenAI-compatible API and their own key.

- **https://kinherd.dev** is the site of this project: documentation, compatibility registry, downloads.
- **https://kinherd.com** is Kinherd Cloud, a hosted service (private beta). With Kinherd you run the hub yourself;
  Kinherd Cloud runs it for you.

**New here? [docs/QUICKSTART.md](docs/QUICKSTART.md)** starts a hub, connects this computer and ends with an answer from
a chat model.

- **Hub:** one Go program, usually in Docker. It checks each app's key and limits, picks the device, logs the request
  and has a dashboard. It runs no models itself.
- **Nodes:** the Android app for phones, TVs and set-top boxes (LiteRT on the GPU or NPU; an NNAPI build for TVs and
  32-bit devices; chat models on phones), and `kinherd-node` for Linux and macOS (chat models through llama.cpp,
  [docs/LLM.md](docs/LLM.md); on Linux also image models).
- **APIs:** OpenAI-compatible (`/openai/v1`), Anthropic Messages, a native API for raw image bytes, and same-device
  IPC on Android.

**Where a request goes.** By default from your app to your hub to a node on your network, and no further. Two
things can change that, and both are off until the operator sets them up: a cloud provider fallback for chat
(`openai.providers`), and a public URL in front of the hub for nodes or clients away from home. Every answer says
which way it went (`X-AIGW-Path: local|cloud`), and a key marked `"local": true` is refused anything but a local
path ([docs/SERVER.md](docs/SERVER.md#local-only-and-the-path-indicator)). A client can also seal a request for the
node that runs it, so the hub relays only ciphertext ([docs/E2E.md](docs/E2E.md)).

## Our promise

- Kinherd is free. The code is under the Apache License 2.0, and what has been released stays that way.
- There are no paid features and no licence key, and nothing that is free becomes paid.
- Kinherd works without Kinherd Cloud. No part of the hub, the nodes or the apps needs it.
- Kinherd Cloud runs the same public hub code, unmodified. What it needs in the hub is built here first, for
  everybody.
- The code has no analytics, and nothing in it reports your usage to the project.
- You can download your account's data at any time, free, and import it into your own hub.

The services around the hosted hub (sign-up, placing accounts on hubs, billing and backups) are not open source; none
of them is needed to run Kinherd. More on https://kinherd.dev/open-source/.

## What else is here

Accounts with passkeys ([docs/ACCOUNTS.md](docs/ACCOUNTS.md)), groups that share devices for free
([docs/GROUPS.md](docs/GROUPS.md)), direct connections at home ([docs/DIRECT.md](docs/DIRECT.md)), and small helpers
for JavaScript and Python ([sdk/](sdk/)). MQTT-driven tools such as Home Assistant connect through the MQTT bridge
([docs/MQTT-BRIDGE.md](docs/MQTT-BRIDGE.md), how-to in [docs/HOME-ASSISTANT.md](docs/HOME-ASSISTANT.md)). A hub can
also let accounts use each other's devices for credits; this is off by default ([docs/CREDITS.md](docs/CREDITS.md)).
The model package format is in [docs/MODEL_PACKAGE.md](docs/MODEL_PACKAGE.md).

The reference model is **CLIP ViT-L/14-336** (image encoder, 16-bit weights, 582 MB) on the GPU through LiteRT 2:
about 1.5 s per photo on a Pixel 7 Pro, 1.65 s round trip from a laptop on the same network.

Kinherd was called IoT AI Gateway before the rename; some identifiers keep the old `aigw` prefix (see
[docs/UPDATES.md](docs/UPDATES.md), "Names before the rename").

## Architecture

```
 LAN client ──HTTPS──▶ GatewayServer (NanoHTTPD)    same-device app ──Binder──▶ LocalGatewayService (IGatewayService)
                          │                                                        │ signature permission
                          ▼                                                        ▼
                 GatewayApi ── LAN check ─ TokenStore (scopes) ─ RateLimiter ─ routing ─ AuditLog / Metrics
                      │                                                   │
                      │                              not installed here ──▶ PeerDirectory ──pinned HTTPS──▶ model node
                      ▼
                 ModelScheduler ── per-model worker + bounded queue, lazy load, idle unload, LRU memory budget
                      │
                      ▼
                 RunnerSelector ── walks manifest "accelerators" ──▶ LiteRtRunnerFactory (per build flavor)
                                       litert2: CompiledModelRunner (GPU/NPU/CPU, float32) + InterpreterRunner (XNNPACK)
                                       nnapi:   InterpreterRunner + NNAPI delegate (npu), XNNPACK (cpu)
                 ModelRegistry ── models/<id>/manifest.json, PackageVerifier (SHA-256), SignatureVerifier (Ed25519)

 node mode:  hub (home server, wss://…/v1/nodes/connect) ◀──outbound WebSocket── HubLink ──▶ GatewayApi.hubRun ──▶ ModelScheduler
             (no API port with "listen": false; same-device IPC keeps working)
 direct:     LAN client ──HTTPS :9443, Ticket──▶ direct listener (own EC cert) ──▶ GatewayApi.handleDirect ──▶ ModelScheduler
             (tickets from the hub's POST /v1/route, verified offline; usage reported over the WebSocket)
```

| Package | Role |
|---|---|
| `dev.kinherd.app` | Android glue: `GatewayService` (foreground service, network binding, wake lock, TLS), `LocalGatewayService` (Binder IPC), `CoreHolder` (the one shared core), `GatewayCore` (wiring), `GatewayServer`, `GatewayNsd` (mDNS), `MainActivity`, `BootReceiver`, `GatewayPrefs`, `GatewayLog` |
| `…model` | Manifest parsing/validation, registry, verifiers, MVP migration |
| `…runtime` | `ModelRunner` and the LiteRT runners, preprocessing geometry, pixel packing, post-processing |
| `…sched` | `ModelScheduler`: queues, loading, memory budget |
| `…api` | Transport-independent HTTP API and error schema |
| `…security` | Tokens and scopes, rate limiter, LAN address policy |
| `…config` | `gateway.conf` validation |
| `…metrics`, `…audit` | Prometheus metrics, JSONL audit log |
| `…lifecycle` | Pure policies: which network to bind to, when to hold the wake lock |
| `…node` | Node side of the WebSocket hub link: `HubLink` (connect, hello / heartbeat / jobs / results, backoff, network pause), `NodeProtocol` (frames), `Backoff`, `BenchmarkTracker`, `OkHttpConnector` (TLS: system trust or `certSha256` pin), `HubEndpoint` (see [docs/NODE_PROTOCOL.md](docs/NODE_PROTOCOL.md)) |
| `…direct` | Direct connections ([docs/DIRECT.md](docs/DIRECT.md)): `TicketVerifier` (Ed25519 tickets, replay cache), `DirectUsage` (batched, persisted `directUsage` frames), `DirectIdentity` / `SelfSignedCert` (the listener's EC certificate), `DirectNode` (advertisement) |
| `…peer` | Node config, node directory (configured + registered), node-side `NodeRegistrar`, pinned-HTTPS transport bound to the LAN network, discovered (untrusted) gateways |
| `:client` module | Android library for apps: nearest-path `GatewayClient` (IPC → direct → relay → fallback), see [client/README.md](client/README.md) |

Everything outside the Android glue is plain Java and covered by JVM unit tests (see *Build variants*).
How an app adopts the client library: [docs/INTEGRATION.md](docs/INTEGRATION.md).

## API (v1)

Every request must come from a private LAN address. Everything except `/livez` needs `Authorization: Bearer <token>`.
This is the **hub** API. A model node serves only `/livez`, `/health`, `/metrics` and the `/v1/models` endpoints, and
only to its hub (see *Hub and model nodes*).

| Method | Path | Body | Response |
|---|---|---|---|
| GET | `/livez` | none | `{"ok":true}` (no token) |
| GET | `/health` | none | `{"ok","name","version","models":{"installed","loaded","rejected"},"queue","served","model","backend"}` |
| GET | `/metrics` | none | Prometheus text format |
| GET | `/v1/models` | none | `{"models":[{"id","version","name","task","state","backend","input","output","memoryMB","queue","runs","failures","location","error"?}],"rejected":[{"dir","error"}],"servedBy"}` |
| GET | `/v1/models/{id}` | none | one model, as above |
| POST | `/v1/models/{id}/run` | image bytes (JPEG/PNG/WebP/HEIF), ≤ `maxBodyMB` | `{"model":{"id","version"},"output":{"embedding":[…]}` or `{"labels":[{"label","score"}]}`, `"ms","backend","servedBy","via"?,"timings"}` |
| POST | `/v1/embed` | image bytes | alias for the default (local) embedding model; same as above plus legacy `"dim"` and `"embedding"` |
| GET | `/v1/nodes` | none | `{"nodes":[{"name","url","certSha256","source":"config"\|"registered","reachable","models":[ids],"modelDetails":[…],"lastPollSecondsAgo","lastSeenSecondsAgo","error","label"?,"version"?,"capacity"?}],"discovered":[{"name","kind":"hub"\|"node","host","port","version","certSha256","configured":false}],"servedBy"}` |
| POST | `/v1/nodes/refresh` | none | polls every configured node now, then answers like `GET /v1/nodes` |
| POST | `/v1/nodes/register` | JSON, ≤ 64 KB (node tokens only) | a node's heartbeat, see *Hub and model nodes*; `{"ok":true,"hub","node","ttlSeconds":90,"intervalSeconds":30}` |
| GET / POST | `/v1/peers`, `/v1/peers/refresh` | none | legacy aliases of `/v1/nodes` and `/v1/nodes/refresh` (list key `"peers"`) |

`state` is `unloaded`, `loading`, `loaded` or `error`. `ms` covers queueing, a lazy model load and inference.
`timings` breaks one local run down in milliseconds (0.1 ms resolution): `decode` (image bytes → bitmap), `queue`
(waiting for the model's worker), `load` (first run only), `render` (crop/letterbox into the model tile), `pack`
(pixels → input tensor), `invoke` (the accelerator), `readout` (output tensor back to the app; an asynchronous
accelerator such as the LiteRT GPU finishes its work here, so read `invoke` + `readout` as the model's time),
`postprocess` (dequantise, softmax, top-K), `total` (decode to answer). Views of a two-view model are summed. Each run also logs it at debug level:
`adb logcat -s aigateway:D`. A forwarded result carries the node's `timings`.
`location` is `"local"` (installed here) or `"peer:<name>"` (forwarded to a node, see *Hub and model nodes*); `via` is present
only on forwarded results. A token only sees the models in its scope, local or remote; other models answer 404 as
if they did not exist.

Errors always look like `{"error":{"code":"busy","message":"model clip-l14-336 is busy (queue of 4 full), retry shortly"}}`:

| Status | Codes |
|---|---|
| 400 | `bad_request` (body shorter than Content-Length) |
| 401 | `unauthorized` (missing or wrong token) |
| 403 | `forbidden` (not a LAN address) |
| 404 | `not_found`, `model_not_found` |
| 403 | `forbidden` also for role violations: a client token on a model node, a node token used for anything but registering |
| 405 | `method_not_allowed` (see `Allow`) |
| 409 | `conflict` (a registering node's name is configured statically or is the hub's own name) |
| 411 / 413 / 415 | `length_required`, `payload_too_large`, `unsupported_media_type` |
| 429 | `rate_limited` (per token, `Retry-After`), `busy` (model queue full) |
| 500 | `internal`, `inference_failed` |
| 502 | `peer_unavailable` (node unreachable, wrong pin, bad answer, or it rejected the hub's token) |
| 503 | `unavailable` (model failed to load, memory budget full of busy models, no embedding model) |
| 504 | `timeout` (`requestTimeoutSeconds`, or a node did not answer in time) |
| 508 | `loop_detected` (`X-Gateway-Hop` greater than 1) |

Errors a node returns (for example `busy` with `Retry-After`) are passed through unchanged.

### curl

```sh
GW=https://192.0.2.78:8443; TOK=$(cat ~/kinherd-secrets/client.token); CRT=~/kinherd-secrets/gateway.crt
curl --cacert $CRT $GW/livez
curl --cacert $CRT -H "Authorization: Bearer $TOK" $GW/health
curl --cacert $CRT -H "Authorization: Bearer $TOK" $GW/v1/models
curl --cacert $CRT -H "Authorization: Bearer $TOK" --data-binary @photo.jpg $GW/v1/models/clip-l14-336/run
curl --cacert $CRT -H "Authorization: Bearer $TOK" --data-binary @photo.jpg $GW/v1/embed
curl --cacert $CRT -H "Authorization: Bearer $TOK" $GW/metrics
```

### Python

```sh
export GATEWAY_URL=https://hub.example:8443   # required; GATEWAY_CERT= (empty) uses the system CA store
python3 tools/gateway_client.py livez          # no token needed
python3 tools/gateway_client.py health | models | metrics
python3 tools/gateway_client.py run clip-l14-336 photo.jpg
python3 tools/gateway_client.py embed photo.jpg
python3 tools/gateway_client.py similar a.jpg b.jpg
```

## Same-device IPC

Apps on the gateway's own device skip HTTPS, tokens and JPEG. They bind the exported service
`dev.kinherd.app/.LocalGatewayService` (action `dev.kinherd.app.BIND`) and call `IGatewayService`
(`app/src/main/aidl/dev/kinherd/app/IGatewayService.aidl`):

| Method | Returns |
|---|---|
| `String listModels()` | the same JSON as `GET /v1/models` |
| `String run(String modelId, in SharedMemory pixels, int width, int height)` | the same JSON as `POST /v1/models/{id}/run`, or the `{"error":…}` object |

- **Pixels:** the raw bytes `Bitmap.copyPixelsToBuffer` writes for an ARGB_8888 bitmap (row-major, 4 bytes per
  pixel, stride `width*4`), in a `SharedMemory` of at least `width*height*4` bytes. The maximum is 4096×4096. The
  gateway copies them into a Bitmap with `copyPixelsFromBuffer`. From there it takes exactly the path of a decoded
  HTTP image (scheduler, then runner preprocessing), so the same Bitmap gives bit-identical results over IPC and
  HTTP. Over HTTP, a large photo is first down-sampled to `maxImageSide` at decode time, and JPEG is lossy. IPC
  pixels are used as sent.
- **Access:** the custom permission `dev.kinherd.app.permission.USE_GATEWAY` is `protectionLevel="signature"`.
  Only apps signed with the gateway's key get it, so clients must be built with the same signing key. The service
  enforces it at bind time and again on every call.
- **Attribution:** the caller is identified by `Binder.getCallingUid()`, then `PackageManager`. Audit lines show
  the package as `client`, `ip` `"local"` and method `IPC`. Metrics count the request like any other. Each package
  gets its own rate limit (`rateLimitPerMinute`).
- **One model copy:** `CoreHolder` reference-counts one `GatewayCore` (registry, scheduler, API) for the process.
  `GatewayService` (HTTPS) and `LocalGatewayService` share it. Binding starts the core **without** the HTTPS server,
  so IPC works with no Wi-Fi and without pressing Start. Stopping the LAN server leaves bound apps working.
- **Forwarding:** if the model is only on a node, the hub re-encodes the pixels as JPEG (quality 95) and
  forwards them, as for HTTP.

## Client library

`:client` (`dev.kinherd.client`, Java, minSdk 30, AAR) wraps all of this for Android apps. For each
`run(modelId, bitmap)` it picks the nearest working path:

1. the same-device gateway over IPC, after checking the installed app is genuine (signer pin, permission
   declaration);
2. **direct**: on Wi-Fi / Ethernet, `POST <hub>/v1/route` returns nearby model nodes with single-use tickets; the
   client sends the JPEG straight to the node (300 ms connect timeout, TLS pinned to the node certificate's SHA-256
   that the hub reported) and falls through to the relay on any failure (see *Direct connections*);
3. **relay**: the hub over HTTPS (JPEG at quality 95): a hub with a public certificate (`addHub(url, token)`, system trust
   store), or a LAN gateway trusting only its pinned self-signed certificate (`addHub(url, token, certPem)`; the host
   must be in its SAN);
4. the app's `Fallback`;
5. otherwise an exception listing what happened on each path.

The chosen path is cached per model. The cache is dropped on failure and on network changes.

```java
GatewayClient gw = GatewayClient.builder(context)
        .addHub("https://hub.example.com", token)          // public certificate; or addHub(lanUrl, token, certPem)
        .requireVersion("clip-l14-336", "1")
        .fallback((id, bmp) -> Result.ofEmbedding(id, "1", localModel.embed(bmp), "app"))
        .build();
Result r = gw.run("clip-l14-336", bitmap);   // off the main thread; r.path() = IPC | DIRECT | RELAY | FALLBACK
```

The full reference is in [client/README.md](client/README.md). For a step-by-step migration of an existing app, see
[docs/INTEGRATION.md](docs/INTEGRATION.md).

## Hub and model nodes

**The hub runs on a server** (usually behind a CDN or a TLS-terminating reverse proxy, public HTTPS and `wss://`
with a normal public certificate; see `server/` and [docs/SERVER.md](docs/SERVER.md)). The phone and the TV are **model nodes** that dial out to
it over a WebSocket (below). The phone-as-hub mode and HTTPS self-registration still work for a LAN-only home.

### WebSocket hub link (default node transport)

The node's config has `"hub": {"url": "wss://<hub-host>/v1/nodes/connect", "token": "<node token>"}` (a bare
`wss://host` or `https://host` gets `/v1/nodes/connect`; optional `"certSha256"` pins a self-hosted hub's
certificate, otherwise the system trust store applies). The node connects **out** with
`Authorization: Bearer <node token>`, says `hello` (models, device: manufacturer, model, SoC, OS, RAM,
accelerators), gets `welcome` (hub name, heartbeat interval), sends a `heartbeat` (models, queue) every
`heartbeatSec`, and answers each `run` job with a `result`. Frames and rules: [docs/NODE_PROTOCOL.md](docs/NODE_PROTOCOL.md).

- **No API port:** `"listen"` defaults to false for a websocket node, so the API server does not run (no keystore
  needed, no port conflicts on the TV) and the node works behind NAT and on **mobile data**. Only the ticket-only
  direct listener (port 9443, Wi-Fi / Ethernet only, `"direct": false` to turn off) is open. Set `"listen": true` to also
  serve the LAN (for example for `"hub": true` tokens).
- **Jobs** take the normal run path (`GatewayApi.hubRun`): body limit, decode, the model's queue (429 `busy` when
  full), load failures (503), timeouts, metrics and the audit log (client = hub name, ip `hub-link`, method `WS`).
  Several jobs run at once, up to `models × (queueSize + 1)` (and the welcome's `maxInFlight`); more get 429 at once.
- **Reconnect:** exponential backoff with jitter (1 s → 60 s), reset by each welcome. The service watches the default
  network (`ConnectivityManager` default-network callback): no network pauses the link, a new or returning network
  (Wi-Fi ↔ mobile data) reconnects at once. A rejected token (401/403) and hub close codes 4400/4409/4429 retry every
  30–60 s. After a reboot or app update the node reconnects when the service restarts (it remembers Start/Stop).
- **Benchmarks:** after a model's first loads (5 runs on its backend) the node sends p50/p95 of its recent runner
  times with status `works` (first-choice accelerator), `tweaks` (fell back; notes say why) or `fails` (load error
  in notes); at most every 6 h per model, and on the hub's request.
- **Same-device apps keep IPC:** on the phone, `LocalGatewayService` still serves signed apps on the same device
  over Binder with the phone's own models (no forwarding; nodes never route).
- **Status screen:** "hub link (websocket): connecting / connected to <hub> / backoff N s / no network", the hub URL
  and name, jobs served (failed, refused busy) and the last error.

### Direct connections

Relaying every image through the hub (CDN, reverse proxy, the node's WebSocket) is pure latency when the app and
the node share a LAN. A paired websocket node therefore also runs a **direct listener** (`"direct": true` by default,
`"directPort": 9443`): HTTPS on its Wi-Fi / Ethernet IPv4 only (never mobile data), with its own EC P-256 self-signed
certificate (`direct.p12` in app-internal storage, CN = node name, SAN = LAN IP, re-made when the address changes).

- **Accepts only** `POST /v1/models/{id}/run` with `Authorization: Ticket <ticket>` (same limits, decode, queue and
  timings as any run) and `GET /livez`. Everything else is 404; API tokens are never accepted (401 `invalid_ticket`).
- **Tickets** are issued by the hub (`POST /v1/route`): Ed25519-signed, ~60 s, bound to one node, model and version,
  single-use. The node trusts only ticket keys from its authenticated, pinned hub link (`welcome`, `tickets` frame),
  allows ±30 s clock skew and remembers each used `jti` until it expires (a full cache refuses new tickets with 503
  `too_many_outstanding_tickets`, it never forgets a live one).
- **Advertisement:** hello and heartbeat carry `"direct": {"endpoints": ["https://<ip>:9443"], "certSha256", "subnets"}`
  (`{}` withdraws it); the hub gives clients the pin, so nothing is configured in the app.
- **Usage:** each ticketed run goes back to the hub in `directUsage` frames (50 items or every 10 s, persisted until
  sent), so audit, usage and quotas stay on the hub.
- **Firewall:** clients must reach the node's port 9443/tcp. Devices on different VLANs need a router rule for it, or
  they simply use the relay (the client falls back within 300 ms and skips direct for a minute).

Ticket format, route API, test vectors and threat model: [docs/DIRECT.md](docs/DIRECT.md).

### Pairing and recipes (node side)

A node no longer needs a hand-written `gateway.conf`: **Pair with hub** in the app (QR scan on the phone, hub URL +
code with the remote on the TV, or an empty code for the hub's device authorization), or a `pairing-request.json`
pushed over adb (`kinherd device add`), redeems a one-time code at `POST /v1/nodes/pair`. The node token goes into the
Android Keystore (never into `gateway.conf`), the config becomes a websocket node, and the gateway restarts and
connects. Payload: `{"v":1,"hub","code","publishers":["<keyId>"],"hubCertSha256"?}`.

- **Trust:** publisher keys offered by the hub are trusted only when their keyId is listed in the payload
  (`publishers`), or after the user confirms the fingerprint on screen. The node is **pinned** to the hub it paired
  with (and its certificate, when `hubCertSha256` was given): re-pairing elsewhere, a weaker certificate, a pairing
  answer pointing to another host, or an edited `hub.url` are refused until **Reset pairing**.
- **Intent / adb:** the exported `pair` intent extra and provisioning files ask for confirmation on devices with a
  screen; headless devices (`"headless": true`, or no display) accept only the provisioning file (API 30+) or
  device authorization (user code in the notification, `gateway.log`, logcat `aigw-pair`, `pairing-status.json`).
- **Pending:** a node waiting for an admin's approval shows *waiting for approval on the hub*.
- **Recipes:** the hub pushes signed device recipes; the node re-matches them, lists them (models, prerequisites,
  known issues, last outcome) with **Apply recipe** buttons, and with `"autoApplyRecipes": true` applies each new
  version once: signature → flavor → packages (downloaded and verified into app-internal storage) → tweaks →
  `node.config` merge → reload → 10-run benchmark → `benchmark` + `recipeStatus` frames.
- **Revocation lists:** a publisher-signed list switches a package or recipe off on the hub and every node at once;
  a node without a fresh list stops serving other owners ([docs/REVOCATION.md](docs/REVOCATION.md)).

Node side in detail: [docs/INTEGRATION.md](docs/INTEGRATION.md) §7; hub side: [docs/PAIRING.md](docs/PAIRING.md),
[docs/RECIPES.md](docs/RECIPES.md).

### LAN roles and HTTPS self-registration

**Roles** (`"role"` in gateway.conf). The **hub** (default) is the one gateway clients talk to; it runs on the phone
today and could later run on a Pi, mini PC, Mac or edge box. Every other device is a **model node**: it serves its
models to the hub only. Clients never talk to nodes, and the hub's address is the only thing a client or a node
needs to know.

| | Hub (`"role": "hub"`) | Model node (`"role": "node"`) |
|---|---|---|
| Accepts | client tokens; node tokens (`"node": true`) only for `POST /v1/nodes/register` | only the hub: tokens marked `"hub": true`, or the hub's callback token (below) |
| Endpoints | everything in *API* | `/livez`, `/health`, `/metrics`, `GET /v1/models`, `GET /v1/models/{id}`, `POST /v1/models/{id}/run` |
| Routing | to configured (`"nodes"`) and registered nodes | none |
| `/v1/embed`, `/v1/nodes` | yes | no (404) |
| Same-device IPC | yes (local models, and forwarded) | yes (its own models only) |
| mDNS | advertises `_aigateway._tcp`, browses `_aigateway._tcp` and `_aigateway-node._tcp` | advertises `_aigateway-node._tcp`, browses nothing |
| Status screen | "Hub (clients connect here)", nodes up/down | "Node of <hub>", registration or hub-link state |

**Self-registration over HTTPS** (`"hub": {…, "transport": "https"}`, for hubs that cannot take WebSockets; the
node must listen, since the hub calls it back). The node's config has `"hub": {"url","token","certSha256","transport": "https"}`: the hub's address,
a node token the hub issued (`{"client": "tv", "node": true}` in the hub's tokens) and the hub's certificate pin. At
start-up and every 30 s the node sends `POST /v1/nodes/register` over HTTPS pinned to the hub:

```json
{"name": "Living Room TV", "url": "https://192.0.2.2:9443", "certSha256": "<node cert>", "callbackToken": "<64 hex>",
 "models": [{"id","version","task","backend",…}], "capacity": {"memoryBudgetMB","memoryUsedMB","queueSize","cpus"}, "version": "0.2-nnapi"}
```

- The hub names the node after the **node token's client name** (`tv`), so a node can only (re)register itself; the
  reported `name` is shown as `label`. The `url` host must be the address the request comes from. The hub pins the
  reported certificate for all calls to the node.
- **Hub → node credentials:** the node makes a random 256-bit `callbackToken` at every start (memory only, never on
  disk or in logs) and sends it only in this pinned, authenticated call; the hub calls the node with it. So the node
  needs no token for the hub in its config, and nothing has to be copied from hub to node except the node token.
  After a node restart the next heartbeat (≤ 30 s) updates it.
- A node without a heartbeat for 90 s is dropped from routing and from `GET /v1/nodes`; the next heartbeat brings it
  back. A name that is also configured statically is refused (409). At most 32 registered nodes.

**Static nodes (alternative).** `"nodes": [{"name","url","token","certSha256"}]` (legacy key `"peers"`, still
accepted; not both). `token` must be a `"hub": true` token on that node. The hub polls each one's `GET /v1/models`
every 60 s. Configured nodes come first in routing order, then registered ones.

The hub forwards requests for models it does not have to the node that has them:

```
                    POST /v1/models/yolo/run                   POST /v1/models/yolo/run
  Mac / app  ──────── Bearer <mac token> ────────▶  phone  ──── Bearer <callback token> ────▶  TV
  (client)                                        hub             X-Gateway-Hop: 1              node "tv"
                                                  has: clip        pinned certSha256           has: yolo, pets
             ◀── {"servedBy":"tv","via":"pixel-7-pro",…} ──    ◀──── {"servedBy":"tv",…} ─────

  every 30 s: TV ── POST /v1/nodes/register (Bearer <tv node token>, pinned to the phone) ──▶ phone
  (static nodes instead: every 60 s phone ── GET /v1/models, X-Gateway-Hop: 1 ──▶ TV, local models only)
```

- **Pinning:** `certSha256` pins a node's certificate (SHA-256 of its DER), and nothing else is trusted for it.
- **Egress:** hub → node and node → hub requests are bound to the Wi-Fi or Ethernet `Network` the gateway serves on
  (`Network.openConnection`), never the default route (mobile data, a VPN).
- **Polling (static nodes):** each node's `GET /v1/models` is fetched every 60 s, at start-up, on `POST /v1/nodes/refresh`, and
  on demand (at most every 10 s) when a client asks for a model nobody is known to have. A listing older than
  3 minutes or from a failed poll is ignored.
- **Routing:** a model installed locally is always served locally. Otherwise the first node (configured ones in config order, then registered ones),
  that lists it gets the request. The body is forwarded unchanged. The answer comes back with `servedBy` set to the
  node's name and `"via"` set to the hub's name. `GET /v1/models` lists node models with
  `"location":"peer:<name>"`.
- **Loop prevention:** forwarded requests and polls carry `X-Gateway-Hop: 1`. A gateway never forwards a request
  that already carries a hop, and answers a poll with its installed models only. A hop above 1 answers
  `508 loop_detected`. (Nodes never route at all; even two hubs listing each other cannot loop.)
- **Security:** the client's token and scopes are checked on the first gateway as usual. An out-of-scope remote
  model is a 404. The hop authenticates with the hub's token for that node (static `"hub": true` token or the callback token), so
  the node audits it as that client (e.g. `phone-hub` or `hub`) and applies that token's scope and rate limit. A
  node answering 401 or 403 becomes `502` for the
  client.
- **Failures:** an unreachable node or a wrong pin answers `502 peer_unavailable`, and a timeout answers
  `504 timeout`. The node is dropped from routing until its next successful poll or heartbeat. If a node says the
  model is gone, that model is forgotten for that node.
- **Observability:** forwarded requests are audited with `"peer":"<name>"`, the status and `ms`. Metrics add
  `aigateway_forwarded_requests_total{peer,model,status}` and `aigateway_forwarded_seconds_total{peer,model}`. The
  status screen shows each node as up or down (configured or registered), with its models and last error.

### Discovery (mDNS)

While listening, a hub advertises `_aigateway._tcp` and a node `_aigateway-node._tcp`, with TXT `name`, `version`
and `certSha256`. The hub browses for both. Gateways that are found but neither configured nor registered appear on
the status screen and in `GET /v1/nodes` under `"discovered"` (`"kind": "hub"` or `"node"`). They are **never**
trusted or routed to automatically: give the node a node token (self-registration) or copy its `certSha256` into a
`"nodes"` entry after checking it on that device's status screen.

## Security model

- **TLS only.** The certificate is self-signed and clients pin `~/kinherd-secrets/gateway.crt`. It is bound to the
  gateway's IP, so give the device a DHCP reservation.
- **Tokens:** one per client, at least 32 printable characters, kept in `gateway.conf` on the device and never in
  the APK. Only SHA-256 digests are held in memory, compared in constant time with no early exit. A token can be
  limited to some models and given its own rate limit. Short or malformed tokens are ignored, and the warning never
  echoes the token.
- **LAN only:** the server binds to the private IPv4 address of Ethernet or Wi-Fi (Ethernet preferred) and pauses
  when neither is up. It never listens on mobile data, and it rejects clients that are not RFC 1918, link-local,
  loopback or IPv6 ULA addresses.
- **Limits:** per-token rate limit, maximum body size, decoded images down-sampled to `maxImageSide`, and one worker
  per model with a bounded queue (a full queue answers 429 rather than piling up).
- **Model integrity:** every package's SHA-256 is checked before it is served (cached in `.verified`). Unknown
  manifest fields are rejected. Packages from the hub need a valid signature by a trusted publisher key; a package
  copied onto the device by hand may be unsigned unless `requireSignature` is set.
- **Logs:** `audit.jsonl` records who called what (time, client, ip, method, endpoint, model, status, ms, bytes).
  Neither log ever contains tokens or image data.
- **Power:** the partial wake lock is held only on external power (devices without a battery, such as TVs, always
  count) or with `"keepAwake": true`. On battery the phone may doze and answers whenever it is awake.
- **Hub and nodes:** clients only reach the hub; nodes accept only the hub (hub tokens or the per-start callback
  token) and node tokens can only register. Hub ↔ node traffic uses pinned certificates only and is bound to the LAN
  network. At most one hop is allowed. Gateways found over mDNS are informational only.
- **WebSocket hub link:** outbound only; TLS with the system trust store and host-name verification (or a
  `certSha256` pin for a self-hosted hub; redirects are not followed). The node token lives only in `gateway.conf`
  and is never logged or shown. With `"listen": false` the node's API port is closed; only the direct port below
  stays open, unless `"direct": false`. The hub can only run installed models through the same limits as any client,
  and the node never forwards.
- **Direct connections:** the node's direct port accepts only hub-signed, single-use tickets for its own models
  (never API tokens) and only from private addresses; clients pin the node certificate's SHA-256 that the hub
  reported. See [docs/DIRECT.md](docs/DIRECT.md) §6.
- **Same-device IPC:** guarded by a signature permission. The client library also verifies the gateway app's
  signing certificate before binding, against package-name squatting.
- Recommended router rule: allow only known clients to reach the gateway's port.

## Config reference (`gateway.conf`)

```json
{
  "name": "pixel-7-pro",
  "port": 8443,
  "keystore_password": "…",
  "tokens": {
    "<64 hex chars>": "mac",
    "<64 hex chars>": {"client": "homeassistant", "models": ["clip-l14-336"], "ratePerMinute": 30}
  },
  "memoryBudgetMB": 1500,
  "idleUnloadMinutes": 10
}
```

Hub (the phone), with the TV registering itself, or listed statically:

```json
{
  "name": "pixel-7-pro", "role": "hub", "port": 8443, "keystore_password": "…",
  "tokens": {
    "<64 hex>": "mac",
    "<64 hex, ~/kinherd-secrets/tv-node.token>": {"client": "tv", "node": true}
  },
  "_static_alternative": "\"nodes\": [{\"name\": \"tv\", \"url\": \"https://192.0.2.2:9443\", \"token\": \"<a hub token on the TV>\", \"certSha256\": \"<tv.crt.sha256>\"}]"
}
```

Model nodes of the home-server hub (WebSocket, outbound only, no keystore or port needed). The phone:

```json
{
  "name": "pixel-7-pro", "role": "node",
  "hub": {"url": "wss://<hub-host>/v1/nodes/connect", "token": "<node token the hub issued for the phone>"},
  "memoryBudgetMB": 1500, "queueSize": 4, "keepAwake": true
}
```

The TV (32-bit, `nnapi` flavor; no inbound port, so no more port conflicts):

```json
{
  "name": "living-room-tv", "role": "node",
  "hub": {"url": "wss://<hub-host>/v1/nodes/connect", "token": "<node token the hub issued for the TV>"},
  "memoryBudgetMB": 300, "queueSize": 2
}
```

Model node (the TV) of a LAN hub on the phone, self-registering over HTTPS:

```json
{
  "name": "Living Room TV", "role": "node", "port": 9443, "keystore_password": "…",
  "hub": {"url": "https://192.0.2.78:8443", "token": "<the same tv-node token>", "certSha256": "<gateway.crt.sha256 of the phone>",
          "transport": "https"},
  "memoryBudgetMB": 300
}
```

| Key | Default | Range / meaning |
|---|---|---|
| `name` | device model (`Build.MODEL`) | Gateway name, returned as `servedBy` (and `via` when forwarding), advertised over mDNS (≤ 64 chars) |
| `port` | 8443 | 1024–65535 |
| `keystore_password` | required when listening | Password of `gateway.p12` |
| `listen` | true; false for a websocket node | Run the inbound HTTPS server. `false` only for `"role": "node"` with a websocket `hub` (jobs then arrive over the hub link only; `tokens` are ignored) |
| `role` | `"hub"` | `"hub"` or `"node"` (see *Hub and model nodes*) |
| `tokens` | required (a node with `hub` may omit it) | `"<token>": "<client>"` (all models) or `{"client", "models": ["*"] or [ids], "ratePerMinute", "hub", "node"}`. `"hub": true`: on a node, the hub's token (give it a high `ratePerMinute`; the hub carries every client). `"node": true`: on a hub, lets node `<client>` register. On a node, tokens without `"hub": true` are refused |
| `hub` | none | Node only: `{"url", "token": "<node token the hub issued>" (omit when paired: the Keystore holds it), "certSha256"?, "transport"?}`. `"transport": "websocket"` (default): `url` is `wss://<host>[:port][/path]` (or `https://<host>`; default path `/v1/nodes/connect`), `certSha256` optional (pin; default system trust). `"transport": "https"`: `url` is `https://<hub>:<port>`, `certSha256` required; the node registers there every 30 s |
| `rateLimitPerMinute` | 120 | Default per-token limit |
| `queueSize` | 4 | Waiting requests per model (1–64) |
| `idleUnloadMinutes` | 10 | Unload a model after this long unused; 0 = never |
| `memoryBudgetMB` | 1500 | Sum of loaded models' `memoryMB`; least-recently-used idle models are unloaded to fit |
| `maxBodyMB` | 10 | Maximum request body (1–50) |
| `maxImageSide` | 1024 | Decoded images are down-sampled below this long side |
| `requestTimeoutSeconds` | 60 | Per-inference wait before 504 |
| `keepAwake` | false | Hold the wake lock even on battery |
| `requireSignature` | false | Reject packages not signed by a `trustedPublishers` key. Packages signed by a trusted key are always verified; packages from the hub always need a valid signature |
| `trustedPublishers` | none | `[{"keyId": "<16 hex>", "publicKey": "<base64 of 32 bytes>"}]`: Ed25519 keys recipes and model packages must be signed with. `keyId` must equal the first 16 hex of SHA-256 of the key |
| `autoApplyRecipes` | false | Apply matching hub recipes without a tap, once per recipe version. The owner's choice (Settings in the app); pairing never turns it on, a re-pairing keeps it, and only a provisioning file that asks for it sets it true |
| `direct` | true for a websocket-linked node, else false | Serve ticketed runs from LAN clients on the node's own HTTPS port (see *Direct connections*); only with a websocket `hub` link |
| `directPort` | 9443 | 1024–65535, must differ from `port` when listening (8443 clashes with Google Cast on TVs) |
| `chatEngine` | false | the app's **Settings → Chat engine** switch; phone build (litert2) only: load chat (GGUF) packages on the in-app llama.cpp engine and start the on-device chat endpoint on 127.0.0.1 ([docs/LLM.md](docs/LLM.md#android-phones-litert2-flavor)); the owner sets it here, a recipe cannot |
| `chatEndpointPort` | 8089 | port of that endpoint, on 127.0.0.1 only |
| `headless` | false | No screen: pairing only by provisioning file or device authorization (also assumed when the device has no display) |
| `defaultEmbeddingModel` | first embedding model | Model behind `/v1/embed` |
| `auditMaxMB` | 5 | `audit.jsonl` size before it rotates to `audit.jsonl.1` |
| `nodes` (legacy `peers`) | none | Hub only: static model nodes, in priority order: `{"name"` (`[A-Za-z0-9._-]{1,64}`, unique, not this gateway's own name), `"url"` (`https://<host>:<port>`, no path), `"token"` (≥ 32 printable chars, a `"hub": true` token on the node), `"certSha256"` (64 hex, colons allowed)`}` |

Keys starting with `_` are treated as comments. Unknown keys and ignored tokens show as notes on the status
screen and in `gateway.log`; fatal problems (bad JSON, out-of-range values, no usable token) stop the gateway with
a status message that names the key.

## Operations

Files on the device (`/sdcard/Android/data/dev.kinherd.app/files/`):

| File | Purpose |
|---|---|
| `gateway.conf` | Config, above |
| `gateway.p12` | TLS key and certificate |
| `models/<id>/` | Model packages (`manifest.json`, model, labels) |
| `gateway.log` (+ `.1`) | Text event log: start-up notes, model load/unload, binding |
| `audit.jsonl` (+ `.1`) | Per-request audit log |

App-internal storage (not reachable over adb without root) holds `direct/direct.p12` (+ `.pw`, the direct
listener's key and certificate) and `direct-usage.json` (direct usage not yet reported to the hub).

- **Start and stop:** use the app's buttons. The gateway restarts after a reboot or app update only if it was
  running (it remembers the last Start/Stop). Android restarts it if it is killed (`START_STICKY`).
- **Status screen:** listening address, name, memory budget, and for each model its state, backend, requests,
  runs, failures and queue, plus start-up notes (rejected packages, config warnings, migration).
- **Install or update a model:** copy `models/<id>/` (see docs/MODEL_PACKAGE.md), then Stop and Start.
  `GET /v1/models` lists rejected packages with the reason.
- **Add a client:**
  ```sh
  TOK=$(openssl rand -hex 32); echo "$TOK" > ~/kinherd-secrets/<name>.token
  # add "<TOK>": "<name>" (or the scoped object form) to "tokens" in ~/kinherd-secrets/gateway.conf, then:
  adb push ~/kinherd-secrets/gateway.conf /sdcard/Android/data/dev.kinherd.app/files/   # then Stop + Start
  ```
- **Add a model node of the home-server hub (WebSocket):** create a node token on the hub (see `server/`), put it in
  the node's `"hub"` block with `"url": "wss://<hub-host>/v1/nodes/connect"` (examples in *Config reference*), push
  the config, Stop and Start. The status screen shows "hub link (websocket): connected to <hub>" within seconds; the
  log has `hub link: …` lines. On a phone on battery, set `"keepAwake": true` (or exempt the app from battery
  optimisation) so doze does not cut the socket.
  ```sh
  adb push ~/kinherd-secrets/phone-node.conf /sdcard/Android/data/dev.kinherd.app/files/gateway.conf   # then Stop + Start
  ```
- **Add a model node (self-registering over HTTPS, LAN hub):** make a node token, add it to the **hub's** tokens as
  `{"client": "<node name>", "node": true}`, and give the node a config with `"role": "node"` and a `"hub"` block
  (the hub's URL, that token, the hub's certificate pin, `"transport": "https"`). Push both configs, Stop and Start both. Within 30 s the
  node shows "Node of <hub>, registered as <name>" and `curl … $GW/v1/nodes` lists it with `"source":"registered"`.
  ```sh
  TOK=$(openssl rand -hex 32); echo "$TOK" > ~/kinherd-secrets/tv-node.token
  openssl x509 -in ~/kinherd-secrets/gateway.crt -outform DER | shasum -a 256   # hub pin → the node's hub.certSha256
  ```
- **Add a static node** (alternative): on the node, add a `{"client": "phone-hub", "hub": true}` token. Put it in the
  hub's `"nodes"` with the node's certificate fingerprint
  (`openssl x509 -in ~/kinherd-secrets/tv.crt -outform DER | shasum -a 256`, also on `GET /v1/nodes` `"discovered"`).
- **Monitoring:** scrape `/metrics` with a bearer token. It exposes `aigateway_requests_total{model,status}`,
  `aigateway_request_duration_seconds{model}` (histogram), `aigateway_queue_depth{model}`,
  `aigateway_model_loaded{model}`, `aigateway_models_loaded` and `aigateway_memory_budget_{used_,}megabytes`.
  Use `/livez` for a token-less liveness probe.
- **Build:** see *Build variants* below (AGP 9.5, compileSdk 36, minSdk 30).

## Build variants

The `runtime` flavor dimension picks the inference runtime. Both flavors share all core code, keep the applicationId
`dev.kinherd.app` (install one per device) and ship armeabi-v7a + arm64-v8a native libraries. Debug builds are
`dev.kinherd.app.debug` (own data and USE_GATEWAY permission), so a debug APK installs next to the release app; the
client library binds the release app only. adb commands for a debug build use that id and full class names, e.g.
`am start -n dev.kinherd.app.debug/dev.kinherd.app.MainActivity` and `/sdcard/Android/data/dev.kinherd.app.debug/files/`
(`-PdebugSameAppId=true` builds a debug APK that keeps `dev.kinherd.app`).

| Flavor | For | Runtime | Accelerators | Build | APK |
|---|---|---|---|---|---|
| `litert2` (default) | phone (Pixel) | LiteRT 2.3.2: CompiledModel GPU/NPU/CPU + classic Interpreter (XNNPACK) for uint8 | `gpu`, `npu` (float), `cpu` | `./gradlew assembleLitert2Debug` | `app/build/outputs/apk/litert2/debug/app-litert2-debug.apk` (~19.5 MB), version `0.2-litert2` |
| `nnapi` | TV (32-bit, NNAPI NPU) | LiteRT 1.4.2 classic Interpreter + `NnApiDelegate` | `npu` (NNAPI), `cpu` | `./gradlew assembleNnapiDebug` | `app/build/outputs/apk/nnapi/debug/app-nnapi-debug.apk` (~7.7 MB), version `0.2-nnapi` |

NNAPI note: delegated models are loaded from a mapped buffer, not by path. Given a path, TFLite passes the model
file's descriptor to the vendor NN HAL, which SELinux may not let read app files on external storage (the TCL TV's
`mtk_hal_neuralnetworks` is denied `fuse` reads); NNAPI then silently runs the model on its in-process CPU reference
path (~9 s instead of ~22 ms per EfficientNet-Lite4 image). If `timings.invoke` is far above `benchmark_model`,
look for `avc: denied` lines naming the model file in `adb logcat -b all`.

Both flavors also bundle OkHttp 5.4.0 (pure JVM, so it runs on the 32-bit TV too; with Kotlin stdlib and Okio it
adds about 1.5 MB) for the node's WebSocket hub link. OkHttp 5.5 needs compileSdk 37, hence 5.4.0 for now.

Flavor code lives in `app/src/litert2/java` and `app/src/nnapi/java` (each provides `LiteRtRunnerFactory`; the
nnapi flavor adds the `NnApiHook` delegate for the shared `InterpreterRunner`). Tests:
`./gradlew testLitert2DebugUnitTest testNnapiDebugUnitTest`.

The client library is the `:client` module (no flavors): `./gradlew :client:assembleRelease :client:testDebugUnitTest`
produces `client/build/outputs/aar/client-release.aar`.

Builds use the checked-in Gradle wrapper (`./gradlew`, Gradle 9.9.0, distribution checksum pinned in
`gradle/wrapper/gradle-wrapper.properties`); no system Gradle is needed, only a JDK 17 or newer.

## CI

GitHub Actions workflows live in `.github/workflows/`. They start running once the repository has a GitHub remote;
until then they are only configuration. Each workflow runs on pushes to `main` and on pull requests that touch its
area (plus its own workflow file):

| Workflow | Area | What runs |
|---|---|---|
| `hub` | `server/` | `go vet`, `go test -race ./...`, govulncheck (also weekly) |
| `node-linux` | `node-linux/` | `make vet`, `go test -race ./...`, `make amd64 arm64` (binaries kept as an artifact), govulncheck (also weekly) |
| `mqtt-bridge` | `mqtt-bridge/` | gofmt, `go vet`, `go test -race ./...` (in-process MQTT broker), linux amd64/arm64 builds, govulncheck (also weekly) |
| `android` | `app/`, `client/`, `bc-ed25519/`, Gradle files | wrapper validation, `:client:test`, unit tests and debug APKs for both flavors (APKs kept as an artifact) |
| `website` | `website/` | `pnpm install --frozen-lockfile`, `pnpm run verify` (astro check, vitest, build, link check, Playwright) |
| `node-linux-e2e` | — | `node-linux/test/e2e.sh` (hub + node containers); nightly and on demand, skipped while `models/` is not in the repository |

Go versions come from each `go.mod`. Actions are pinned by commit SHA. `renovate.json` configures Renovate (weekly,
grouped minor/patch PRs per ecosystem, digest pinning, no automerge) for when the Renovate app is enabled on the remote.
