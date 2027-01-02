# End-to-end sealing (client → node app)

A client can **seal** a job to the node that will run it, so the hub, any reverse proxy or CDN in front of it and anyone
on a plain-HTTP hop relay only ciphertext. Only the node app opens it; its answer is sealed back to a one-time key that
only this request's client holds. It matters most for **trusted groups** ([GROUPS.md](GROUPS.md)): a family member's job
runs on someone else's device through a hub neither of them may want to trust with the content.

What it does **not** change: the node sees the plaintext (it has to run the model); the hub still sees who, when,
which model, which node, sizes, status and timing (it rate-limits, counts and audits); nothing attests the node's device
key yet (§10).

Implementations: `server/sealing` (Go reference, used by the hub for header parsing and by Go clients),
`node-linux/internal/sealing` (a copy, kept identical by a test), `client/…/client/Sealing.java` (Java: Android
app and client library), `kinherd.sealing` in `sdk/python` (Python; the file `sdk/python/aigw_sealing.py` still loads it
for programs that use the old place), `server/internal/server/web/static/sealed.js` (JavaScript: the page
`/account/try`, in the browser). All five pass the vectors in §9.
Client helpers for the relay: Go `sealing.Client` (`Run`: fetch keys, trust against pins, seal, post, open;
`Pinned` returns the pins learnt by explicit TOFU), Python `kinherd.sealing.run_sealed(hub, key, model, ct, body, pins,
trust_on_first_use=False)` and `chat_sealed` for chat models ([sdk/python](../sdk/python/README.md)). Apps that speak the
OpenAI API need no code for it: [`kinherd proxy`](PROXY.md) on their computer seals for them. The Java client
library has the primitives (`Sealing`) but `GatewayClient` /
`DirectClient` do not seal on their own yet.

**In the browser.** `/account/try` runs a model on the signed-in person's own devices. The page seals the picture or
message, so the hub relays ciphertext as for every other client. It keeps an own device's fingerprint in the browser after its
first use and refuses another one until the person accepts it (§5). In credits mode the page has a switch, off at each load,
for models that no own device answers with now: it then also seals to somebody else's device, one that a trusted group shares
or one on the market. The owner of that device can read what it opens. The page checks the signature of such a device's key,
but does not keep or show its fingerprint, so here you trust the hub to name a real device. Two things are weaker than in a
program:

- **The hub serves the script.** Whoever can change `sealed.js` or `try.js` on the hub, or on a proxy that ends TLS in
  front of it, can make the page send the content somewhere else before it is sealed, and can change what the page says
  about fingerprints. The page protects against a hub that only stores and relays, and against what it leaves in logs
  and backups, not against one that was changed to read along. A program on your own computer (the Python client,
  [`kinherd proxy`](PROXY.md)) does not have this weakness: its code does not come from the hub.
- **The browser keeps the fingerprints.** A device is trusted at its first use when the hub names none that this
  browser knows, so also after you clear the site's data. After each answer the page shows the fingerprint under *How
  this is protected* ("Sealing key"): compare it with the one the device shows (§5). At the first use that comes after
  the content was sent, so send something unimportant first when that matters to you.

## 1. Primitives and why

**HPKE** (RFC 9180), **base mode**, single shot per message:

| Component | Choice | ID |
|---|---|---|
| KEM | DHKEM(X25519, HKDF-SHA256) | `0x0020` |
| KDF | HKDF-SHA256 | `0x0001` |
| AEAD | ChaCha20-Poly1305 | `0x0003` |

- **X25519**: small keys (32 B), fast everywhere, no point validation pitfalls; Go `crypto/ecdh`, BouncyCastle
  `rfc7748.X25519` (already shipped in the `:bc-ed25519` subset, so it works on every Android API level we
  support, unlike the platform `XDH` provider), Python `cryptography`.
- **ChaCha20-Poly1305 over AES-128-GCM**: the nodes include TV boxes and cheap ARM SoCs, some without the ARMv8
  crypto extensions; ChaCha20 is fast and constant-time in plain software, AES-GCM without hardware support is
  slow or leaks through cache timing. It is in Go's `crypto/hpke`, in Android's Conscrypt (API 28+,
  `ChaCha20/Poly1305/NoPadding`) and the JDK (`ChaCha20-Poly1305`, 11+), and in `cryptography`.
- **Base mode** (no PSK, no sender auth): the client is anonymous to the node by design,
  so there is nothing to authenticate the sender with; the hub authenticates the client's key as today.
- **No suite negotiation.** The envelope version fixes the suite. A new suite is a new version, never a field.

The Go hub and node use the standard library `crypto/hpke` (Go ≥ 1.26). Java and Python implement the RFC 9180
key schedule (~100 lines each) on audited primitives and are checked against the RFC vectors (§9).

## 2. Keys

