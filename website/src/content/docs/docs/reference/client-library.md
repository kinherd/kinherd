---
title: "Client library (Android)"
description: "Run a model from an Android app: on the same phone, on a device nearby, through the hub, or with your own code."
---

<!-- Imported from client/README.md by pnpm sync:docs. Edit the source. -->

An Android library (`:client`, Java, minSdk 30, namespace `dev.kinherd.client`) that runs a model on the **nearest**
device and falls back to the app's own code when there is none. It is not in a package repository; build the AAR with
`./gradlew :client:assembleRelease` (`client/build/outputs/aar/client-release.aar`). The step-by-step way for an app
that already has a model of its own is in [docs/INTEGRATION.md](https://github.com/kinherd/kinherd/blob/main/docs/INTEGRATION.md).

*Gateway*, here and in the class names, is the Kinherd app on one Android device. The *hub* is the program your app has
a key for.

## Path selection

For each `run(modelId, bitmap)`:

1. **Same device (IPC)**: the gateway app (`dev.kinherd.app`) is installed and **verified genuine** (see below),
   this app holds `dev.kinherd.app.permission.USE_GATEWAY`, and the gateway lists the model (with the required
   version, if set).
   The pixels go over Binder in shared memory as raw ARGB_8888, so nothing is lost to JPEG.
2. **Direct** (`Path.DIRECT`, on by default): on Wi-Fi / Ethernet the client asks the hub where to go
   (`POST <hub>/v1/route` with the model, the required version and its own LAN addresses and prefixes) and gets
   nearby model nodes, each with a node URL, the node certificate's `certSha256` and a short-lived **ticket**. It calls
   `POST <node>/v1/models/<id>/run` with `Authorization: Ticket <ticket>`, a 300 ms connect timeout and TLS that
   trusts only the certificate with that SHA-256 (no CA, no host-name check: the pin, which came over the
   authenticated hub connection, is the identity). A node that cannot be reached, shows another certificate or answers
   with an error leads to the next candidate, then to the relay. See [docs/DIRECT.md](https://github.com/kinherd/kinherd/blob/main/docs/DIRECT.md).
3. **Relay** (`Path.RELAY`): the hub (`addHub`; further `addLan` hubs are tried in order as fail-over), over HTTPS with its native API
   (`GET /v1/models`, `POST /v1/models/{id}/run`), body JPEG at quality 95:
   - `addHub("https://<hub-host>", token)`: a hub with a **public** certificate. The system trust store and normal
     host-name verification apply; nothing is pinned. A path prefix in the URL is kept.
   - `addHub("https://<ip>:<port>", token, certPem)`: a phone that runs as a stand-alone LAN server. The client trusts
     **only** the given self-signed certificate (no system CAs). The host must be one of the certificate's subject
     alternative names.
4. **`Fallback`**: your own implementation, for example a model bundled in the app.
5. Otherwise `GatewayUnavailableException`, whose `attempts` list says what happened on each path.

**An app only knows the hub.** The hub picks the node, and on the direct path it also gives the app the node's address.
Never add a node's address yourself: nodes refuse the hub's keys.

`Result.path()` is `IPC`, `DIRECT`, `RELAY` or `FALLBACK`; `path().wire()` gives `"ipc" | "direct" | "relay" |
"fallback"`. (`Path.LAN` of earlier versions is now `RELAY`.)

## Usage

```java
GatewayClient gw = GatewayClient.builder(context)
        .addHub("https://<hub-host>", hubToken)                      // the only address an app knows
        // LAN-only alternative: .addHub("https://192.0.2.78:8443", hubToken, hubCertPem)
        .requireVersion("clip-l14-336", "1")
        .gatewaySigner("<sha-256 of the gateway's signing cert>")         // optional; default = same signer as this app
        .timeouts(3_000, 30_000)                                          // connect/bind, read/call
        .direct(true)                                                     // default; direct LAN path via hub tickets
        .directConnectTimeout(300)                                        // default, per direct candidate
        .fallback((modelId, bmp) -> Result.ofEmbedding(modelId, "1", myLocalClip.embed(bmp), "app-cpu"))
        .build();

// Off the main thread: run() and models() block.
Result r = gw.run("clip-l14-336", bitmap);
float[] v = r.embedding();          // or r.labels() for classifiers
r.modelId(); r.modelVersion(); r.backend(); r.servedBy(); r.via(); r.path(); r.gateway(); r.ms();

List<ModelInfo> all = gw.models();  // every reachable gateway, nearest first, each model once

gw.close();                          // unbind, stop watching the network
```

Keep one `GatewayClient` for the app's lifetime. It is thread-safe, and concurrent `run` calls are not serialised.
The client sends its pictures over TLS but not sealed for the node: a relayed picture is readable for the hub
([docs/E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md)).

| Situation | What happens |
|---|---|
| Gateway app missing, not genuine, or permission missing | IPC skipped (reason in logcat, tag `GatewayClient`) |
| The model is only on another device | a direct run when it is nearby, else the hub forwards it |
| Hub unreachable | 3 s connect timeout, then remembered as down for 30 s or until the network changes |
| Version differs from `requireVersion` | that device is skipped |
| Nothing works and no fallback | `GatewayUnavailableException` with one reason per path |

Embeddings are comparable on every path when model and preprocessing are the same. Measured between the gateway and a
photo app's own on-device embedder: cosine 0.996.

Errors:

- `GatewayUnavailableException` means no path worked and there is no fallback, or the fallback threw.
- `IllegalArgumentException` from `build()` means a bad URL (it must be `https`), a token shorter than 32
  characters, a bad PEM, or a certificate whose SAN does not contain the URL's host.
- `IllegalStateException` means a blocking call was made on the main thread.

## How a path is chosen

**Direct caching.** A ticket is good for the number of runs the hub grants (`"uses": N`, 100 unless the key's limits
leave fewer) within 60 s. The client keeps it per model with the node that answered and reuses it until 10 s before
`expiresAt`; any failure drops it. A ticket for one run means one route call per run. Connections to a node are pooled
(keep-alive, one pinned `SSLSocketFactory` per certificate, TLS session resumption), so repeated runs skip the TCP and
TLS handshakes. `Result.routeMs()` and `Result.callMs()` show the route and node-call times of a direct run. When the
hub offers no nearby node, or none of them is reachable, direct is skipped for that model for 5 s, then 15 s, then 60 s
on consecutive misses (a direct answer starts the ladder again: one empty answer can catch a node whose listener is
restarting), and for 10 minutes on a hub without `/v1/route` (a phone as LAN server) or with direct connections switched
off. A network change clears this. On mobile data (no RFC 1918 address) direct is not tried. Requesting several tickets
in one route call (batches) is not supported.

**Direct or relay, whichever is faster.** When both paths work, the client keeps an EWMA of the end-to-end time
of each per model and uses the faster one; the other must be at least 15 % faster to take over, and it is re-probed
every 20th call or when its last sample is older than 2 minutes. Direct goes first until there is data.
`Result.reason()` says why a path was used, e.g. `"direct: faster (52 vs 118 ms)"`, `"relay: probe (118 vs 52 ms)"`,
`"relay: direct did not work"`, `"ipc: same device"`, `"fallback: insufficient_credits"`.

**Local ✓ or not on your network.** Every result says how it was served: `Result.pathDetail()` is `"ipc"` (same device),
`"direct-lan"` (straight to a node's private LAN address), `"hub-lan"` (relayed, with the client and the node both
on the hub's LAN), `"hub-public"` (relayed over the public URL), `"direct-public"` or
`"cloud-provider"`; the hub reports it in `X-AIGW-Path-Detail` and the native `"path"` field, direct candidates carry
it in the route answer. `Result.isLocal()` is true for the first three ("Local ✓"), `Result.locality()` is
`"local"`, `"cloud"` or null (unknown: the app's own fallback, or a hub from before the indicator). A key set to
local only on the hub (docs/SERVER.md) is refused with 409 `not_local` (a `GatewayException`) instead of leaving
your network.

**One request, one charge** (from version 0.3.8). Each `run` call gets one `X-Request-ID`, sent on every relay attempt
of that call (fail-over hubs included), so a hub that already has it answers 409 `duplicate_request` instead of running
it again; the client never retries under a new id. A relayed run waits `GatewayClient.RELAY_READ_MS` (100 s, longer
than the hub's own 60 s request limit, whatever `.timeouts()` says), so the hub's answer is final. When a request
was sent but no usable answer came back (read timeout, dropped connection, that 409), it may have run and been
charged: the client tries no other hub or node and goes to the fallback, or throws `GatewayUnavailableException`
with an `OutcomeUnknownException` as its cause. `.callDeadline(ms)` (default 150 s) bounds a call: no attempt
starts that could end after it.

**Credits.** Credits are an optional module of the hub, off by default; the older mode without a price table is
paused ([docs/CREDITS.md](https://github.com/kinherd/kinherd/blob/main/docs/CREDITS.md)). Without them every price is 0 and this paragraph does not concern you.
On a hub that uses them, `.maxPrice(credits)` caps what one run may cost (0 = only devices that cost nothing) and
`.routing("cheapest" | "fastest" | "balanced")` sets the preference; they are sent as `maxPrice` / `preference` on
`/v1/route` and as `X-Max-Price` / `X-Routing` on relayed runs. `Result.price()` is the price per use of the node that
served the run, `Result.charged()` what the hub charged for a relayed run. A 402 (`insufficient_credits`,
`max_price_exceeded`) becomes a `PaymentRequiredException` when no other path (IPC, fallback) can serve the call. Direct
runs are always free: the hub issues tickets for your own devices only. (For hubs from before that rule the client still
signs a receipt per use, [docs/DIRECT.md](https://github.com/kinherd/kinherd/blob/main/docs/DIRECT.md) §5.) Other accounts' devices take sealed requests only,
which this client does not send: to use them, run [`kinherd proxy`](/docs/api/proxy/) on a computer.

**Size.** The only dependency is `:bc-ed25519`, the ~0.6 MB static closure of `org.bouncycastle.math.ec.rfc8032.Ed25519`
from bcprov-jdk18on 1.86 (the same subset the gateway app ships, so an app using both carries it once); R8 shrinks
it further in minified builds and needs no keep rules (nothing in it is reached reflectively).

**Firewall note:** the client must reach the node's direct port (default 9443/tcp). Phones and nodes on different
VLANs need a router rule for it; otherwise every direct attempt fails fast and the relay is used.

A gateway that has the model installed (`"location":"local"`) beats one that would forward it to a peer
(`"location":"peer:<name>"`). The chosen path is cached per model for 5 minutes. The cache is dropped as soon as the
path fails or the default network changes. Model lists are cached for 30 s, and so are failed ones, so an
unreachable gateway does not cost a connect timeout on every call.

## Gateway verification (package-name squatting)

Any app can call itself `dev.kinherd.app`. Before every IPC resolution, and again right before binding, the client
checks all of the following:

1. **Signer.** The installed package has the signing certificate pinned with `.gatewaySigner(sha256Hex)`, checked
   with `PackageManager.hasSigningCertificate(…, CERT_INPUT_SHA256)`. Get the digest from
   `apksigner verify --print-certs app-*.apk` ("SHA-256 digest"). Without a pin, the gateway must be signed by
   **the same key as your app** (`checkSignatures == SIGNATURE_MATCH`).
2. **Permission.** `dev.kinherd.app.permission.USE_GATEWAY` exists, is declared by `dev.kinherd.app`
   (`PermissionInfo.packageName`) and has base protection `signature`.
3. **Grant.** Your app holds that permission.
4. **Service.** The service that connects is `dev.kinherd.app/.LocalGatewayService`. Any other component is
   ignored.

If a check fails, the client logs the reason (tag `GatewayClient`), skips IPC and moves on to the next path.
The reason also appears in `GatewayUnavailableException.attempts`.

## Requirements

- **Same-device IPC:** the library's manifest requests `dev.kinherd.app.permission.USE_GATEWAY` and declares
  `<queries><package android:name="dev.kinherd.app"/></queries>`. The permission is `signature` level: your app
  must be **signed with the same key** as the gateway app. Install the gateway **first**. If your app was installed
  before the gateway, Android does not grant the permission until you reinstall your app. Without the permission,
  the client skips IPC and says why in `attempts`.
- **Direct:** nothing extra: the hub key and the hub's answers are all it needs. The node certificate is never
  configured in the app.
- **Hub:** a key for your app. For a phone as LAN server instead: a token from its `gateway.conf` and its certificate,
  `gateway.crt` (PEM). Keep keys and tokens like any other secret, never in source control.
- `IGatewayService.aidl` is a copy of the gateway's, with the same package and name. Keep the two identical.

## Testing

The selection logic (`Router`) only sees the package-private `Transport` interface. JVM tests use fake transports
(`./gradlew :client:testDebugUnitTest`). The direct path (`DirectClient`) takes a fake hub and a fake node caller;
`DirectHttpsTest` checks the certificate pin against a real TLS server.
