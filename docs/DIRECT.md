# Direct connections (hub-assisted nearest path)

Normally every inference is **relayed**: client → hub → node WebSocket → node, and back. When the client and a node are
on the same LAN (the phone app at home, the TV in the living room), that detour only costs time, most of all when the
hub is reached through the internet. **Direct connections** let the client ask the hub *where* to go, get a
short-lived signed **ticket**, and call the node itself over HTTPS on the LAN. The hub stays in charge of who may
run what (keys, scopes, quotas, audit); it just isn't on the data path.

```
client ──POST /v1/route──▶ hub          (authenticated, scope-, quota- and credit-checked; issues tickets)
client ──HTTPS + ticket──▶ node (LAN)   (node verifies the ticket offline; client pins the node's cert;
                                          one ticket serves up to "uses" requests within its 60 s)
node   ──directUsage────▶ hub           (over the node's WebSocket; usage and audit as for relayed requests)
client ──POST …/run──────▶ hub          (fallback: the relay candidate, always last)
```

Implemented by the hub in `server/ticket` (format, verification helpers, test vectors), `server/internal/nodes`
(advertisements) and `server/internal/server/direct.go` (route API, usage ingest). The node and client side live
in the Android app and the client library. Wire frames: [NODE_PROTOCOL.md](NODE_PROTOCOL.md).

## 1. Ticket key

The hub has one active Ed25519 **ticket key**, generated on first start and kept in its database (table
`ticket_keys`). Its key id is the first 16 hex characters of SHA-256 of the raw 32-byte public key (as for
publisher keys). The WebSocket `welcome` carries it:

```json
{"type": "welcome", …, "tickets": {"keyId": "56475aa75463474c", "publicKey": "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="},
 "ticketKeys": [{"keyId": "56475aa75463474c", "publicKey": "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="}]}
```

`publicKey` is standard base64 of the raw 32-byte key. `tickets` is the key the hub signs with now; `ticketKeys`
lists every key a node should accept (the active one first, plus keys retired in the last 10 minutes). A node
trusts exactly these keys and only for tickets (never for recipes or packages).

**Rotation:** `POST /v1/admin/tickets/rotate` (admin key) retires the active key and creates a new one, which
signs from then on. The hub then sends every connected node a `tickets` frame with the same two fields
(`{"type":"tickets","tickets":{…},"ticketKeys":[…]}`); a node that does not handle it learns the new key on its
next welcome, and until then its tickets fail with an unknown `kid` and clients fall back to the relay.
`GET /v1/admin/tickets` lists the keys.

## 2. Node advertisement

A node that serves HTTPS on the LAN adds `direct` to its `hello` and `heartbeat` frames:

```json
"direct": {"endpoints": ["https://192.0.2.2:9443"], "certSha256": "<64 hex: SHA-256 of the DER certificate>",
           "subnets": ["192.0.2.0/24"]}
```

- `endpoints`: 1–8 `https://` URLs (no path, query or credentials), reachable from the LAN.
- `certSha256`: the leaf certificate the endpoints present (lower-case hex, colons tolerated). Clients pin it.
- `subnets`: 0–16 CIDR prefixes the node is directly reachable from (IPv4 /16 or longer, IPv6 /48 or longer).
- In a `heartbeat`, a missing `direct` keeps the previous advertisement; `"direct": {}` (or empty `endpoints`)
  withdraws it. An invalid advertisement is ignored as a whole (and logged).
- The hub keeps it per node, shows it to the admin (dashboard *Nodes*, `GET /v1/nodes` with the admin key) and
  never to client keys, not even with `nodes:read`.

## 3. Route API

```
POST /v1/route
Authorization: Bearer <client key>
{"model": "clip-l14-336", "version": "1", "preference": "balanced", "maxPrice": 0.02,
 "client": {"addrs": ["192.0.2.78"], "subnets": ["192.0.2.0/24"]}}
```

- `model` (required), `version` (optional: only nodes with that version are candidates), `client.addrs` (the
  client's own interface addresses, up to 16), `client.subnets` (optional, up to 16 prefixes, IPv4 /16 or
  longer and IPv6 /48 or longer, else 400; accepted for diagnostics but never used to select a node).