| Key | Who holds it | Lifetime | Where |
|---|---|---|---|
| **Device key** | the node | long-term (the node's identity for sealing) | Linux: Ed25519 seed in `<config>/sealing.json` (0600, next to `credentials.json`). Android: EC P-256 in the Android Keystore (`es256`), non-exportable; attestation-capable (§10). Software Ed25519 seed (`sealing-device.key`, excluded from backup and device transfer) only when no Keystore key was ever created; a Keystore key that later fails turns sealing off instead of switching silently. The status shows which |
| **Job key** | the node | 8 days; a fresh one at every process start, rotated every 7 days while running | X25519, software. The previous key of the *same process* keeps opening requests until it expires. A restart never reuses an old job key: the replay cache is per process, so envelopes sealed to the old process's key must not open again. Linux: saved in `sealing.json`, one process at a time (flock on `sealing.lock`), `AIGW_SEALING=off` disables sealing. Android: in memory only |
| **Response key** | the client | one request | X25519, fresh per request, carried *inside* the sealed request |
| HPKE ephemeral keys | the sender | one message | discarded after sealing |

A software job key is acceptable: a device that can extract it can read the plaintext
in memory anyway. What clients pin is the **device key**, which outlives job-key rotation.

### Job key bundle

The node advertises its current job key, signed by its device key, as `jobKey` in `hello` (and in a `heartbeat`
when it rotates; missing = unchanged), see [NODE_PROTOCOL.md](NODE_PROTOCOL.md):

```json
"jobKey": {"v": 1, "kid": "a3a1d57d0f3c1fe2", "pub": "<base64, 32-byte X25519 public key>",
           "iat": 1798761600, "exp": 1799366400,
           "device": {"alg": "ed25519", "pub": "<base64>"}, "sig": "<base64>"}
```

- `kid`: the first 16 hex characters (8 bytes) of SHA-256 of the raw 32-byte `pub` (same rule as ticket key ids).
- `pub`: standard base64 with padding of the raw X25519 public key.
- `iat`, `exp`: unix seconds; `exp − iat` ≤ 31 days. Clients and the hub accept it while `iat − 1 day ≤ now < exp`.
- `device.alg`: `ed25519` (`device.pub` = raw 32-byte key, `sig` = 64-byte signature) or `es256`
  (`device.pub` = DER SubjectPublicKeyInfo of a P-256 key, `sig` = DER ECDSA-SHA256 signature).
- `sig` signs the UTF-8 bytes of `"aigw-jobkey-v1\n" kid "\n" pub "\n" iat "\n" exp` (decimal integers, `pub` as the
  exact base64 string sent).
- Optional `device.attestation`: array of base64 DER certificates (the Android Key Attestation chain of the device
  key, leaf first). Carried through unchanged; not verified yet (§10).

**Device fingerprint**: lower-case hex SHA-256 of the decoded `device.pub` bytes. People compare the **short
fingerprint**, its first 20 hex digits in groups of four (`7c1e 0a59 d3b2 6f84 91ac`, 80 bits): enough against a
hub that would have to find a key matching a given fingerprint (second preimage), not meant against collisions.

The hub checks every advertised bundle (version, `kid` matches `pub`, lifetime, signature by the bundled device
key) and ignores an invalid one (logged; the node is then "without job key"). A bundle is self-signed and carries
no node identity, so the hub also requires **proof of possession** of the device key before it routes to a job key:

- the welcome carries `sealingNonce` (16 random bytes, base64) when the hello had a valid bundle;
- the node answers `{"type": "jobKeyProof", "kid": "<hello bundle kid>", "sig": "<base64>"}`, the device key's
  signature over `"aigw-device-pop-v2\n" hub "\n" nonce "\n" kid`, where *hub* is the welcome's `hub` name (so a
  proof obtained by one hub is useless at another; v1 proofs without it are refused), same algorithms as the bundle
  signature;
- the hub answers `{"type": "jobKeyStatus", "kid", "status": "active" | "refused", "reason"}`. A node logs a refused
  or unanswered proof, sends it once more with its next heartbeat, and shows the state (`pending proof`, `active`,
  `refused: …`) on its status screen / `kinherd-node status`;
- until a valid proof arrives the job key is pending and never routed. A bundle whose `kid` or device key another
  connected node already holds is refused (the first holder keeps it, logged).
- Heartbeats repeat the current bundle (an unchanged `kid` is a no-op, so a rotation in a lost heartbeat is resent);
  a new `kid` is accepted only when signed by the same, proven device key, and the previous one stays routable until
  it expires.

This stops a node from copying another node's bundle to attract its sealed traffic (it could never open it, but
it could drop it or answer errors). It does not tell a genuine device from the right one: **clients verify the
bundle themselves** and pin the device key (§5).

## 3. Envelope

One binary format for both directions. It is **not** JSON or CBOR: a JSON envelope must base64 the ciphertext
(+33 %), and the hub already base64s the body into the WebSocket `run` frame, so a 10 MB image would grow past the
16 MiB frame limit; CBOR needs a library in Java and Python that we do not otherwise ship. A fixed 46-byte header
is trivial to parse in every language and lets the hub route without touching the ciphertext.

