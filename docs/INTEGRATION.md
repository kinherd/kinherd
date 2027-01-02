# Moving an Android app onto Kinherd (an example)

The example app embeds photos with its own copy of CLIP ViT-L/14-336 (`Embedder`, 582 MB, on the GPU). Kinherd serves
the same model with the same preprocessing as `clip-l14-336`. This guide moves the app onto the
[client library](../client/README.md) and keeps its own model as the fallback. *Gateway* means the Kinherd app on one
device. After the change:

- With the gateway app installed on the phone, photos go over Binder (raw pixels, no network). The app no longer
  has to load its own 582 MB model.
- Without the gateway app, or without the model on it, and on the home Wi-Fi, the app asks the hub for a **direct**
  route and sends the photo straight to a node on the LAN (the TV, another phone) with a short-lived ticket
  ([DIRECT.md](DIRECT.md)); the hub is not on the data path.
- Otherwise requests are **relayed** by the hub at `https://<hub-host>` (public certificate, system trust store), which
  runs them on a node. The hub runs no model itself. A home without a hub can use one phone as a
  [LAN server](../app/README.md#stand-alone-phone-lan-server) with a pinned certificate.
- When none of them can be reached, the app's own `Embedder` runs as before.

The embeddings are directly comparable on every path. The fallback is the same model, and Kinherd uses the same
preprocessing (letterbox and centre crop, averaged). Measured agreement between the gateway and the app is
cosine 0.996.

## 1. Add the library

The library is not in a package repository. Include it and the one module it needs from a checkout:

```kotlin
// settings.gradle.kts of the app
include(":kinherd-client", ":bc-ed25519") // the second name is fixed: the library refers to it
project(":kinherd-client").projectDir = file("../kinherd/client")
project(":bc-ed25519").projectDir = file("../kinherd/bc-ed25519")

// app/build.gradle.kts
dependencies { implementation(project(":kinherd-client")) }
```

Or copy `client/build/outputs/aar/client-release.aar` and the jar from `bc-ed25519/build/libs/` into `app/libs/` and add
both with `implementation(files(…))`.

The library's manifest adds `INTERNET`, `ACCESS_NETWORK_STATE`, the `USE_GATEWAY` permission and a
`<queries>` entry for `dev.kinherd.app`, so the app's own manifest needs no changes.

## 2. Signing (for same-device IPC)

`USE_GATEWAY` is a signature permission, so sign the example app and the gateway with **the same key**. The library
looks for the release app (`dev.kinherd.app`); a debug build of the gateway has another name unless it was built with
`-PdebugSameAppId=true` ([app/README.md](../app/README.md#build-variants)). Install the gateway **before** the app, or
reinstall the app afterwards, so Android grants the permission.

The client also checks that the installed `dev.kinherd.app` is genuine. By default it must have the same signer
as the app. To pin it explicitly, pass `.gatewaySigner(sha256)`, where the value comes from
`apksigner verify --print-certs app-litert2-debug.apk`.

If any check fails, IPC is skipped (logcat tag `GatewayClient`) and the direct, relay or fallback path is used.

## 3. Hub credentials

Create a key for the app on the hub (dashboard, *Keys*), scoped to `clip-l14-336`. The hub has a public certificate,
so the app needs only the hub URL and the key:

```sh
echo "<client key>" > tools/secrets/photo-app.token     # never commit it
```

Ship the token to the app the same way as its other private settings, for example as a file pushed into its
external files dir. (A phone as LAN server also needs that phone's `gateway.crt` PEM, see below.)

## 4. Build one client for the app

```java
package com.example.app;

import android.content.Context;

import dev.kinherd.client.GatewayClient;
import dev.kinherd.client.Result;

import java.io.File;
import java.nio.file.Files;

/** One GatewayClient for the whole app; CLIP via the nearest gateway, the app's own Embedder as fallback. */
final class Clip {
    static final String MODEL = "clip-l14-336", VERSION = "1";
    private static GatewayClient client;

    static synchronized GatewayClient client(Context ctx) throws Exception {
        if (client != null) return client;
        File dir = ctx.getExternalFilesDir(null);
        GatewayClient.Builder b = GatewayClient.builder(ctx)
                .requireVersion(MODEL, VERSION)
                .fallback((id, bmp) -> Result.ofEmbedding(id, VERSION, Embedder.get(ctx).embed(bmp), "app"));
        File tok = new File(dir, "gateway-hub.token"), crt = new File(dir, "gateway-hub.crt");
        if (tok.isFile() && crt.isFile())
            b.addHub("https://192.0.2.78:8443", read(tok), read(crt));  // a phone as LAN server, pinned certificate
        else if (tok.isFile())
            b.addHub("https://hub.example.com", read(tok));                // your hub, public certificate
        return client = b.build();
    }

    /** 768-d L2-normalised embedding, from whichever path is nearest. Call off the main thread. */
    static float[] embed(Context ctx, android.graphics.Bitmap bm) throws Exception {
        Result r = client(ctx).run(MODEL, bm);
        return r.embedding();
    }

    private static String read(File f) throws Exception { return new String(Files.readAllBytes(f.toPath())).trim(); }
}
```

Replace each `Embedder.get(ctx).embed(bm)` (in `Ratings`, `PhotoCleanup`, `TasteSession`, `AutoDecisions`)
with `Clip.embed(ctx, bm)`. These calls already run on background executors.

`Embedder.get` now runs only inside the fallback, so the app loads its 582 MB model only when no gateway can help.

## 5. Show where results come from (optional)

`Result` tells you how each embedding was made:

```java
Result r = Clip.client(ctx).run(Clip.MODEL, bm);
Log.i("PhotoApp", "clip via " + r.path() + " on " + r.servedBy() + (r.via() == null ? "" : " via " + r.via())
        + " (" + r.backend() + ", " + r.ms() + " ms)");
// e.g. "clip via IPC on pixel-7-pro (gpu, 1480 ms)", "clip via DIRECT on tv (npu, 60 ms)",
//      "clip via RELAY on tv via home-hub (npu, 900 ms)", "clip via FALLBACK on app (app, 1600 ms)"
// r.path().wire() is "ipc" | "direct" | "relay" | "fallback"
```

`Clip.client(ctx).models()` lists what the hub offers, including models on its nodes. Each `ModelInfo` has its
`location`, for example `peer:tv` (served by the TV node through the hub), which is useful on a status screen.

## 6. Failure behaviour

| Situation | What happens |
|---|---|
| Gateway app not installed, not genuine, or permission missing | IPC skipped (reason in logcat), next path |
| Gateway installed but stopped | Binding starts its core without the LAN server; the first call waits for start-up (≤ 30 s) |
| The model is only on a node (TV, …) | Direct when the node is on the same network, else the hub forwards to it |
| Hub with a public certificate | `addHub(url, token)`: the system trust store and host-name check apply, nothing pinned |
| LAN gateway unreachable | Connect timeout (3 s), then remembered as down for 30 s or until the network changes |
| Direct node unreachable (another VLAN, firewall, wrong pin) | 300 ms connect timeout per candidate, then the relay; direct is skipped for that model for 5 s, then 15 s, then 60 s, or until the network changes |
| Hub without `/v1/route` (a phone as LAN server) | Direct is skipped for 10 min; the relay is used |
| On mobile data | No direct attempt at all (no private IPv4 address); relay |
| Model version differs from `requireVersion` | That gateway is skipped |
| Nothing works and no fallback | `GatewayUnavailableException` with one reason per path |
| Wi-Fi changes | Cached paths are dropped; the next call re-resolves |

## 6a. Direct connections

On by default (`GatewayClient.Builder.direct(false)` turns it off). For each run, after IPC and before the relay:

1. The client sends `POST <hub>/v1/route` with the hub key: `{"model", "version"?, "client": {"addrs", "subnets"}}`,
   its own RFC 1918 IPv4 addresses and prefixes from the current network.
2. The hub answers candidates: nodes near the client (same subnet, or the same public IP), each with a node URL,
   the node certificate's `certSha256` and a ticket for up to `uses` runs within 60 s, then the relay.
3. The client calls `POST <node>/v1/models/<id>/run` with `Authorization: Ticket <ticket>`, a 300 ms connect
   timeout (`directConnectTimeout`), and TLS that trusts **only** the certificate with that SHA-256. No CA and no
   host-name check: the pin came over the authenticated hub connection and is the node's identity.
4. A node that cannot be reached or answers with an error leads to the next candidate, then to the relay. When the
   request was sent but no answer came back, it may have run: then, from version 0.3.8 of the library, no other node is
   tried, only the app's fallback.
5. The client keeps the ticket for the next runs of the same model and asks for a new one when it is used up or old.

The result has `path() == Path.DIRECT` and `gateway()` = the node's URL. The node reports each ticketed run to the
hub, so usage, quotas and the audit log stay on the hub.

**Firewalls and VLANs:** the client must reach the node's direct port (default **9443/tcp**) on the LAN. Devices on
different VLANs (an IoT VLAN for the TV, a main VLAN for phones) need a router rule allowing client VLAN → node:9443;
without one, direct fails within 300 ms, the client uses the relay and skips direct for up to a minute. That is safe,
just slower; set `direct(false)` to avoid the attempt altogether.

## 7. Phones and TVs as nodes of a hub

The hub is at `wss://<hub-host>/v1/nodes/connect` for nodes and `https://<hub-host>` for clients. A phone or a TV runs
the gateway app as a **node**: it dials out to the hub over a WebSocket, so it works behind NAT and on mobile data. Its
only inbound port is the optional direct listener on Wi-Fi / Ethernet (§7.4). The protocol is in
[NODE_PROTOCOL.md](NODE_PROTOCOL.md); the hub side of pairing in [PAIRING.md](PAIRING.md), recipes in
[RECIPES.md](RECIPES.md). This section is the node's view.

### 7.1 Pairing a node

Pairing redeems a one-time code at `POST {hub}/v1/nodes/pair`, stores the node token **in the Android Keystore**
(AES-GCM, app-private; never in `gateway.conf`), rewrites `gateway.conf` as a websocket node
(`"role": "node", "hub": {"url": <wsUrl>}`, other keys kept) and restarts the gateway so it connects.

The payload (QR code, provisioning file, intent):

```json
{"v": 1, "hub": "https://hub.example.com", "code": "K7TQ3MZA",
 "publishers": ["9f5f41fe560113f7"], "hubCertSha256": "<optional, 64 hex>"}
```

- `publishers`: keyIds of the publisher keys the node may take from the hub's answer. A hub-supplied key whose
  computed keyId is not listed is **never** trusted automatically; on a device with a screen the app asks to
  confirm it by its full SHA-256 fingerprint, a headless device ignores it.
- `hubCertSha256`: pins the hub's certificate for the pairing request and, afterwards, the hub link.
- Without `code` the node uses the hub's **device authorization** (below).

| Device | How it pairs |
|---|---|
| Phone | App → **Pair with hub** → *Scan QR code* (ZXing scanner, camera permission asked then), or *Enter code*. |
| TV (no camera) | App → **Pair with hub** → hub URL (prefilled `https://hub.example.com`) + code typed with the remote; or leave the code empty: the screen shows a code to approve on the hub dashboard (`/admin/pair`). |
| Over adb (`kinherd device add`) | Push a provisioning file, then open the app (below). On a device with a screen the user confirms the hub on screen. |
| Headless (`"headless": true`, or no display) | Only the provisioning file (being able to write it is the authorization) or device authorization. The user code goes to the notification, `gateway.log`, logcat tag `aigw-pair` and `pairing-status.json`. |

**CLI / adb contract.** The exported `pair` intent extra still works
(`adb shell am start -n dev.kinherd.app/.MainActivity --es pair '<payload>'`) but, because any app can send it,
it only opens a confirmation dialog and leaves automatic recipes off. The preferred path is a provisioning file in
the app's external files dir, which other apps cannot write on Android 11+:

```sh
adb push pairing-request.json /sdcard/Android/data/dev.kinherd.app/files/pairing-request.json
adb shell am start -n dev.kinherd.app/.MainActivity       # screen: confirm dialog; headless: pairs at once
adb shell cat /sdcard/Android/data/dev.kinherd.app/files/pairing-status.json   # {"state":"paired"|"pending"|"authorization_pending",…}
```

`pairing-request.json` is the payload above plus optional `"trustedPublishers": [{"keyId","publicKey"}]`
(trusted as given: the file writer controls the device), `"autoApplyRecipes"` and `"headless"`. The file is
deleted when taken. On a headless device the gateway service also takes it whenever it starts (e.g. after a
reboot with the gateway enabled); `GatewayService` itself is not exported, so the first start is the `am start`.

**Hub pin.** Once paired the node refuses to be re-pointed — by a new QR code, intent, provisioning file or an
edited `hub.url` / `hub.certSha256` in `gateway.conf` — until the pairing is reset on the device: **Reset pairing**
in the app, or `adb shell touch /sdcard/Android/data/dev.kinherd.app/files/pairing-reset` and an app restart.
Pairing again, also with the *same* hub, is refused until that reset; so is pairing over a hub block with a token written
into `gateway.conf` by hand. From version 0.3.8 a `gateway.conf` that no pairing can be
written into is refused before the code is spent; **Reset pairing** moves it to `gateway.conf.bad` and starts a new one,
which still requires signatures unless the old file said `"requireSignature": false` or nothing about it.

**Approval.** A node paired by code is usually **pending** on the hub until an admin approves it: its `welcome`
carries `"pending": true` and the status screen says *connected to <hub> · waiting for approval on the hub* until
the hub sends `{"type":"approval","status":"approved"}`.

### 7.2 Recipes

The hub pushes `{"type":"recipes","recipes":[…]}` after the hello and when recipes change (if none arrive within
15 s of a welcome, or on **Check for recipes**, the node asks `GET {hub}/v1/recipes/match`). The node:

1. re-checks each recipe's `match` against its own hello device and lists the matching ones on the status screen
   (title, models, flavor, prerequisites with their steps, known issues, last outcome) with an **Apply recipe**
   button each;
2. applies a recipe automatically once per recipe version when `"autoApplyRecipes": true`, or on a tap:
   - the recipe's Ed25519 signature must verify against `trustedPublishers` → else `failed`;
   - match and `node.flavor` must fit this build → else `skipped` (`needs flavor nnapi (this build is litert2)`);
   - each `models[]` package is downloaded (`GET {hub}/v1/packages/<id>/<version>/<file>`, node token): the
     signed `manifest.json` first, then the model (signed `sha256`) and labels (signed `output.labelsSha256`, else
     the hub's ETag), into a staging directory, then one rename into app-internal `files/models/<id>/` (the NNAPI
     driver cannot read the FUSE-backed external dir; the runners still map the file);
   - per-model tweaks (`accelerators`, `nnapiAccelerator`, `mmapModel`, `allowFp16`, `numThreads`) are stored and
     applied when the model loads; `node.config` is merged into `gateway.conf` — only `listen`, `memoryBudgetMB`,
     `queueSize`, `keepAwake`, `idleUnloadMinutes`, `requestTimeoutSeconds`, `maxImageSide`; never the hub link,
     token, trust or role;
   - the gateway reloads, then runs `verify.benchmark.model` 10 times (after one warm-up) on a generated
     640×480 probe image and compares `expect` (`p50InvokeMs`, `p50TotalMs`, any `pNN{Invoke,Total,Runner}Ms`);
   the `recipeStatus` notes give the p50 of each stage (queue, render, pack, invoke, readout, postprocess);
3. sends a `benchmark` frame (with `source: "recipe"`, `recipe`, `recipeVersion`, `p50InvokeMs`, `p50TotalMs`)
   and `{"type":"recipeStatus","recipe","version","status":"applied"|"failed"|"skipped"|"revoked","notes"}`. Frames wait
   in an outbox while the link is down (the reload drops it) and go out after the next welcome. The `recipeStatus` is
   sent again with the first list of each connection ([RECIPES.md](RECIPES.md)).

From version 0.3.8, after a welcome nothing starts by itself until the trust update, the revocation list and the recipes
that belong to it are in. A recipe with packages also waits while the network is metered (mobile data); **Apply recipe**
starts it at once. A try that failed for a passing reason (the hub could not be reached or answered with an
error of its own, a download was cut, the app was stopped while it applied the recipe) is repeated after 1, 5, 30, 120
and 360 minutes. A refusal, for example a wrong signature or another flavor, is not repeated until the recipe has a new
version.

`autoApplyRecipes` is the owner's choice, and pairing never switches it on: a first pairing starts with it off, a
re-pairing (also after **Reset pairing**, which keeps it) keeps the previous value, and only a provisioning file
that says `"autoApplyRecipes": true` (honoured when its publisher keys verified out of band) turns it on for a
headless device. In the app, **Apply recipes automatically** (Settings, or the recipes card) turns it on after a
confirmation, and Settings turns it off again. Steps already done are not
rolled back when a later one fails; the notes say how far it got.

After a pairing that leaves it off, the home screen offers the model of the hub's best recipe for the device, as soon as
the hub has approved the device and sent its recipes: what the model does, the size of its packages, and the owner
protections as they are set. **Get it** applies that recipe, like **Apply** in the recipes card; nothing is downloaded
before. On a metered network the button is there only when the owner protections allow metered networks. A recipe whose
model the app cannot run, or whose package the hub does not have, is passed over for the next one; when none is left, the
card says so. It is not shown while the recipe's key is not trusted, while a recipe that failed is tried again by itself,
nor once the device has a model. **Not now** closes it for this pairing; the recipe stays in the recipes card.

### 7.3 Without pairing

A hand-written `gateway.conf` still works (token in the file):

```json
{
  "name": "living-room-tv", "role": "node",
  "hub": {"url": "wss://<hub-host>/v1/nodes/connect", "token": "<tv node token>"},
  "trustedPublishers": [{"keyId": "9f5f41fe560113f7", "publicKey": "<base64>"}],
  "memoryBudgetMB": 300, "queueSize": 2
}
```

Push it to `/sdcard/Android/data/dev.kinherd.app/files/gateway.conf`, then Stop and Start the gateway. The status
screen shows `hub link (websocket): connected to <hub>`, the jobs served and the last error.

On the phone, **same-device apps keep using IPC first**: the example app binds `LocalGatewayService` and runs CLIP on
the phone's own GPU without touching the network, whether or not the hub link is up. Only when the phone does not
have the model does the client library go to the hub (`addHub("https://<hub-host>", key)`), which may run it on
the TV or another node.

### 7.4 Direct listener (node side)

A paired (websocket) node serves direct connections by default (`"direct": true`, `"directPort": 9443`; 8443 is
avoided because Google Cast uses it on TVs). While it has a private IPv4 address on Wi-Fi or Ethernet (never on
mobile data) it:

- listens with HTTPS on that address only, with its **own** certificate: an EC P-256 key and a self-signed
  certificate (CN = node name, SAN = the LAN IP) in `direct.p12` in app-internal storage, created on first start and
  re-created when the address or name changes. `gateway.p12` and `keystore_password` are not needed;
- accepts only `POST /v1/models/{id}/run` with `Authorization: Ticket <ticket>` and `GET /livez`. Every other path
  or method is 404. API tokens are never accepted (401 `invalid_ticket`), and so is any ticket that is not signed by
  a key from the hub's `welcome` / `tickets` frame, has expired (±30 s skew), is for another node, model or version,
  or has no use left. When 20 000 live tickets are outstanding, new ones get 503 `too_many_outstanding_tickets`;
- runs the job like a hub job (body limit, decode, queue, timeout), audited as `direct:<key id>` with method
  `DIRECT`;
- advertises `"direct": {"endpoints", "certSha256", "subnets"}` in hello and heartbeat (a heartbeat goes out at once
  when the address changes; `"direct": {}` withdraws it), and reports each ticketed run in `directUsage` frames
  (50 items or every 10 s; unsent items survive restarts in `direct-usage.json`).

The status screen shows "Direct connections: https://<ip>:9443 · N ticket key(s)", or why they are off.
`"direct": false` turns the listener off. Details and threat model: [DIRECT.md](DIRECT.md).

## Other apps

The same pattern fits any app that bundles a model the gateway can also serve:

1. Pick the gateway model id and version.
2. Keep the app's own runner as the `Fallback`.
3. Configure the hub (`addHub`). Only the hub: it knows the nodes.

For classifiers, build the fallback answer with `Result.ofLabels(id, version, labels, backend)`.