- `preference` (`cheapest` | `fastest` | `balanced`) and `maxPrice` (credits per request) are optional per-call
  overrides of the key's own settings for credits; `X-Max-Price` works too. In credits mode a price limit here can only
  lower the key's own, and without any limit the suggested price is the limit ([CREDITS.md](CREDITS.md)).
- Client keys only (admin and node keys: 403). The key's rate limit and daily quota apply as to any request
  (429 `rate_limited` / `quota_exceeded`): **the route call is one request, and every use of a ticket that the
  node reports is one more.** Tickets are **multi-use**: each is good for up to `uses` requests within its 60 s
  lifetime, where `uses` is `direct.ticketUses` (default 100) lowered to what the key's rate limit and daily
  quota leave after the route call, of which one route call takes **at most half**, **shared evenly among the
  answer's tickets** (but at least one each while the headroom covers that; fewer than one each → no direct
  candidates, relay only). These uses are **reserved** when the tickets are issued: until the
  node reports them or the ticket expires (`exp` + 30 s) they count against the key's rate limit and quota like
  requests already made, so concurrent route calls (or relay calls) cannot exceed the limits. Each reported use
  releases its reservation at once (a counted request then; a priced use without a valid receipt is released
  without counting). Because a route call reserves at most half of what is left, a client that drops a ticket
  early and asks again (a failed call, a cache cleared on a network change) or a second client of the same key
  still gets tickets while the first ticket's unreported uses are held, at halving sizes. Unused uses are
  released at expiry and never charged. A model outside the key's scope, not offered by any online node, or only
  on listings the key may not use (another owner's private node) is 404 `model_not_found` (indistinguishable, as
  on `/v1/models/{id}`); every visible listing above `maxPrice` → 402 `max_price_exceeded`; none affordable →
  402 `insufficient_credits`.