```
offset size  field
0      4     magic  "AIGW" (41 49 47 57)
4      1     version 0x01  (= the suite of §1)
5      1     kind   0x01 request | 0x02 response
6      8     kid    request: the job key's kid; response: the kid of the client's response key
14     32    enc    the HPKE encapsulated key (X25519 ephemeral public key)
46     n+16  ciphertext of the plaintext below, with its 16-byte Poly1305 tag
```

HTTP media type: **`application/aigw-sealed`** (parameters ignored). Everything else is plaintext as today.

### Request

- HPKE `info` = `"aigw-sealed-v1 request"`, recipient = the job key.
- AAD = `envelope[0:14]` ‖ `"aigw-req-v1"` ‖ 0x00 ‖ *node* ‖ 0x00 ‖ *model* ‖ 0x00 ‖ *jti* (UTF-8, none may contain
  NUL), where *node* is the node's name (the `node` of its welcome, as `/v1/sealing/keys` and `/v1/route` report
  it), *model* the model id of the URL, and *jti* the ticket's `jti` on a direct call, empty on the relay. The hub
  can therefore not replay a job against another model, another node or another ticket. For another account's
  device the name `/v1/sealing/keys` reports is its **seller alias** (below), when the node supports one.
- Plaintext:

  ```
  1   reserved, 0x00 (anything else: sealed_invalid)
  8   iat, unix seconds, big-endian
  32  response public key (X25519), fresh per request
  1   L, length of the content type (1–255)
  L   content type, printable ASCII (e.g. "image/jpeg", "text/plain; charset=utf-8")
  …   body: exactly what an unsealed request would carry
  ```

### Response

- Sealed to the request's response key: HPKE `info` = `"aigw-sealed-v1 response"`, AAD = `envelope[0:14]` ‖
  `"aigw-resp-v1"` ‖ 0x00 ‖ the request's 32-byte `enc`. So it opens only as the answer to that one request.
- Plaintext: `0x00` ‖ `L` ‖ content type (`application/json`) ‖ body (the node's JSON answer, exactly the `body`
  it would return unsealed: output, `ms`, `backend`, `timings`, or the error object).

### Seller alias

A node's name on a hosted hub is `<account>.<device>`, so naming it to a buyer would tell them who sells. Every
answer a buyer gets therefore names **another account's device** by an opaque, stable alias instead:

- The alias is `dev-` and 16 lowercase base32 characters: the first 80 bits of HMAC-SHA256(*hub secret*,
  `"kinherd-node-alias-v1"` ‖ 0x00 ‖ *node key id* ‖ 0x00 ‖ *node name*). The secret is 32 random bytes created
  once per hub and kept in its database, so an alias outlives restarts and stays the same for every buyer (pins
  and the node's binding stay valid); it changes when the device is paired again (new key) or renamed. It carries
  nothing about the account or the device. The hub never needs to map it back: it routes a sealed request by the
  job key id in its header (§6).
- The buyer's own devices, and devices shared with the buyer's account in a trusted group ([GROUPS.md](GROUPS.md))
  for any model, keep their real names in every answer to that buyer, also for a model the device sells on the
  market: the group pages already name the device, and one device never appears to a buyer under both names.
- What the alias does not hide: the job key bundle next to it carries the node's device public key and the job
  key fingerprint, the same for every model and every buyer, and the device key survives pairing again (which
  changes the alias). The alias is also one value for all buyers, not one per buyer. So the fingerprint is a
  stable seller identifier: buyers who compare notes, or one buyer who once learns which device a fingerprint
  belongs to, can link the alias to it and recognise the device after it pairs again. The alias keeps the account
  handle and device name out of what the hub sends. Unlinkability between buyers needs per-buyer keys: see
  *Per-buyer keys* below.
- Node support: a node lists the hello feature **`seal-alias`** ([NODE_PROTOCOL.md](NODE_PROTOCOL.md)); the hub then
  adds `"sealAlias": "<alias>"` to its welcome. The hub knows which name it gave the buyer, so each sealed run to
  such a node carries `"bind": "alias"` or `"bind": "name"` ([NODE_PROTOCOL.md](NODE_PROTOCOL.md)), and the node
  opens the request with **exactly that** AAD *node*, never falling back to the other name. (A node that tried both
  would be a free oracle: a buyer could seal to a guessed `<account>.<device>`, and a run that does not open is
  never charged.) Inside a sealed answer it reports as `servedBy` the name the request was bound to (or leaves
  `servedBy` out); it never puts its own configured name there.
- `GET /v1/sealing/keys` names another account's device by its alias when the node listed `seal-alias`. An older
  node (Android app 0.3.0, node-linux before the feature) opens only its real name, so the hub must still name it
  by that name there, or the request would not open; `market.requireSealAlias` (default off,
  `AIGW_MARKET_REQUIRE_SEAL_ALIAS`) leaves such nodes out of other accounts' offers instead. Everywhere else the hub
  uses the alias for every other account's device, old or new: `/v1/models` (`location` and `nodes`), `/v1/nodes`
  (only `name`, `reachable`, `online`, `models`, also with the `nodes:read` scope), the run answer's `servedBy`
  and the node names in its error messages, and the `node` of `/v1/wallet` holds.
- What only the node can fix: the `servedBy` **inside** the sealed answer (the hub cannot rewrite ciphertext). The
  Android app up to 0.3.0 writes the name the hub registered it under (`alice.tv`), node-linux likewise; a node
  with `seal-alias` writes the bound name or none. The Android app and node-linux after those releases list
  `seal-alias`, open with the run's `bind` only, and leave `servedBy` out of sealed answers.
- When to turn on `market.requireSealAlias`: when the nodes on your hub are new enough to list `seal-alias`. After that
  no seller name reaches a buyer at all. Clients need no change: they bind to whatever `node` the key list gives and
  match pins by device fingerprint as well as by name (§5).
- Direct tickets: `/v1/route` issues tickets for the caller's **own** devices only. Another account's device is
  relay only (sealed through the hub) in every market mode, the credits market and the older listing-priced
  market (credits mode off, self-hosted hubs) alike, so no ticket, real name or LAN address of another account's
  device reaches a buyer. Devices shared in a trusted group are relay only as well ([GROUPS.md](GROUPS.md)).
  Hosted hubs stay sealed only. There is no exception: a ticket would have to carry the device's real name,
  because the node checks the ticket's `node` against its own name.

### Per-buyer keys (market.perBuyerKeys)

Without per-buyer keys a seller device shows **the same identifiers to every buyer**: its alias (one value per
device), its job key `kid` and public key (the same for up to 8 days, §2), and the device public key and
fingerprint in the bundle (the same for the device's life, across pairings). Two buyers who compare what
`/v1/sealing/keys` gave them can tell they used the same device, and anyone who once links a fingerprint to a person
can recognise that device in every later offer. **Per-buyer keys** remove that common identifier. They are behind
a hub setting, `market.perBuyerKeys` (`AIGW_MARKET_PER_BUYER_KEYS`, default off); with it off nothing below happens
and every buyer gets the bundle and alias described above.

- **Pseudonym.** For each pair of buyer account and node key the hub computes a buyer pseudonym: 26 lowercase base32
  characters, the first 128 bits of HMAC-SHA256(*hub secret*, `"kinherd-buyer-pseudonym-v1"` ‖ 0x00 ‖ *buyer
  account id* ‖ 0x00 ‖ *node key id*), with the same secret as the aliases. It is the only thing about the buyer
  the node learns, and it differs per node key, so two sellers cannot match a buyer between their devices.
- **Node feature.** A node that lists **`per-buyer-keys`** (together with `seal-alias`) gets, the first time a
  buyer needs its bundle, `{"type":"jobKeyFor","buyer":"<pseudonym>","nonce":"<16 random bytes, base64>"}` and
  answers `{"type":"buyerJobKey","buyer","nonce","jobKey":{…},"sig":"<base64>"}` (or `"error"` instead of
  `jobKey`/`sig`), see [NODE_PROTOCOL.md](NODE_PROTOCOL.md).
- **Bundle `v` 2.** The same fields as v1; `sig` signs `"aigw-jobkey-v2\n" kid "\n" pub "\n" iat "\n" exp` with the
  device key the node derived for that pseudonym (`ed25519`). The version is part of what is signed, so a v1
  signature never verifies as v2 or the other way round. Clients verify, pin and seal to it exactly like a v1
  bundle (§5); the envelope, AAD and `bind` are unchanged.
- **Proof of possession.** `sig` of the answer is the per-buyer device key's signature over
  `"aigw-buyer-pop-v1\n" hub "\n" nonce "\n" buyer "\n" kid` (*hub* = the welcome's hub name, *nonce* = the
  jobKeyFor's). The hub refuses an answer that is not v2, does not verify, or whose kid or device key is the
  node's own, another buyer's on that node or another node's; it drops any `device.attestation` (a chain would link
  the keys to the device).
- **Derivation on the node** (nothing grows with the number of buyers): the per-buyer Ed25519 device seed is
  HMAC-SHA256(*long-term secret*, `"kinherd-buyer-device-v1"` ‖ 0x00 ‖ *pseudonym*), so it is stable across
  restarts and that buyer's pin keeps holding. Job keys come from a **job secret** made fresh by each process (a
  restart never reuses a job key: the replay cache is per process): the X25519 key of period *p* is
  HMAC-SHA256(*job secret*, `"kinherd-buyer-job-v1"` ‖ 0x00 ‖ *pseudonym* ‖ 0x00 ‖ *p* in decimal). Each buyer has
  its own **phase**, the first 8 bytes of HMAC-SHA256(*job secret*, `"kinherd-buyer-phase-v1"` ‖ 0x00 ‖
  *pseudonym*) as an unsigned big-endian integer modulo 604 800 (7 days in seconds): period *p* starts at the
  process start − *phase* + *p* · 7 days and its key is valid 8 days (`iat`, `exp`), so the previous period's key
  opens for one more day. The phase makes `iat` and `exp` differ between buyers (with one start time for all, they
  would date the node process and link the device), and it changes with every process. The long-term secret is, on node-linux, the device seed in `sealing.json`; on Android a
  non-exportable HMAC-SHA256 key in the Keystore (`aigw-sealing-buyers`) for the Keystore device key, or the seed
  of a software device key (a Keystore key that cannot be made or used turns per-buyer keys off, never quietly
  software). Nodes cache at most 256 buyers' derived keys and derive again when needed. The replay guard of §4 is
  shared by all keys (it keys on `enc`, unique per request).
- **Hub cache.** Bundles are kept per node connection, at most `market.perBuyerCache` (default 1024, least recently
  used out first), and asked for again when one has less than a day left; the previous one stays routable until it
  expires. A reconnect starts with an empty cache. A buyer's first request to a device waits for one extra round
  trip; `/v1/sealing/keys` asks all such devices in parallel within one `market.perBuyerTimeoutMs` (default 3000),
  and a node that does not answer in time is left out of that buyer's list, never shown with its own bundle. A
  failed request is not repeated for 30 s for that node and buyer. Requests are written with at most two at once
  per node, so one seller's slow nodes cannot delay another's.
- **Routing.** A sealed request from a buyer to such a device is routed only by a kid of that buyer's bundle
  (another buyer's kid or the node's own kid gives 409 `job_key_unknown`), and the run carries `"buyer"` and
  `"alias"`: the node opens it with that buyer's keys only, bound to that alias only.
- **Alias.** The buyer's alias for such a device is `dev-` and the first 80 bits (base32) of HMAC-SHA256(*hub
  secret*, `"kinherd-node-alias-v2"` ‖ 0x00 ‖ *node key id* ‖ 0x00 ‖ *node name* ‖ 0x00 ‖ *pseudonym*), used in
  every place listed under *Seller alias*: `/v1/sealing/keys`, `/v1/models`, `/v1/nodes`, `servedBy`, error
  messages and `/v1/wallet` holds (a hold of a device that is not connected uses the per-buyer alias too). The `price`
  of an answer to such a buyer has no `listing`: that number is the same for every buyer.