- On a hub with accounts the account's rate limit and daily quota hold for all its client keys together
  ([ACCOUNTS.md](ACCOUNTS.md#limits)), for direct requests too: `uses` is lowered to what the account has left as well, the
  uses that the tickets of one key hold are taken off what the account's other keys may do, and each reported use counts
  for the account. A team's rate limit works the same way. The account's `monthlyBytes` and `maxInFlight` count only
  requests through the hub.
- Reserved uses do not use up a daily quota. When they hold all that is left of it, other requests get 429 `rate_limited`
  with a `Retry-After` until the earliest ticket expires, and no `quota.reached` event goes out; `quota_exceeded` comes only
  when requests made fill the quota.

```json
{"model": {"id": "clip-l14-336", "version": "1"}, "reusable": true,
 "candidates": [
   {"type": "direct", "node": "pixel-7-pro", "url": "https://192.0.2.2:9443", "certSha256": "…",
    "ticket": "<compact token>", "expiresAt": "2026-11-18T10:01:00Z", "match": "subnet", "uses": 100,
    "price": {"credits": 0, "listing": null, "own": true}, "path": "direct-lan"},
   {"type": "relay", "url": "https://hub.example.com/v1/models/clip-l14-336/run", "price": {"credits": 0, "listing": null, "own": true},
    "path": "hub-public"}]}
```

**`path`** (hubs with the path indicator, [SERVER.md](SERVER.md#local-only-and-the-path-indicator)) says whether a
candidate stays on the LAN: `direct-lan` for an endpoint at a private address (RFC 1918, ULA, link-local),
`direct-public` otherwise, and for the relay `hub-lan` (this route call came over the LAN and the best node is
linked over the LAN) or `hub-public`. The Android client reports it as `Result.pathDetail()` / `isLocal()`; the
hub's audit log records reported direct uses as `direct-lan` when the client address the node saw is private.

**Local-only keys** (`"local": true` on the key) get only `direct-lan` candidates, plus the relay only when it is
`hub-lan`; with neither the answer is **409 `not_local`** with `X-AIGW-Path-Missing` (e.g. `client-lan,direct-lan`).
A local-only key may ask for the route over the public URL (the route call carries no image): its direct LAN
candidates are still offered, the relay is not.

**No direct candidates: `directUnavailable`.** When an answer has only the relay candidate it says why, so the
client can choose how long to skip direct:

```json
{"model": {"id": "efficientnet-lite4-int8", "version": "1.0.0"}, "directUnavailable": "quota_reserved", "directRetryAfter": 41,
 "candidates": [{"type": "relay", "url": "https://hub.example.com/v1/models/efficientnet-lite4-int8/run", "price": {"credits": 0.00015, "listing": 1}}]}
```

| `directUnavailable` | Meaning | Suggested client skip |
|---|---|---|
| `no_node_near` | no eligible node advertising `direct` is on this client's site / subnet (other network, the node's advertisement withdrawn, or the route request came from another public address than the node's hub connection) | back off over consecutive misses (the Android client: 5 s, 15 s, then 60 s; a direct answer resets it), because one answer can fall into the few seconds a node's listener restarts; re-route at once on a network change |
| `quota_reserved` | a near node exists, but the rate-limit / daily-quota headroom of the key, its team or its account is taken by requests and by uses reserved for tickets not yet reported | `directRetryAfter` seconds (when the oldest request leaves the rate window or the earliest reserved ticket expires; ≤ 90 s), else a few seconds |
| `insufficient_credits` | older hubs only (before direct tickets became own-devices only): a near priced node exists, but the available balance (credits not held) cannot cover one use of any ticket | `directRetryAfter` seconds (when the buyer's earliest direct hold releases its unused rest, ≤ ~3 min), else until a top-up |
| `disabled` | `direct.enabled` is off (or the hub has no ticket key) | long (minutes) |

The field (and `directRetryAfter`, an integer number of seconds, only for `quota_reserved` and
`insufficient_credits` and only when known) is absent whenever the answer has a direct candidate. Older hubs never
send it: treat its absence with no direct candidate as `no_node_near`.

**Direct candidates** are nodes that are online, approved (not pending), advertise `direct`, offer the model in a
state other than `error` (and the requested version, if any), and are near the client. **Same site is required:**
the node's last-seen public IP (the address its WebSocket came from) must equal the public IP of this route
request (e.g. the same home NAT). For IPv6 (no NAT: every device has its own address) a shared /64 counts only
together with a subnet match (one of the client's asserted addresses inside a subnet the node advertised), because
hosting, hotel and some carrier networks put many unrelated customers on one /64. Both rules apply unless `direct.allowCrossSite` is on (for clients that reach the LAN through a VPN from another
public IP). A node connected over IPv4 and a client over IPv6 (or the reverse) cannot be matched this way: with a
dual-stack hub (Cloudflare), the client should reach the hub over the same family as its nodes, or assert its LAN
addresses with `allowCrossSite` on. Then:

1. `match: "subnet"`: one of the node's advertised `subnets` contains one of `client.addrs` (with
   `allowCrossSite`, this is enough on its own);
2. `match: "site"`: same site without a subnet match.

Only **near endpoints** are offered: the node's IP-literal endpoints inside the subnet(s) that contain a client
address (subnet match), or inside any of its advertised subnets (site match). Host-name endpoints and endpoints
outside the node's own subnets are never offered, so a node without `subnets` covering its endpoints gets no
direct traffic. A node with no near endpoint is not a candidate.

Only the key owner's **own** devices get direct candidates. Another account's device is relay only, in every market mode
(credits market and the older listing-priced market alike): a ticket would hand the buyer the device's real name and LAN
address, and a priced request goes through the hub's relay, which sees what it costs and, for sealed bodies, carries
only ciphertext ([E2E.md](E2E.md) §3, *Direct tickets*). Devices shared through trusted groups are relay only too
([GROUPS.md](GROUPS.md)). The own devices are ordered by the buyer's preference (`balanced` by default), subnet before
site and the hub's usual ranking (`loaded` first, lowest EWMA latency, fewest in flight) breaking ties; at most
`direct.maxNodes` nodes (default 3). A node with several near endpoints yields one candidate per endpoint, all with the
**same ticket**: a use through one endpoint counts for all of them. Each candidate carries
`"price": {"credits", "listing"}` (`"own": true` and 0 for the buyer's own node; no `listing` when the buyer knows the
device by a name of their own, [E2E.md](E2E.md), *Per-buyer keys*) and, when the ticket is good for more
than one request, `"uses": N`; the answer then has `"reusable": true`. Priced tickets (issued only by older hubs, for
other owners' listings) also carried `"receiptKey"`: standard base64 of the 32-byte **private** seed of a fresh Ed25519
key pair the hub generated for this ticket; its public key is the ticket's `rpk`. The seed goes to the client only: it
is not in the ticket, never sent to a node, and the hub does not keep it (§5, *Receipts*). Free tickets (the buyer's own
nodes) have neither. The **relay** candidate (`<publicBase>/v1/models/<id>/run`) is always last, with the price of the
listing the relay would use first, so a client simply tries candidates in order. `expiresAt` is RFC 3339 UTC; the
optional `match` says why the node was chosen. With `direct.enabled: false` (or no ticket key) only the relay candidate
is returned.

**Calling a node directly:** `POST <url>/v1/models/<id>/run` with the image (or text) body and
`Authorization: Ticket <token>` (exactly this scheme; a ticket sent as `Bearer` is refused). With a
`receiptKey`, every call also carries `X-Use-Receipt` (§5, *Receipts*); the node refuses a call without a valid
one (401 `invalid_receipt`). The client pins
`certSha256` (no CA or host-name check).

**Sealed direct calls** ([E2E.md](E2E.md) §6): a direct candidate whose node advertises a job key carries it as
`jobKey` (the signed bundle). The client may send `Content-Type: application/aigw-sealed` with a request envelope
sealed to that key, binding node, model and the ticket's `jti`; the node answers `{"sealed": "…"}`. The receipt's
body hash is the SHA-256 of the envelope, so receipts and `directUsage` work unchanged over ciphertext.

**Client behaviour** (the client library): try the candidates in order with a **300 ms connect timeout**; on a
failure of a direct candidate before the node got the request (connect or TLS error, connect timeout) or on an error
answer (401 `invalid_ticket`, or any other non-200 answer from the node, including the node's own error answers)
fall through to the next candidate and finally to the relay, whose answer is final. When the request was sent but no
usable answer came back (read timeout, dropped connection), the node may have run and billed it: the client tries
no other node and not the relay (only the app's local fallback; older libraries went on with the next candidate).
**Reuse** a ticket (`reusable: true`) for up to `uses` requests to the same node and model, keeping the TLS connection
alive, until `expiresAt` (minus a few seconds of margin) or until the node answers 401 `invalid_ticket` ("ticket used
up"); then ask `/v1/route` again. A single-use ticket (no `uses`) is good for one request.

## 4. Ticket format

```
token   = base64url(payload) "." base64url(signature)
payload = UTF-8 JSON object (the exact bytes are signed; never re-serialise)
signature = Ed25519(ticket private key, payload bytes)        (64 bytes)
```

base64url is RFC 4648 §5 **without padding**. Tokens are at most 2048 characters.

| Field | Type | Meaning |
|---|---|---|
| `v` | int | format version, `1` |
| `kid` | string | ticket key id that signed it |
| `sub` | string | client key id (decimal) |
| `cn` | string | client key name |
| `node` | string | node name it is valid for (the `node` of the node's welcome) |
| `model` | string | model id it is valid for |
| `ver` | string | model version on that node |
| `jti` | string | 16 random bytes, hex (32 characters) |
| `iat` | int | issued at, unix seconds |
| `exp` | int | expires, unix seconds (`iat + 60`) |
| `uses` | int, optional | requests the ticket is good for (1–10000 accepted by nodes; the hub issues at most `direct.ticketUses` ≤ 1000). Absent = 1 |
| `price` | int, optional | agreed price per use in micro-credits (credits × 10⁶) when the buyer pays a market listing |
| `listing` | int, optional | the listing id that price comes from |
| `otherOwner` | bool, optional | the client key belongs to another owner than the node; such a ticket follows the revocation max-age rule ([REVOCATION.md](REVOCATION.md)). The hub issues tickets for the caller's own devices only, so it is false today |
| `rpk` | string, optional | receipt public key: standard base64 of a raw 32-byte Ed25519 key (priced tickets). When present, every use needs an `X-Use-Receipt` signed by it (§5) |

Verifiers must ignore fields they do not know (the Android node does: it reads the payload with
`JSONObject.opt*`), so these optional fields never break an older node. `price` and `listing` are informational
for the node; the hub settles at the price it recorded when it issued the ticket.

**Node verification** (`Authorization: Ticket <token>`), in this order: split on the single `.`, decode both parts, look up `kid` among the welcome's
`ticketKeys` (unknown → reject), verify the signature over the decoded payload bytes, then `v == 1`,
`now ≤ exp + 30 s` and `now ≥ iat − 30 s` (clock skew), `node` == its own name, `model` == the model of the request,
that `jti` has a use left: remember per `jti` how many requests it served (until `exp + 30 s`) and refuse once
that reaches `uses` (absent = 1), and finally, **when the ticket has `rpk`**, that the request's `X-Use-Receipt`
verifies against `rpk` for the next use (`seq` = uses served so far + 1) over the SHA-256 of the body received
(§5, *Receipts*). Ticket failures → 401 `{"error":{"code":"invalid_ticket","message":"…"}}` ("ticket used up" for
use `uses + 1`), as is a missing ticket or one sent with another scheme than `Ticket`; a missing or invalid
receipt → 401 `{"error":{"code":"invalid_receipt","message":"…"}}`. Only a request that passes every check
consumes a use, before the node runs the model; the use's number (1 … `uses`) is the `seq` the node reports.
Reference implementation: `ticket.Verifier` (`UseWithReceipt` returns the `seq`) in `server/ticket/ticket.go`.

### Test vectors

Ed25519 is deterministic, so these are exact. Key seed (32 bytes, hex):

```
000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f
```

Public key (base64) `A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=`, key id `56475aa75463474c`.

**Vector 1.** Payload bytes (no spaces, this field order):

```
{"v":1,"kid":"56475aa75463474c","sub":"7","cn":"photo-app","node":"pixel-7-pro","model":"clip-l14-336","ver":"1","jti":"00112233445566778899aabbccddeeff","iat":1767225600,"exp":1767225660}
```

Token:

```
eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiNyIsImNuIjoicGhvdG8tYXBwIiwibm9kZSI6InBpeGVsLTctcHJvIiwibW9kZWwiOiJjbGlwLWwxNC0zMzYiLCJ2ZXIiOiIxIiwianRpIjoiMDAxMTIyMzM0NDU1NjY3Nzg4OTlhYWJiY2NkZGVlZmYiLCJpYXQiOjE3NjcyMjU2MDAsImV4cCI6MTc2NzIyNTY2MH0.7LjV10njCTTZzWgrbQskA_DOJgjDouwN7tTu2Ge-u7ymjl2VT5YS-6vk-BjQLg985kTwmYlbbsr_2lZpST4iAg
```

Valid for node `pixel-7-pro`, model `clip-l14-336`, at unix times 1767225570 … 1767225690.

**Vector 2.** Payload bytes:

```
{"v":1,"kid":"56475aa75463474c","sub":"42","cn":"home-assistant","node":"tv","model":"efficientnet-lite4","ver":"2","jti":"ffeeddccbbaa99887766554433221100","iat":1798761600,"exp":1798761660}
```

Token:

```
eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiNDIiLCJjbiI6ImhvbWUtYXNzaXN0YW50Iiwibm9kZSI6InR2IiwibW9kZWwiOiJlZmZpY2llbnRuZXQtbGl0ZTQiLCJ2ZXIiOiIyIiwianRpIjoiZmZlZWRkY2NiYmFhOTk4ODc3NjY1NTQ0MzMyMjExMDAiLCJpYXQiOjE3OTg3NjE2MDAsImV4cCI6MTc5ODc2MTY2MH0.GAvha6HZMP8twrsS1DA4gdfIkAr-1aOQcTsWdG19OlSVgogYDa0w2AoZM3oqM9z9IKVWEef7phYmha0q1J2fCA
```

**Vector 3** (multi-use and priced). Payload bytes:

```
{"v":1,"kid":"56475aa75463474c","sub":"9","cn":"bob-app","node":"tv","model":"efficientnet-lite4","ver":"2","jti":"0123456789abcdef0123456789abcdef","iat":1798761600,"exp":1798761660,"uses":100,"price":132,"listing":4}
```

Token:

```
eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiOSIsImNuIjoiYm9iLWFwcCIsIm5vZGUiOiJ0diIsIm1vZGVsIjoiZWZmaWNpZW50bmV0LWxpdGU0IiwidmVyIjoiMiIsImp0aSI6IjAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVmIiwiaWF0IjoxNzk4NzYxNjAwLCJleHAiOjE3OTg3NjE2NjAsInVzZXMiOjEwMCwicHJpY2UiOjEzMiwibGlzdGluZyI6NH0.-hPzS8ZhkJH_BJQkVzP8juFUwdOR_Fky8mPov3opRwRK50OoFloV8qSWcLl81_D_7pRxCJQ9rHX7KAR9IbW6AQ
```

Good for 100 requests on node `tv`, model `efficientnet-lite4` (seq 1 … 100); the 101st is refused.

**Vector 4** (priced, with a receipt key; the receipt vector below uses its seed). Payload bytes:

```
{"v":1,"kid":"56475aa75463474c","sub":"9","cn":"bob-app","node":"tv","model":"efficientnet-lite4","ver":"2","jti":"0123456789abcdef0123456789abcdef","iat":1798761600,"exp":1798761660,"uses":100,"price":132,"listing":4,"rpk":"Kay64UG8yvCyLhqU000LxzYeUm0L/hLIl5S8kyKWbdc="}
```

Token:

```
eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiOSIsImNuIjoiYm9iLWFwcCIsIm5vZGUiOiJ0diIsIm1vZGVsIjoiZWZmaWNpZW50bmV0LWxpdGU0IiwidmVyIjoiMiIsImp0aSI6IjAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVmIiwiaWF0IjoxNzk4NzYxNjAwLCJleHAiOjE3OTg3NjE2NjAsInVzZXMiOjEwMCwicHJpY2UiOjEzMiwibGlzdGluZyI6NCwicnBrIjoiS2F5NjRVRzh5dkN5TGhxVTAwMEx4elllVW0wTC9oTElsNVM4a3lLV2JkYz0ifQ.mjSV8vT2A1p8jX6YdfNk2M8iC1pKB2-f-0a_aA09MEapvOBIZVB_fe4jWfIlmF82985hike9-UFmC9PgTRAgDw
```

Negative checks worth mirroring (`server/ticket/ticket_test.go`): vector 1 at `exp + 31` → expired, at `iat − 31` →
not yet valid; vector 1 for model `efficientnet-lite4` → wrong model; vector 1 on node `tv` → wrong node; vector 1
twice → replay; one flipped signature bit → bad signature; payload of another ticket with vector 1's signature →
bad signature.

## 5. Usage accounting

The node reports what it served for tickets over its WebSocket, batched (e.g. every few seconds or 32 items, and
whatever is left before closing):

```json
{"type": "directUsage", "items": [
  {"jti": "00112233445566778899aabbccddeeff", "seq": 1, "sub": "7", "model": "clip-l14-336", "status": 200, "ms": 41, "bytes": 182344, "at": 1767225605,
   "receipt": "1.<base64url Ed25519 signature>", "bodySha256": "<64 hex>"}]}
```

- `receipt` is the client's `X-Use-Receipt` header of that request, verbatim (absent when it sent none), and
  `bodySha256` the lower-case hex SHA-256 of the request body the node received (see *Receipts* below).
- `seq` is the use number of the ticket (1 … `uses`, assigned by the node in the order it accepted them; a
  single-use ticket reports 1, and a missing `seq` counts as 1). A multi-use ticket appears once per use.
- `status` is the HTTP status the node answered, `ms` its handling time, `bytes` the request body size, `at` unix
  seconds (an RFC 3339 string is accepted too; missing → arrival time). Optional extra: `ip` (the client's LAN
  address as the node saw it). At most 512 items per frame.
- The hub matches each item to the ticket it issued (by `jti`, for this node and model; it keeps issued tickets in
  table `direct_tickets` for two days), refuses a `seq` outside 1 … `uses`, and records each `(jti, seq)` once
  (table `direct_uses`): an audit entry (`method` POST, `endpoint`
  `/v1/models/<id>/run`, `node`, `status`, `ms`, `bytesIn`, `requestId` = `jti`, `source: "direct"`), the
  per-day usage aggregates (`direct`, `directErrors`, `directBytesIn`, `directAvgMs` beside the relay counters),
  `last_used_at` of the key, and the metrics `aigateway_direct_requests_total{node,model,status}` /
  `aigateway_direct_seconds_total{node,model}`. Unknown, foreign or already reported `(jti, seq)`s are ignored, so
  a node may safely resend a batch after a reconnect. A pending node's reports are ignored.
- **Quotas:** the route call is one request (its audit entry has `source: "ticket"`; per-day usage adds one
  request, one *route* and the number of tickets issued). Each recorded use turns one reserved use into a counted
  request in the rate window and daily quota of the key and its account (and adds to `requests` in the usage table, so it survives a
  restart; reservations themselves live in memory and are dropped by a restart). The usage page shows relay requests (requests − routes − direct),
  tickets and direct uses apart.
- **Credits** (priced tickets; this hub issues none, but it still settles the ones an older hub
  issued before an upgrade, and nodes keep the receipt checks below): issuing reserves `uses × price`; each reported
  use **with a valid receipt** and a 2xx status captures the agreed price (plus any per-second price for its `ms`, never more than the
  ticket's `price`), a failed use captures nothing, and what is left is refunded once every use was reported or
  when the hold expires (`exp` + `market.holdGraceSeconds`, default 120 s; swept at hub start and every 30 s). A use
  reported after that is still recorded and counted, and is charged afresh from the buyer's wallet only if its
  receipt verifies, it succeeded and the wallet covers it.

### Receipts

Usage reports come from the node, which is paid for them, so for priced tickets the **buyer** signs every use,
and the node checks the signature **before** it serves.

1. At issue the hub generates a fresh Ed25519 key pair per priced ticket: the public key goes into the signed
   payload as `rpk` (so the hub's ticket signature covers it), the 32-byte private seed to the client as the
   candidate's `receiptKey`. The hub does not store the seed; it never reaches a node.
2. For every direct call the client sends

   ```
   X-Use-Receipt: <seq> "." base64url( Ed25519-sign( receipt key, UTF-8( jti "." seq "." sha256hex(request body) ) ) )
   ```

   - `seq`: the client's count of requests sent with this ticket, starting at 1 (decimal, no leading zeros);
   - `jti`: the ticket's `jti`; `sha256hex(request body)`: lower-case hex SHA-256 of the exact body bytes sent;
   - the signature is the 64-byte Ed25519 signature, base64url without padding.
3. The node verifies it with `rpk` before running the model: `seq` must be the ticket's next unused use and the
   signature must match the hash of the body it received. Otherwise it answers 401 `invalid_receipt` and the
   use is not consumed (so a client that lost count asks `/v1/route` for a new ticket).
4. The node reports the use with `seq`, the header verbatim as `receipt`, and `bodySha256`. The hub verifies the
   signature again with the ticket's `rpk` before charging: **a priced use without a valid receipt is not
   charged and not counted against the buyer's quota**; it is recorded as unverified (audit `source:
   "direct-unverified"`, the `unverified` count in the seller's earnings, metric
   `aigateway_direct_unverified_total{node,model}`) and never paid.

Tickets without `rpk` (free: the buyer's own nodes) need no receipt. Reference: `ticket.NewReceiptKey`,
`ticket.Receipt`, `ticket.VerifyReceipt` (`server/ticket/receipt.go`).

**Receipt vector.** Receipt key seed (hex) `202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f`, so
`rpk` = `Kay64UG8yvCyLhqU000LxzYeUm0L/hLIl5S8kyKWbdc=` (vector 4); `jti` `0123456789abcdef0123456789abcdef`, seq `1`, body `hello`
(SHA-256 `2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824`); signed message
`0123456789abcdef0123456789abcdef.1.2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824`:

```
X-Use-Receipt: 1.4VfiqOYEaknkKBZJkN5NcglGT5Of61SVvkbdtSyGXn_zRk0_cJdtCaDrNTDGwg2tDhQdnmV1tECxMuOyBlCzAw
```

The same receipt for seq 2, another `jti`, another body hash or another key is refused.

## 6. Threat model

| Threat | Mitigation |
|---|---|
| Someone without a key gets tickets | `/v1/route` needs an authenticated, enabled client key with scope for the model; revoked keys stop at once. |
| A key exceeds its limits through direct calls | the uses of a route call's tickets together never exceed the rate-limit and daily-quota headroom of the key, its team and its account, and they are reserved atomically at issue (counted like requests until reported or expired), so concurrent route calls cannot mint more uses than the limits allow; every reported use is counted. Tickets are short-lived and bound to one node and one model. |
| A ticket is stolen (logs, shoulder-surfing a proxy) | it is good for **up to `uses`** requests (default 100) on **one** node for **one** model within ~60 s (+30 s skew), only from a network that can reach that node, and only while its legitimate holder has not used them up; a priced ticket is useless without its receipt key (the ticket only carries the public half), since the node refuses unreceipted calls. Lower `direct.ticketUses` to shrink this window. |
| Replay of a captured ticket | the node counts uses per `jti` until it expires and refuses use `uses + 1`. |
| A LAN attacker impersonates the node (ARP/DNS spoofing, rogue Wi-Fi) | the client pins `certSha256` from the hub (over the authenticated hub connection), so a different server's TLS handshake fails; the attacker could at most drop traffic, and the client falls back to the relay. |
| A LAN attacker reads traffic | TLS to the pinned certificate. |
| A client lies about its addresses to learn LAN endpoints | asserted addresses only count inside a node-advertised subnet, asserted subnets never select a node (and over-wide ones are refused), and the client must come from the node's public IP (same site) unless `direct.allowCrossSite` is on. Only near endpoints are disclosed. |
| A client key learns node addresses | only nodes in its candidates (models in scope, same site), and only their near endpoints; `GET /v1/nodes` never shows `direct` to client keys. |
| A malicious node inflates someone's usage or charges | it cannot invent paid uses: each needs the buyer's receipt, an Ed25519 signature by a private key the node never sees, over that ticket, use number and request body; reports without one are recorded as unverified and not paid. Every use is also bound to a ticket issued to that node, once per `(jti, seq)`, at most `uses` per ticket and at most the ticket's price. It can still serve a wrong answer for a receipted request (result verification is future work). |
| A buyer gets paid service without paying | the node verifies the receipt against the ticket's `rpk` before it serves and refuses (401 `invalid_receipt`) a call without one, so every served priced use carries a signature the hub accepts. |
| A buyer denies a use it made | a valid receipt for `(jti, seq, body hash)` can only come from the holder of the receipt key's private half, i.e. the buyer: a receipted use is charged. |
| A forged ticket | Ed25519 with the hub's private key, which never leaves the hub's database; rotate it with `POST /v1/admin/tickets/rotate`. |
| Hub database theft | exposes the ticket private key (as it exposes the audit log): rotate after restoring from an untrusted backup. |

A model switched off by a signed revocation list ([REVOCATION.md](REVOCATION.md)) gets no tickets, and a node
refuses a ticket for a model the list names or that it does not serve. A ticket for another owner (`"otherOwner":
true`, optional, ignored by older nodes) follows the node's max-age rule: refused while its list is missing or stale.

What direct connections do **not** protect: once a node holds the request body it sees it, exactly as with the
relay; and the node must keep its TLS private key on the device. End-to-end sealing ([E2E.md](E2E.md)) keeps the body from the hub
on the relay; it does not hide it from the node.

## 7. Configuration

| Key | Env | Default | Meaning |
|---|---|---|---|
| `direct.enabled` | `AIGW_DIRECT_ENABLED` | `true` | issue tickets; off → `/v1/route` returns only the relay |
| `direct.maxNodes` | `AIGW_DIRECT_MAX_NODES` | `3` | direct nodes per route answer (1–16) |
| `direct.allowCrossSite` | `AIGW_DIRECT_ALLOW_CROSS_SITE` | `false` | offer subnet matches to clients from another public IP |
| `direct.ticketUses` | `AIGW_DIRECT_TICKET_USES` | `100` | requests one ticket is good for within its 60 s lifetime (1–1000) |