- **Unchanged:** the buyer's own devices and devices shared in a trusted group (real names, the node's own bundle),
  and nodes without the feature (the shared alias and their own bundle). `market.requirePerBuyerKeys`
  (`AIGW_MARKET_REQUIRE_PER_BUYER_KEYS`, needs `market.perBuyerKeys`) offers other accounts only devices with the
  feature.
- **Pinning** works per buyer: a buyer pins the per-buyer device key it was given, and a hub that swaps the device is
  still caught on that buyer's next run.
- **What the hub still learns:** everything it learns without the setting (it makes the pseudonyms, so it knows
  which buyer uses which device, when, sizes and timing). **What buyers lose:** any common identifier: two buyers
  cannot link a device from what they are given, and a device that pairs again (a new node key, so a new pseudonym,
  per-buyer device key and alias) starts unlinkable to its earlier identity. Not covered: a buyer's own runs to one
  device stay linkable to each other (that would need per-run keys, which lose pinning); and buyers who compare
  notes can still correlate a device by what is not an identifier: its price, its set of models, the times it is
  online, and the moment all its per-buyer kids change at once when the node process restarts.

**When to turn it on.** Older client libraries refuse v2 bundles, so update the clients first (Go `sealing`, Java
`Sealing`, Python `kinherd.sealing` accept them). Then `market.perBuyerKeys` gives per-buyer bundles for nodes that list
`per-buyer-keys` and the common bundle for older ones. When your nodes all list it, `market.requirePerBuyerKeys` leaves
the older ones out.

**Not chosen: per-run keys.** A pool of one-time job keys per node would unlink even one buyer's own runs, but the
one-time keys could not be signed by a device key the buyer sees (that would link them again), so only the hub
could vouch for them (a new trust assumption) or new cryptography would be needed, and pinning of other accounts'
devices would be lost.

### Limits

- The hub's `maxBodyMB` (default 10 MB) applies to the **envelope**; the node's own body limit to the inner body.
  The sealed overhead is 104 bytes + the content type.
- Envelopes over 64 MiB are refused by every implementation. A request envelope is at least 104 bytes.
- An answer through the hub must fit in one frame of 16 MiB ([NODE_PROTOCOL.md](NODE_PROTOCOL.md)). Base64 makes a sealed
  one a third larger, so it can hold about 12 MB; a Linux or Mac node answers a sealed 502 `internal` instead of a
  larger one.

## 4. Freshness and replay

- The node refuses a request whose `iat` is more than **300 s** from its own clock (400 `sealed_stale`). Clients
  with a doubtful clock can use the hub's `Date` header.
- The node remembers the `enc` of every request it opened until `iat + 600 s` and refuses a second one with the
  same `enc` (409 `sealed_replay`). `enc` is a fresh random X25519 key per request, so a duplicate is a replay.
  The cache is bounded (65 536 entries, expiring in order); when it is full of live entries the node answers 429
  `busy` instead of forgetting one. The hub limits sealed requests per key (`sealing.ratePerSec`, default 30,
  `AIGW_SEALING_RATE_PER_SEC`; 429 `rate_limited`) and per node for all keys together (`sealing.nodeRatePerSec`,
  default 80, `AIGW_SEALING_NODE_RATE_PER_SEC`; 429 `busy`), so no key and no set of keys can fill a node's cache
  (80/s × 600 s stays under its 65 536 entries).
- The cache lives in memory, so a node starts every process with a new job key (§2) and also refuses requests
  issued before its start minus 300 s.
- On a direct call the ticket's `jti` is in the AAD and the node's use counting applies as before.

Without this, the hub could replay a captured job to burn the buyer's credits or make the node redo work (it would
still learn nothing: the answer is sealed to the client's one-time key).

## 5. Getting and pinning a node's job key

**From the hub.** `GET /v1/sealing/keys?model=<id>` (any client key with the model in scope):

```json
{"model": "clip-l14-336", "keys": [
  {"node": "pixel-7-pro", "jobKey": { … bundle … }, "fingerprint": "<64 hex>", "short": "7c1e 0a59 d3b2 6f84 91ac",
   "task": "image-embedding"}]}
```

It lists the nodes this key may use for the model (own nodes, and other owners' listings it may use) that are online
and advertise a valid job key, in the hub's ranking order. `node` is the name to bind to (§3): another account's device
appears under its seller alias when it supports one (§3, *Seller alias*). `task` is what this node offers the model
for, which may differ between nodes; a hub before this field leaves it out. For a chat model the list leaves out the
Linux and Mac nodes that refuse sealed chats (§6, *Sealed chat*). Model not in scope or not served → 404
`model_not_found`. `/v1/route` direct candidates carry the same `jobKey` of their node.

In credits mode each entry also has its `price`, which holds for this key for 15 minutes ([CREDITS.md](CREDITS.md), "What
a key was told holds"); fetch the keys before the first run, and again on 409 `job_key_unknown`. `&bytes=<n>` says how
large the envelope will be: the body + its content type + 104. The list then has the devices within the key's limit for
that size; without it, or on a hub that does not know it, the list is made for a small request (up to 64 KiB).
When no device is left, the answer says why: 402 `max_price_exceeded` or `insufficient_credits`, 429 `busy` while every
device serves as many requests as it takes, or 429 `rate_limited` while they rest ([CREDITS.md](CREDITS.md#when-a-device-rests)).
Both 429 come with `Retry-After`. The list is empty where the hub has no reason to give,
such as devices without a job key.

**Verification by the client**, every time it uses a bundle: `kid` matches `pub`, `iat − 1 day ≤ now < exp`,
the signature verifies with `device.pub`, and the device fingerprint equals the pinned one. The bundle is
self-signed, so the first three checks alone prove nothing about *which* device answers: **the client libraries
fail closed**. Without a pin for the node they refuse (`job_key_unpinned`) unless the caller explicitly opts in to
trust on first use (Go `JobKey.Trust(now, "", true)`, Python `verify(trust_on_first_use=True)`, Java
`Sealing.trust(bundle, null, true)`), which returns the fingerprint for the caller to store as the pin. A pin, once
stored, always wins: a mismatch is refused even when TOFU is allowed. The hub's own check of a hello
(`Validate`) is only the first three.

**Choosing among the offered nodes** (Go `sealing.Client`, Python `run_sealed`): pins are looked up by node name and
also by device fingerprint (a pinned device that the hub now names differently is still the pinned one). When any
offered node is pinned, only pinned nodes are eligible and TOFU is not used at all, so a hub cannot steer a client to
a fresh, unpinned node by listing it first. From version 0.3.8 the Go client also goes on when a node refused before
it ran anything: on 409 `job_key_unknown` it fetches the keys once more, and then, as on a plain 415 from a node that
cannot open sealed chats, it takes the next trusted node. A node that the new list names with a price in credits is
asked a second time first. The runs of a `Batch` share the list and what one of them learnt from a refusal;
nodes on which the account's credits do not cover the whole batch are left out, which never leads from a pinned node to
an unpinned one ([CREDITS.md](CREDITS.md)). TOFU
applies only when no offered node is pinned, which is also its limit: **a caller that holds pins should keep TOFU
off**, because a hub that hides every pinned node would otherwise push a TOFU caller to a key of the hub's choosing.

**Unsealed answers**: a 2xx answer without `sealed` is refused (`sealed_invalid`), and so is an unsealed error
whose code only the node could produce after opening. Accepted plain errors are the pre-open codes of §7 and the
hub's own (`rate_limited`, `quota_exceeded`, `busy`, `timeout`, `unavailable`, `model_not_found`, `unauthorized`,
`insufficient_credits`, `budget_exceeded`, …; the lists in `sealing.PlainErrorCodes` / `PLAIN_ERROR_CODES`).

**Pinning**:
- *Nodes of a trusted group*: **out of band**. The node shows its short fingerprint (Android: the status screen,
  *Sealing key*; Linux and Mac: `kinherd-node status`), and the hub shows the same value for the owner's nodes
  (`GET /v1/nodes` → `sealing.short`). The member compares it with the node's owner in person or by a call, and stores
  `node → fingerprint`.
- *A stranger's node*: it cannot be compared. Nobody but its owner sees what it shows, and with `market.perBuyerKeys`
  each buyer gets another fingerprint. The buyer can only trust the first one and store it: later runs then go to that
  node or are refused. [PROXY.md](PROXY.md) says what this protects against and what not.
- *Own nodes*: trust on first use is acceptable (the owner trusts the hub that relays their own jobs anyway), but
  only as an explicit choice of the calling app, never a library default.
- A changed device key (reinstall, factory reset, a hub routing to a different device) means the pin fails:
  clients **refuse** (`job_key_mismatch`) and say so; they never re-pin silently. A stranger's node that was installed
  again has a new name as well, so it looks like one never met: `job_key_unpinned`.

The hub decides which node a client talks to; pinning is what makes "the right node" checkable.

## 6. Wire flow

### Relay

```
client  POST /v1/models/{id}/run   Content-Type: application/aigw-sealed   body = request envelope
hub     validates the header only (magic, version, kind = request, size), finds the online node whose current
        job key has that kid among the nodes this key may use for {id}; none → 409 job_key_unknown.
        Runs it on that node only: run {"contentType": "application/aigw-sealed", "bodyB64": <envelope>}.
        No content sniffing, no image check, no decoding; the body is never logged.
node    opens it (binding: its name, or its seller alias when run.bind = "alias"; run.model; jti ""), checks freshness and replay, validates and runs the inner
        body, and answers  result {"status": 200, "body": {"sealed": "<base64 response envelope>"}, "usage": …}
hub     → client: {"sealed": "…", "servedBy", "via", "path", "price", "charged", "usage"} (the usual metadata, outside
        the ciphertext; servedBy is the seller alias for another account's device, §3)
```

- Usage and billing come from what is outside the ciphertext: status, the node's `ms` (`Duration`), byte sizes,
  and `result.usage` (token counts the node reports in the clear, as today). The hub cannot check them against
  the content, exactly as for tokens today.
- Errors **after** the node opened the request: the HTTP status and a fixed `error.code` stay readable (the hub
  needs them: 429/503 retry, `model_not_found`), the detail is sealed:
  `{"error": {"code": "unsupported_media_type", "message": "sealed"}, "sealed": "<envelope with the full error object>"}`.
- Errors **before** opening are plaintext with these codes (status, code): 400 `sealed_invalid` (malformed,
  wrong binding, does not authenticate), 409 `job_key_unknown` (not the node's current or previous job key: fetch
  the keys again), 400 `sealed_stale`, 409 `sealed_replay`.
- Errors produced by the hub (quota, budget, `busy`, `timeout`) are as today.
- **Sealed chat** (non-streamed): for a chat model the inner content type is `application/json` and the inner body
  an OpenAI chat completion request (`messages`, `max_tokens`, sampling, `chat_template_kwargs`; no `model`, which
  the URL names; `stream` is ignored). The node runs it in one piece and seals its `chat.completion` answer; the
  token counts go out in the clear in `result.usage`. The hub applies the chat timeout (`openai.chatTimeoutSec`)
  and the token floor below. The node keeps its own chat rules (owner only for a chat model no signed package
  backs, its `maxTokens` cap, at most 400 tokens for another owner, revocation). A Linux or Mac node also holds the rules that the hub cannot check here:
  `n` is 1, and contents are text or inline `data:` images, at most 16 (else a sealed 400 `bad_request`).
- **Which nodes answer sealed chats.** The Android app, and Linux and Mac nodes newer than version 0.3.8, which list
  `sealed-chat` in their hello. Up to version 0.3.8 they answer a plain 415 before they open anything, so the request
  did not run and a client may try the next device. A hub newer than 0.3.8 does not name such a node in
  `/v1/sealing/keys` for a chat model; an older hub names it, and the client gets the 415. A new node answers behind an
  old hub too.
- Token accounting: the hub cannot read a sealed body, so it counts the `usage` the node reports; for models that
  count tokens (text tasks) a sealed run counts at least `openai.minChatTokens` in total, whatever the node reports
  (none, or 0/0).
- Only the native run API (`/v1/models/{id}/run`) accepts sealed bodies for now; `/v1/embed`, the OpenAI-compatible
  endpoints and the Anthropic-compatible endpoints refuse them (415). The Anthropic Messages API
  (`/anthropic/v1/messages`) and the OpenAI Responses API (`/openai/v1/responses`) are translated to chat completions
  **on the hub**, which needs the plaintext, so a sealed body there is refused with 415 before anything is read or
  reaches a node. Sealed chat runs on the native run API in one piece (above) and cannot be streamed: sealed runs never
  produce `chunk` frames. Sealed relay to devices shared in a trusted group works like any other relay (shared devices
  are relay only); usage and limits count from the node-reported `usage` and `ms` outside the ciphertext, and the hub's
  own usage estimate does not apply (it cannot read the body).

### Direct

Same envelope, `POST <node url>/v1/models/{id}/run`, `Authorization: Ticket …`, `Content-Type:
application/aigw-sealed`; AAD *jti* = the ticket's `jti`; the node answers the same JSON (`{"sealed": …}` plus
`servedBy`, `path`). Direct tickets are for the caller's own devices only (§3, *Direct tickets*). For a priced
ticket an older hub issued, the receipt's body hash ([DIRECT.md](DIRECT.md) §5) is the SHA-256 of the
**envelope**, so the hub still verifies every paid use without seeing the plaintext, and the `directUsage` report
carries that hash.

### Nodes without a job key

A sealed request for a model whose nodes advertise no job key gets 409 `job_key_unknown`; the hub never forwards a
sealed body to a node that did not advertise the kid. Sealing is opt-in per request, with three exceptions that answer an
unsealed job with 412 `sealing_required`: a hub in [hosted mode](SERVER.md#hosted-mode), other accounts' devices in
credits mode ([CREDITS.md](CREDITS.md)), and a chat with a model that only other accounts' phones have
([LLM.md](LLM.md), *Other owners*).

## 7. Error codes

| Status | Code | Who | Meaning |
|---|---|---|---|
| 400 | `sealed_invalid` | hub (header), node | not an envelope, wrong version/kind, does not open with this binding |
| 400 | `sealed_stale` | node | `iat` more than 300 s off |
| 409 | `sealed_replay` | node | this `enc` was already opened |
| 409 | `job_key_unknown` | hub, node | no node this key may use has a job key with that kid (or it rotated out) |
| 415 | `unsupported_media_type` | hub, node | a sealed body on an endpoint that does not take one; a sealed chat on a Linux or Mac node up to version 0.3.8 |
| — | `job_key_mismatch` | client library | the bundle's device key is not the pinned one (never sent on the wire) |
| — | `job_key_unpinned` | client library | no pin for this node and the caller did not opt in to TOFU (never sent on the wire) |

## 8. Versioning

- Envelope `version` 1 is this document. A node or client that sees another version answers or raises
  `sealed_invalid`; new versions get a new number and are advertised by a new bundle `v`.
- Job key bundle `v` 1, and `v` 2 for per-buyer keys (§3, the same fields under `"aigw-jobkey-v2…"`). Unknown
  fields in the bundle are ignored; the signed message never changes for a version.
- The reserved plaintext byte must be 0 in v1 (room for flags in a later version).

## 9. Test vectors

`server/sealing/testdata/vectors.json` (copies: `node-linux/internal/sealing/testdata/`,
`client/src/test/resources/sealing_vectors.json`, `sdk/python/testdata/sealing_vectors.json`; a Go test checks the
copies are identical). Generated by `sdk/python/gen_sealing_vectors.py`, whose HPKE core is first checked against
Go's accumulated RFC 9180 vector for this suite (1000 messages). Contents:

- `rfc9180`: RFC 9180 A.2.1 (base, X25519/HKDF-SHA256/ChaCha20-Poly1305): `skEm`, `skRm`, `enc`, `key`, `baseNonce`
  and the first three encryptions. Every implementation reproduces them.
- `jobKey`: fixed X25519 job key (`jobSk` = bytes 0x40…0x5f), Ed25519 device seed (0x60…0x7f), the bundle with its
  exact signature, fingerprint and short fingerprint.
- `jobKeyES256`: the same job key signed by a fixed P-256 key (signature verifies; ECDSA is randomised, so it is
  checked, not reproduced).
- `request` / `response`: a relay request (node `pixel-7-pro`, model `clip-l14-336`, empty jti) with fixed
  ephemeral and response keys, its exact envelope, and the exact sealed answer. Implementations that can fix the
  ephemeral key (Java, Python) reproduce both envelopes byte for byte; Go's `crypto/hpke` cannot be derandomised,
  so Go opens them and round-trips its own.
- `directRequest`: a direct request with DIRECT.md vector 1's `jti`; it must not open with an empty jti.

Negative checks every implementation runs: another node, model or jti does not open; one flipped bit anywhere
does not open; a response does not open with another request's pending state; a bundle with a changed field does
not verify; a wrong pin is refused; no pin is refused unless TOFU is requested explicitly.

## 10. Later: device key attestation

The hooks exist, nothing verifies them yet:
- Android generates the device key in the Keystore with an attestation challenge (the key id), and can add the
  chain as `device.attestation`. The hub will verify it against Google's roots and record `integrity`;
  clients will verify it themselves instead of trusting the hub's verdict.
- Linux nodes have no attestation: their device key is trusted because their owner is (pinning).
- Until then the bundle proves only "the holder of this device key", and pinning is the only defence against a hub
  that routes to a node of its choosing.
