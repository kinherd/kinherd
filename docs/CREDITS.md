# Credits

Credits are an optional module, off by default. A self-hosted hub does not need them; the older mode without a price
table is paused.

While the module is off, no request ever costs anything, and the menus of the dashboard and the account pages do not show
it. These routes then answer `403 market_disabled`: `/v1/credits` and below, `/v1/admin/credits` and below except
`/prices`, `/v1/earnings` and `/public/v1/market`. `/v1/listings` ([pausing a model](SERVER.md#pause-one-model-on-one-device)),
`/v1/wallet` and `/v1/spend` answer on every hub. *Paused* means that the older mode still runs when somebody turns it on,
and gets no new work: this page describes the mode with a price table.

Credits let accounts on one hub use each other's devices. A request that runs on another account's device costs
credits, which that device's owner earns; requests on your own devices, and on devices shared with you in a trusted
group ([GROUPS.md](GROUPS.md)), are always free. Credits are a usage allowance inside one hub: the hub has no way
to buy them and no way to pay them out.

Both modes share the wallet, the holds, the double-entry ledger and the fee (`internal/credits`,
`internal/store/market.go`), and the listings (`internal/store/listings.go`). The price-table mode adds:

- **price-table mode** (`market.priceTable`): the operator pushes one table of suggested prices per model and size
  class, and the owner of a device may ask more or less ("Who sets the price");
- a **sealed-only market in hosted mode**: `market.enabled` is allowed with `hosted: true`, and every priced path
  takes sealed requests only;
- **append-only entries** (`credit_entries`) in the shape owners and the operator see them, written in the same
  transaction as the ledger movement they describe;
- **pending earnings**, per-owner and per-pair **earn caps**, **freezes** and **canary probe** results;
- `credits.*` **events** on the existing outbox, signed webhook and pull feed;
- an **owner API** (`/v1/credits`) and an **account page** (`/account/credits`).

## Configuration

| Key | Env | Default | Meaning |
|---|---|---|---|
| `market.enabled` | `AIGW_MARKETPLACE` | off | the cross-owner market |
| `market.priceTable` | `AIGW_MARKET_PRICE_TABLE` | off | suggested prices from the pushed table; owners may set their own (required in hosted mode) |
| `market.feePercent` | `AIGW_MARKET_FEE_PERCENT` | 15 | fee of every settlement; nobody can spend it ("Holds") |
| `market.minPrice`, `market.maxPrice` | `AIGW_MARKET_MIN_PRICE`, `…_MAX_PRICE` | 0.0001, 1 | bounds of every table price, and of what an owner may ask for a small request |
| `market.modelLimits` | | none | the same bounds for one model, `{"<model>": {"min", "max"}}`: they replace both |
| `market.earnPendingHours` | `AIGW_MARKET_EARN_PENDING_HOURS` | 0 | an earn stays pending this long (0: available at once) |
| `market.earnPendingYoungDays` | `AIGW_MARKET_EARN_PENDING_YOUNG_DAYS` | 0 | the pending window while the seller's account is young |
| `market.youngAccountDays` | `AIGW_MARKET_YOUNG_ACCOUNT_DAYS` | 0 | an account is young until this age |
| `market.maxEarnPerDay` | `AIGW_MARKET_MAX_EARN_PER_DAY` | 0 | credits one owner earns per UTC day (0: no cap) |
| `market.pairSharePercent` | `AIGW_MARKET_PAIR_SHARE_PERCENT` | 0 | share of that cap one buyer can pay one seller per day |
| `market.nodeInFlight` | `AIGW_MARKET_NODE_IN_FLIGHT` | 0 | other owners' requests one node serves at once (0: no extra cap) |
| `market.requireSealAlias` | `AIGW_MARKET_REQUIRE_SEAL_ALIAS` | off | offer other accounts' devices only when they bind sealed requests to their seller alias ("Seller privacy") |
| `market.perBuyerKeys` | `AIGW_MARKET_PER_BUYER_KEYS` | off | per-buyer job keys, device keys and aliases for other accounts' devices that list `per-buyer-keys` ("Seller privacy") |
| `market.requirePerBuyerKeys` | `AIGW_MARKET_REQUIRE_PER_BUYER_KEYS` | off | with `market.perBuyerKeys`: offer other accounts only devices with per-buyer keys |
| `market.perBuyerCache` | `AIGW_MARKET_PER_BUYER_CACHE` | 1024 | per-buyer bundles kept per node connection |
| `market.perBuyerTimeoutMs` | `AIGW_MARKET_PER_BUYER_TIMEOUT_MS` | 3000 | how long a buyer's first request to a device waits for its per-buyer bundle |
| `market.requirePackageDigest` | `AIGW_MARKET_REQUIRE_PACKAGE_DIGEST` | off | offer other accounts' devices only when they say which signed package they run ("Only the hub's packages") |

Credits mode is `market.enabled` and `market.priceTable` together. In hosted mode (`hosted: true`) the market is
allowed only in credits mode: startup refuses `market.enabled` without `market.priceTable`.

## Size classes and prices

A request's size class comes from its body size (for a sealed request, the envelope): `S` up to 64 KiB, `M` up to
1 MiB, `L` above. Tokens are not used: nodes report them and nothing signs them.

`PUT /v1/admin/credits/prices` (scope `credits:prices`) stores a table:

```json
{
  "version": "2026-11-23.1",
  "effectiveAt": "2026-11-24T00:00:00Z",
  "sizeMultipliers": {"S": 1, "M": 4, "L": 16},
  "maxPrice": 100,
  "welcomeGrant": 20,
  "models": {"stub-embed": 1, "clip-vit-b16": 2}
}
```

- `models` maps a model id to its base price per request in credits, which is what a small one costs while `S` is 1. The
  price of class `c` is `min(base × sizeMultipliers[c], maxPrice)`.
- Every resulting price, and `maxPrice`, must lie within `market.minPrice..market.maxPrice`. Multipliers are whole
  numbers with `S ≤ M ≤ L`. Unknown fields are refused. `effectiveAt` defaults to now.
- `welcomeGrant` is what a new account receives (0: nothing), once per account (ref `welcome:<owner>`).
- A table applies to holds placed at or after its `effectiveAt`; a hold keeps the price it was reserved at.
- Pushing the same `version` with the same content again answers `200` with `"duplicate": true`; the same
  `version` with other content is `409 conflict`. A push without `effectiveAt` of a version that is already stored
  keeps the stored `effectiveAt`, so pushing an unchanged table again is a duplicate.
- A push is accepted while credits mode is off, so a table can be in place before the mode is turned on. Every
  stored version records one `credits.prices` event.

Answer: `200 {"version", "effectiveAt", "duplicate", "prices": {"<model>": {"S", "M", "L"}}}`.
`GET /v1/admin/credits/prices` (scope `credits:read`) answers the current table in the same form plus `"tables"`
(the newest ten versions with their `effectiveAt`).

A model the current table has no price for is not for sale: `visibility: "market"` is refused for it (`400`), unless
the listing is on the market already and the change leaves it paused. A listing that is already on the market is not
offered until the table has the model again. Its owner can pause and resume it meanwhile with `enabled` alone.

## Who sets the price

The owner of a device sets the price of a small request (size `S`) for each model it shares; the table is the
suggestion. `M` and `L` cost as many times more as in the table, and never more than its `maxPrice`. With the table
above, 12 for `clip-vit-b16` means 12, 48 and 100.

- **Setting it:** `PUT /v1/listings` with `{"node", "model", "price"}` ([SERVER.md](SERVER.md#credits)), or the account
  page. `0` follows the suggested price, also when the table changes later; a new listing starts there. An old one may not
  ("Prices stored before"). `pricePerSecond` is not used in this mode and stored as 0. A price can be set before the
  device is shared. A change touches only the fields it names, so of two at the same moment neither undoes the other.
- **Sharing it:** `"visibility": "market"` in the same request, `"private"` takes it back. A chat model that only
  its owner can use ("Account page") cannot be put on the market (`400 bad_request`). One that was shared before can still be paused (`"enabled": false`), resumed (`"enabled": true`) and made private.
- **Bounds:** a new price must be 0, exactly the suggested one, or between the model's lowest and highest price
  (`market.modelLimits`, else `market.minPrice` and `market.maxPrice`; never above the table's `maxPrice`) with at most
  two digits that count: 12, 4.5, 0.03 and 100 are fine, 7.31 is not, because an odd number would make a device easy to
  recognise. Anything else is `400 bad_request` and changes nothing.
- **Bounds that change later:** a stored price stays as it is, and the nearest allowed one applies. The device can still
  be switched on and off; when it is switched on with a price below the lowest allowed one, it follows the suggested price
  from then on.
- **One fixed price for a model:** give it the same `min` and `max` in `market.modelLimits`, and make that number the
  table's price of a small request. The operator keeps the two equal.
- `GET /v1/listings` says what the table suggests: `suggestion.price`, the bounds as `platformMin` and `platformMax`, and
  an empty `latencySource`, because nothing was measured for it. `GET /v1/credits` and the admin routes show the
  table: suggested prices, not what one device asks. `GET /public/v1/market` has the lowest, middle and highest price
  owners ask now for a small request, per model and without names. Like "On offer now" on the account page it
  leaves out what no account outside the groups of a device's owner can get: a device that is frozen, rests for everybody
  or has no sealing key, one whose owner may not earn that much today, a revoked model, a model that is not one of the
  hub's packages ("Only the hub's packages"), a chat model on a node that refuses sealed chats, every device while the
  hub's revocation list is out of date, and a device that does not apply that list or lacks what
  `market.requireSealAlias` or `market.requirePerBuyerKeys` asks for. `/public/market` shows the same as a page, for every size and next to the suggested prices, without the test
  model `stub-embed`. Without credits mode it answers 404.

The price is for one request. It does not go by the length of a chat answer: nodes report tokens and nothing signs them.
An answer for another owner has at most 400 tokens ([LLM.md](LLM.md), "Shared serving"). A device
that asks more for a small request than one buyer may pay its owner per day (`market.pairSharePercent` of
`market.maxEarnPerDay`) is never offered, so keep the highest price below that.

### What a buyer pays at most

Each client key has a **limit** per request:

- its own (`maxPrice`, on the account page or with `PATCH /v1/admin/keys/{id}`), or the `X-Max-Price` header of a
  request, which `GET /v1/sealing/keys` and the run both take. When both are there, the **lower** one counts: a program
  cannot go above its key's limit.
- neither: the **suggested price** of the model and the request's size class. So a program that knows nothing of owners'
  prices never pays more than the table says, and less where an owner asks less. A key that may pay more needs a limit,
  or its program a header.

One limit counts for every model and every size. 0 means only devices that cost nothing. The price of a request
depends on its size, so tell the hub how large it will be: `GET /v1/sealing/keys?model=<id>&bytes=<n>`, with the bytes
of the sealed body (the envelope, [E2E.md](E2E.md)). Without `bytes` the list is made for a small request. A device above
the limit for that size is left out. When all of them are, and there is no free device:

```
402 max_price_exceeded
{"error": {"code": "max_price_exceeded", "message": "<model> costs <price> credits per request (size <class>) on the
cheapest shared device, more than the suggested price of <price>; to allow more, set a limit for this key"}}
```

(or `… more than your limit of <limit>`). A run gets the same code when its own size costs more than its limit, before
anything is held.

### What a key was told holds

A key that `GET /v1/sealing/keys` told a price pays at most that price on that device for the next **15 minutes**,
whatever its owner, the operator or a new table changes meanwhile. A lower price counts at once.

| Since the list | Answer to the run |
|---|---|
| the price fell | the lower price |
| the price rose, and the list is less than 15 minutes old | the price it was told, also when the new one is above the key's limit |
| the suggested price fell below it, and the list is less than 15 minutes old | the price it was told; a limit of the key's own, or a header, counts as it is now |
| the price rose, and the list is older | `409 job_key_unknown`: nothing is held or charged, fetch the keys again |
| the key never fetched the keys, the hub was restarted, or the key's account was disabled and enabled again | the same 409 |
| the device was free for this key (a [group](GROUPS.md) share that ended) | the same 409, however old the list is. For 15 minutes the device is not in the key's list either; after that it is listed with its price |

Clients that fetch the keys for each request, or again after a `job_key_unknown`, need to do nothing. Several answers
within 15 minutes may name different prices to one key; the lowest of them counts.

The hub remembers this in memory, per client key. Three cases are left where a program can pay more than the list it
still holds says, all with **two programs that share one key**: one of them uses a list older than 15 minutes; the hub was
restarted (or had to forget, at 100,000 entries) and the other program has fetched the new price since; or the operator
gave your own device to another account, which sells it, and the other program has fetched its price since. The key's
limit, or the suggested price, holds in all of them. To rule them out, give each program its own key, or send the price
you saw as `X-Max-Price` with the run.

### Prices stored before

A hub without credits, one in the older mode, and a hub from before owners could set prices may hold numbers in `price`
that nobody was charged on a hub with a price table. They count as soon as this hub has credits:

- A device that goes on the market without a new price follows the suggested one when its number is below the lowest
  allowed price or has more than two digits that count. Any other number counts as its owner's price. A number sent back
  as it was is not a new price: the app before 0.3.8 does that.
- For a device that is on the market already every number counts, and the nearest allowed price applies.

So before you update a hub with credits, or turn credits on, read `GET /v1/listings?owner=<id>` for each account and set
the prices nobody meant to 0 with `PUT /v1/listings`. While credits are off, a device that is on the market takes the 0
only together with `"visibility": "private"`; its owner shares it again afterwards.

### Going back to an older hub

A hub from before owners could set prices opens the same database, but it charges the table's price, whatever an owner
or a list said, and there a header can go above a key's limit. So start it with the market off (`AIGW_MARKETPLACE=off`);
own devices and groups work at once. Wait 15 minutes, until no list from the newer hub is in use, then turn the market
on. Owners' prices do not count there, and an owner who switches a device there sets its stored price to 0.

## Routing

For a buyer's key (reach `market`) and a model, the hub offers devices in three tiers, each ordered by the key's
routing preference:

1. the buyer's own devices: free;
2. devices shared with the buyer in a trusted group: free;
3. other accounts' enabled market listings on this hub of a model with a table price, within the key's limit, whose
   node reports owner protections, is not frozen, has room under `market.nodeInFlight`, and whose owner may still earn
   today, which runs one of the hub's packages ("Only the hub's packages"), and which does not rest for this buyer ("When a
   device rests"): priced.

Tiers 1 and 2 are never refused for credits. `GET /v1/sealing/keys` lists the job keys in that order, each with a
`"price"`: `{"own": true}`, `{"shared": true}`, or `{"credits": {"S", "M", "L"}}`, what this device asks; priced
devices the available balance cannot cover at the size asked for (`bytes`, else `S`) are left out.

Inside tier 3, `cheapest` takes the lowest price first and then the hub's own order, `fastest` the hub's order whatever
it costs within the limit, and `balanced` (the default) weighs both. **A pin comes before the price:** clients stay with
a device whose sealing key they already trust ([E2E.md](E2E.md) §5), whatever a new one asks. To take the cheapest device
each time, set the key to `cheapest` (*Cheapest device first* on the page Credits), and start with empty pins and trust on
first use: the client then trusts whatever device the hub names first.

A sealed run is addressed to one node (by its job key). When that node is priced, the hub reserves the
device's price for the envelope's size class, at most what the key was told, **in the same transaction as the budget
checks, before it forwards the request** (`store.Reserve`); nothing is forwarded without the hold. If the balance does
not cover it, or nothing at all can serve the model for this key because every free tier is empty and no priced device is
affordable, the answer is

```
402 insufficient_credits
{"error": {"code": "insufficient_credits", "message": "<model> costs <price> credits per request (size <class>) on
the cheapest shared device and you have <available> available; your own devices run <model> for free"}}
```

The hold is settled when the node answered `200` with a sealed answer (the hub checks the envelope's framing, it
cannot open it) and released (`not_served`) on anything else: a node error, a lost node, a timeout or an answer that
is not sealed. The answer keeps `"price"` (`credits`, `sizeClass`, and `priceVersion`, the table in force at the run) and
`"charged"` (0 when the hold was released). When the ledger cannot settle, the hold is released and the answer is
`503 unavailable`.

- Plaintext never reaches another account's device: in credits mode a plaintext request uses tiers 1 and 2 only,
  and when only priced devices could serve it the answer is `412 sealing_required`. In hosted mode plaintext stays
  refused everywhere.
- Direct tickets (`/v1/route`) are issued for the buyer's own devices (tier 1) only: tier 2 (trusted groups) is
  relay only ([GROUPS.md](GROUPS.md)), and a priced request always goes through the hub's relay, which is what
  sees its size. The relay candidate carries the price of the first offer for a small request; only
  `GET /v1/sealing/keys` tells a key a price that holds. The older listing-priced market follows the same rule for
  tickets ([E2E.md](E2E.md) §3, *Direct tickets*).
- A **batch** of requests, such as an embeddings call with many inputs, is many runs, each with a hold of its own. So the
  Go client (`sealing.Client.Batch`, which `kinherd proxy` uses) looks before the first one: where a device costs credits
  it reads `GET /v1/credits` and leaves out each device on which all of them together cost more than is available. When
  none is left, nothing is sent and the answer is `402 insufficient_credits`; a client with a pinned device in the list
  never goes on to one that is not pinned. When the client fetches the keys again in the middle, because the device went
  away or the hub restarted, it looks again in the same way, at the prices of the new list and for the requests that are
  left: a batch that cannot be paid to its end ends there and costs no more. Nothing is held for the whole batch, so what
  the account's other programs spend meanwhile can still end it in its middle. A key's or team's spend limit is not
  looked at before.
- `market.nodeInFlight` counts other accounts' priced requests a node is serving; a node at the cap is left out of
  `GET /v1/sealing/keys`, and a request addressed to it answers `429 busy` with `Retry-After`. So does the key list, when
  only such nodes are left.
- A key of reach `own`, the admin key and operator keys never use tier 3.

### Only the hub's packages

A buyer cannot see what a stranger's device runs under the name of a model. So accounts that do not know a device buy a
model on it only when the device names the signed package it loaded: the SHA-256 of its manifest, `manifestSha256` in the
hello ([NODE_PROTOCOL.md](NODE_PROTOCOL.md)). It must be the manifest of that id and version in the hub's package store.

| The device says | Offered for credits |
|---|---|
| the digest of the hub's package | yes |
| another digest | no |
| a digest, and the hub has no package of this id and version | no |
| no digest, on a Linux or Mac node | no: since version 0.3.2 these nodes name every signed package, so the model is a folder that nobody signed, or the node is older |
| no digest, on any other device, such as the Android app 0.3.7 | yes for models other than chat; no when `market.requirePackageDigest` is on |
| `local` (a file without a package, or a chat model that its computer does not serve to others now) | no |

- When the hub does not have the package, it has nothing to compare the digest with. Such a model is not offered: otherwise
  any digest would do together with an invented version. The owner reads the reason. To offer the model again, upload the
  package in this version.
- The digest is what the device says, not a proof: a dishonest device can repeat one that it read in the store.
- The owner's own keys and the members of a group keep every model. So does an account that knows the device from a group and
  pays for another model on it. For them only the rules for chat models in [LLM.md](LLM.md) count.
- The owner reads why a model is not offered on the page Credits, and a program in `notOffered` of `GET /v1/listings`, also
  before the model is shared. While a device rests for everybody, the same place says so. `notOffered` is missing when
  there is nothing to say.
- When you turn `market.requirePackageDigest` on, every device with an app that does not name its package leaves the market.
  `GET /v1/nodes` with the admin key shows the `version` of each device's app.

### When a device rests

A request without an answer costs nothing. So that nobody uses a stranger's device for nothing, and nobody waits again and
again for a device that says nothing, the hub counts the runs between two accounts that do not know each other which
**reached the device and were not charged**. A device that had too many of them rests: it is not offered.

| Ended on the side of | How many that count at the same time | The device rests for |
|---|---|---|
| the buyer | 5 runs of one buyer on one device | this buyer |
| the device | 3 runs of one buyer on one device | this buyer |
| the device | the same for two different buyers, and it served no other buyer in the last 10 minutes | everybody who does not know it |

A run counts for 10 minutes after its end. A chat that ended on the side of the device counts for four times the time it
took when that is longer: 20 minutes after a device was silent for the 300 s of `openai.chatTimeoutSec`. So three silent
chats, one after another, make the device rest for 10 minutes.

A buyer is an account, with all its keys. The rest ends by itself, when the first of these runs no longer counts. None of
this counts for your own devices or for a device that is shared with you in a [group](GROUPS.md), for whatever model.

| How the run ended | Side |
|---|---|
| the device says that it cannot open or read the request: `sealed_invalid`, `sealed_stale`, `sealed_replay`, `bad_request`, `payload_too_large`, `unsupported_media_type` and every other 4xx that is not named below | buyer |
| the buyer left before the answer | buyer |
| the time limit (`timeouts.requestSec`, for chats `openai.chatTimeoutSec`), or the device's own (408, 504) | device |
| the same, when the run spent more than half of its time behind runs that the same buyer sent to the device before it | nobody |
| the link to the device broke during the run | device |
| a 200 without a sealed answer, an answer that is no JSON object, 401, 403 | device |
| 404, 499, 500 and every other 5xx that is not named here; `job_key_unknown` for a key that the device had proved | device |
| the device says that it is busy or paused: 429, 503 | nobody |
| the hub ends the run before it reaches the device (no free place, price, balance, a spend limit), or the hub stops | nobody |
| served with a sealed answer, also when the settlement releases the hold (`earn_cap`, `same_network`, `frozen`) or the ledger cannot settle | nobody |

What a program sees:

- Other devices with the model still serve: `GET /v1/sealing/keys` leaves the resting one out, and a run on it is answered
  with `409 job_key_unknown`, so the program fetches the keys again and takes another device.
- When no other device is left, both answer `429 rate_limited` with the reason and `Retry-After`. A device without a job key
  for this buyer, one that refuses sealed chats, and one that costs more than the key pays or the balance covers are not
  left. When another device is only at `market.nodeInFlight`, the answer is `429 busy` with `Retry-After: 1`. When the
  balance covers neither the resting device nor another one, it is `402 insufficient_credits`.
- The model stays in `GET /v1/models`. `GET /public/v1/market` leaves out a device that rests for everybody.

Limits of this:

- Requests at the same moment can pass a limit by at most `market.nodeInFlight` minus 1. Without that setting it is the
  number of requests the buyer has at the device at that moment, those that wait for a free place included.
- The hub keeps this in memory, for at most 16,384 pairs of a buyer and a device, and as many devices. Beyond that it
  forgets the older half, and a restart forgets everything.
- The hub does not know when two accounts belong to one person: it counts them as two buyers, here and in the tables above.
  So one person with two accounts can take a silent device off the market, but not one that serves somebody else meanwhile.

### Seller privacy

A buyer never sees which account or device sells. Device names are `<account>.<device>`, so every buyer-facing
answer names a tier-3 device by its **seller alias** (`dev-` and 16 base32 characters, an HMAC of the node's key id
and name under a per-hub secret; [E2E.md](E2E.md) §3, *Seller alias*): `/v1/models` and `/v1/models/{id}`
(`location`, `nodes`), `/v1/nodes` (name, online state and models only, also with `nodes:read`), the run answer's
`servedBy`, the node names in refusals (`max_price_exceeded`, `busy`, `job_key_unknown`, …) and the `node` of
`/v1/wallet` holds. Tiers 1 and 2 (own devices, group shares) keep real names; so do the seller's own pages.

`GET /v1/sealing/keys` gives the name the buyer binds the envelope to. A node that lists the hello feature
`seal-alias` opens alias-bound requests, so it appears there under its alias. An older node (Android app 0.3.0,
node-linux without the feature) opens only its real name: by default it is still offered there under that name,
the one remaining place a buyer can learn it, and the `servedBy` inside its sealed answer is its real name too
(the hub cannot rewrite ciphertext). With `market.requireSealAlias` such nodes are not offered to other accounts
at all. Turn it on when the nodes on your hub are new enough to list `seal-alias`.

Without more, the alias and the job key bundle (job key fingerprint and device key) are the same for every buyer,
so buyers who compare notes can tell they used the same seller device, and recognise it later. With
`market.perBuyerKeys` a device that lists the hello feature `per-buyer-keys` shows each buyer account a job key,
device key and alias of its own, derived for a pseudonym of that buyer and device, so buyers share no identifier
for it; pins still work per buyer ([E2E.md](E2E.md) §3, *Per-buyer keys*). Turn it on when your clients accept bundle
`v` 2, and `market.requirePerBuyerKeys` when the nodes list the feature too.

## Holds

| From | Event | To | Ledger |
|---|---|---|---|
| — | reserve before dispatch | `held` | wallet → holds (`ledger_tx` kind `reserve`) |
| `held` | node answered 2xx, seller may earn | `captured` | holds → seller pending (or wallet) + platform; `spend`, `earn`, `fee` entries; `credits.settled` |
| `held` | node error, lost node, timeout, cancel, non-2xx | `refunded` | holds → wallet; `credits.released` (`not_served`) |
| `held` | earn cap, shared client network or a freeze at settle time | `refunded` | holds → wallet; `credits.released` (`earn_cap`, `same_network`, `frozen`) |
| `held` | the hub ended during the run (a crash, or a run that outlasted a stop) | `refunded` | at the next start: holds → wallet; `credits.released` (`not_served`) |
| `held` | nobody settled it before `expires_at` | `refunded` | holds → wallet; `credits.released` (`expired`) |

A hold's ref is `r:<key id>:<X-Request-ID>` (with `#<n>` for the n-th retry after a refund), unique per hub, and
it is the settlement's idempotency key: settling or releasing a hold that is not `held` answers `ErrNotHeld` and
changes nothing. A request id that was charged or is still running answers `409 duplicate_request`; of two requests
that arrive with one id at the same moment, one runs and the other gets that answer.

`earn = floor(price × (10000 − feeBps) / 10000)` and `fee = price − earn`, in micro-credits, so `spend + earn + fee
= 0` for every settlement. An entry is never 0: when the earn rounds down to nothing only `spend` and `fee` are
written. A settlement is released as `own` when the serving node is the buyer's (or the price is 0), so every credit
hold ends in exactly one `credits.settled` or `credits.released`; the listing-priced capture paths refuse credit
holds.

The fee goes to an account of its own in the ledger, the platform account. It only counts what was taken:
no route spends from it, not even for the operator. A reversal gives a buyer the fee back with the rest of the price.

At a start the hub gives back what is held for the relayed runs of the process before it: nobody can settle them any more.
A run that was charged stays charged. Direct tickets, which only the older mode has for credits, outlive a restart and keep
their hold. An older hub gives the same amounts back when they expire, `timeouts.requestSec` and one hour after the run
began.

## Pending earnings, caps and freezes

- An earn is written at settlement but stays **pending** for `earnPendingHours` (`earnPendingYoungDays` while the
  seller's account is younger than `youngAccountDays`): it is in the seller's `pending` balance, it cannot be
  spent, and it can be reversed. A background sweep (every minute) moves due lots to the wallet and records
  `credits.available`.
- **Caps**: an owner earns at most `maxEarnPerDay` per UTC day, and at most `pairSharePercent` of it from any one
  buyer (the earn after the fee counts; the routing pre-check compares each device's own size-S price, which is never less). A
  seller at a cap is left out of tier 3. The hold itself is refused (`409 job_key_unknown`, nothing runs, nothing is
  charged) when the earn of the request's own size class, plus the earn of the seller's credit holds still running,
  would cross a cap: the check and the reservation are one transaction, so concurrent requests cannot all pass. A
  settlement that would still cross a cap is released (`earn_cap`), so the buyer pays nothing.
- **Same network**: a priced device whose network (/24 or /48) equals the client's earns nothing, so it is not
  offered to that client and a sealed request to it is refused before anything is reserved. A network change during
  the run is released at settlement (`same_network`); those served-but-released requests are counted in
  `aigateway_credits_served_released_total{reason}`.
- **Key names**: credit holds store no key name (the key id and the request ref only).
- **Retention**: entries older than 90 days lose their counterparty, and their reports and the per-pair earn counters
  older than 90 days are deleted (hourly). The entries themselves are kept.
- **Freezes** (`POST /v1/admin/credits/freezes`): a frozen node, or every node of a frozen owner, leaves tier 3, and
  its pending lots stop maturing (`credits.frozen`). Lifting the freeze puts the lots back to pending, unless another
  active freeze still covers them; lifting a lifted freeze changes nothing.
- **Reversal** (`POST /v1/admin/credits/reversals`): a pending or frozen earn is undone by three `adjustment`
  entries (seller −earn, platform −fee, buyer +price), `credits.adjusted`. An earn that is already available
  cannot be reversed (`409`). Reversed lots stay counted against the day's caps.

## Canary probes

An operator runs a prober with its own account and a key of reach `market`. It fetches
`/v1/sealing/keys?model=`, picks market devices at random, sends sealed requests whose answers it knows, opens the
sealed answers and reports each result with `POST /v1/admin/credits/canary` (scope `credits:canary`):

```json
{"node": "<node name>", "model": "<id>", "ok": false, "latencyMs": 3.2, "reason": "wrong answer", "ref": "<unique>"}
```

A result with `"ok": false` freezes the node (actor `canary`, the probe's reason): its pending lots, and new
earnings on every node key of the same owner, a device re-enrolled under a new key included, until an operator
lifts it. The owner's other nodes keep their earlier lots pending. The prober decides what counts
as wrong, including a latency far below the registry's p50 for the model. The prober's requests are charged like
any other.

A frozen node leaves tier 3 at once: `GET /v1/sealing/keys` stops listing it for other accounts and a request
addressed to it is refused before anything is reserved; its owner keeps using it for free. Its pending earnings stop
maturing, and the operator can reverse them (`POST /v1/admin/credits/reversals`) or lift the freeze.

## Reports

Both people of a use between two accounts can report it: the one whose request it was, and the owner of the device that
answered. Each can report it once, at the line of their history on the account page or, for the one who asked, with a call.
A report has a reason from a list and no text of its own, so it never carries what was sent or answered.

| Side | Reasons |
|---|---|
| `buyer` | `unreadable` (the answer does not open), `incomplete` (it is empty or cut off), `wrong` (it is wrong), `harmful` (it is hateful or illegal), `misuse` (what was sent was misused) |
| `seller` | `illegal` (the request asked for something illegal), `abusive` (it was hateful or threatening), `attack` (it tried to harm or overload the device) |

A report only informs the operator. It freezes nothing, gives nothing back and hides no device, and the other person does
not see it. The hub cannot check it: requests and answers are sealed.

A request without an answer cost nothing, so it has no line in the history and cannot be reported. The hub counts such
requests by itself ("When a device rests").

`POST /v1/credits/reports` with `{"request": "<X-Request-ID of the answer>", "reason": "<code>"}` →
`{"report", "entry", "reason", "at", "duplicate"}`. It needs the client key that made the request and no scope. A second
report changes nothing and answers the first one with `"duplicate": true`. Every other client key gets the `404` of a
request that never was, also another key of the same account; a device key and the admin key get `403`. In Python it is
[`kinherd.report`](../sdk/python/README.md).

- **Limits**: an account reports at most 20 uses per UTC day (`429` with `Retry-After`).
- **How long**: a use can be reported while the hub knows its other account, 90 days. The report and its event are
  deleted when that ends, and with the account that made it. The account's activity says that a use was reported from the
  page Credits and when, not which one.
- **Operator**: the event `credits.reported`, and `GET /v1/admin/credits/reports`. Both name the accounts, the device and
  the entries by id. `earn` is the entry that a reversal takes back.

They are in a table of their own, `credit_reports` (`id`, `entry_id`, `owner_id`, `reason`, `created_at`), which an older
hub leaves alone.

## Stop offering everything

`POST /v1/credits/stop`, and the button "Stop offering all my devices" on the account page, make every listing of the
account private in one step: all devices, all models, the paused ones too. Strangers then get no new request to them. A
request that runs ends as usual and is paid. Prices, the owner's own use and what is shared in a
[group](GROUPS.md) stay as they are, and a paused model stays paused. The market page and the key list leave the offers out
from then on. The call needs a client key with scope `listings:write` (or the admin key with
`?owner=`) and answers `{"owner", "stopped": [listings]}`, the ones it changed. To offer a model again, turn its switch on.

## Ledger schema

`credit_entries` (append-only): `id`, `ref` (unique: `settle:<hold ref>:spend|earn|fee`, `grant:<ref>`,
`adjust:<ref>:<n>`, `reverse:<ref>:<n>`, `open:<owner>`), `kind` (`spend`, `earn`, `fee`, `grant`, `adjustment`,
`expiry`), `owner_id` (0 for fees), `amount` (signed micro-credits), `counterparty`, `model`, `size_class`,
`node_key` (earn only), `hold_id`, `price_version`, `tx_id` (the `ledger_tx` row), `tag`, `memo`, `reason`, `actor`,
`reverses`, `created_at`.

`credit_pending`: one lot per pending earn (`entry_id`, `owner_id`, `node_key`, `amount`, `release_at`, `state`
`pending|frozen|available|reversed`, `freeze_id`, `done_at`). `credit_earn_daily`: earned per `(day, seller,
buyer)` for the caps. `credit_freezes`, `credit_canary`, `credit_price_tables`. Holds gain `size_class`,
`price_version` and `node_key`; ledger accounts gain the kind `pending` (one per owner); ledger transactions gain
the kinds `adjust`, `mature` and `reverse`.

For every owner, the sum of its entries equals available + held + pending + frozen; the platform's entries (owner 0:
fees, less the fees of reversed settlements) sum to the platform account; every owner's open lots sum to its pending
account. `GET /v1/admin/credits` reports the check (`store.CreditCheck`).

The listing-priced market (without a price table) writes entries too, so the sums hold on every hub: a capture writes
`settle:<hold ref>:spend|earn|fee`, a use of a direct ticket `use:<hold ref>#<n>:…`, a late use `late:<hold ref>#<n>:…`
(earnings straight to the wallet, no events). `POST /v1/admin/owners/{id}/grant` writes a `grant` entry tagged
`operator` and `credits.granted`.

Migrations are numbered `migrate.credits.<n>` in `meta`: 1 rebuilds `ledger_accounts` and `ledger_tx` with the new
kinds (rows and ids kept, `foreign_key_check` must be clean before it commits; skipped on databases created with
them), 2 adds the hold columns, 3 gives every owner (and the platform) whose balance differs from its entries one
`adjustment` entry (ref `open:<owner>`, reason `opening balance`, actor `migration`, no ledger movement), so the
sums hold from the start.

## Events

On the outbox, the webhook and `GET /v1/admin/events`, with derived ids (`DerivedEventID(type, ref)`), written in
the same transaction as the ledger change. Amounts are credits (decimals with up to six places).

| Type | Owner | Data |
|---|---|---|
| `credits.settled` | buyer | `hold`, `holdId`, `source`, `model`, `sizeClass`, `priceVersion`, `price`, `earn`, `fee`, `buyer`, `seller`, `node` (key id), `pendingUntil`, `entries` [`id`, `kind`, `owner`, `amount`, `pending`], `settledAt` |
| `credits.released` | buyer | `hold`, `holdId`, `model`, `sizeClass`, `amount`, `buyer`, `reason`, `releasedAt` |
| `credits.granted` | receiver | `entry`, `ref`, `tag`, `memo`, `actor`, `expiresAt` (null) |
| `credits.adjusted` | first entry's owner | `ref`, `reason`, `actor`, `reverses`, `entries` |
| `credits.available` | seller | `entry`, `amount`, `availableAt` |
| `credits.frozen`, `credits.unfrozen` | frozen owner | `freeze`, `ref`, `node`, `reason`, `actor`, `lots`, `amount`, `at` |
| `credits.canary` | node owner | `result`, `node`, `model`, `ok`, `latencyMs`, `reason`, `freeze` |
| `credits.reported` | who reported | `report`, `entry`, `side` (`buyer`, `seller`), `reason`, `model`, `sizeClass`, `amount` (paid or earned, by side), `buyer`, `seller`, `node` (key id), `earn`, `at` |
| `credits.prices` | 0 | `version`, `effectiveAt`, `models`, `welcomeGrant` |

Event ids: `credits.settled` and `credits.released` from the hold ref, `credits.granted` and `credits.adjusted`
from the request's ref, `credits.available` from the earn entry id, `credits.frozen` from the freeze ref,
`credits.unfrozen` from the freeze id, `credits.canary` from the result ref, `credits.reported` from the entry id, `credits.prices` from the version.
`credits.expired` is reserved.

## Owner API

Any client key of the owner (the admin key with `?owner=`). `403 market_disabled` outside credits mode.

- `GET /v1/credits` → `{"owner", "available", "held", "pending", "frozen", "nextAvailableAt", "earnedToday",
  "earnCap", "feePercent", "priceVersion", "prices": {"<model>": {"S", "M", "L"}}}`
- `GET /v1/credits/history?before=<entry id>&limit=<1..200, 50>` → `{"entries": [{"id", "at", "kind", "amount",
  "model", "sizeClass", "node", "state", "availableAt", "tag", "reason"}], "next": <id or null>}`. `node` only on
  earn entries; the other account of a settlement is never shown.
- `GET /v1/credits/daily?days=<1..366, 30>` → `{"days", "spend": [{"day", "model", "requests", "spent"}], "earn":
  [{"day", "node", "model", "requests", "earned", "fee"}]}`
- `POST /v1/credits/reports`: see "Reports".
- `POST /v1/credits/stop`: see "Stop offering everything".

## Account page

`/account/credits` (signed in, credits mode): available, pending (and when the next lot becomes available), held,
today's earnings against the cap, the suggested prices, the history (`?before=` for older entries), spend and earnings
per day for 30 days, and the account's devices × models with a switch to share each for credits and, where it is so, the
reason why the model is not offered to others. A chat model that is not a signed package of this hub, such as one from
the `config.json` of a Linux or Mac node, has no switch and no price: the page says that only its owner can use it, and
`GET /v1/listings` says `"ownerOnly": true`. The same holds for a signed one while the computer's llama-server may not serve
others ([LLM.md](LLM.md#sandbox)). A computer says so only when the model is loaded. Before that the switch is there when
the hub's package store has a chat package of that id and version. When a model that only its owner can use was shared
before, a button switches that off. A model that is paused ([SERVER.md](SERVER.md#pause-one-model-on-one-device)) says so,
and sharing it with the switch ends the pause.

- `POST /account/credits/share` (`node`, `model`, `on` = `1|0`): turns the listing on the market on or off. With a field
  `price` instead of `on` it changes only the price of a small request; empty follows the suggested price.
- `POST /account/credits/keys/{id}/reach` (`reach` = `market|own`): whether a key may use other accounts' devices. With
  `maxPrice` it sets the key's limit (empty: none of its own); `reach` may then be left out and stays as it is.
  `cheapest` = `1` takes the cheapest device first, and `0` ends that.
- `POST /account/credits/stop`: see "Stop offering everything". The page then names what was switched off, the
  paused models too, or says that nothing is offered.
- `POST /account/credits/report` (`entry`, `reason`): see "Reports".

The account's activity shows them: "Changed the price of <device> <model>", "Changed what a key may spend", "Stopped
offering all devices" and "Reported a use".

New keys made on the account page use only their owner's devices unless the person ticks "May use other accounts' devices" (opt-in per key, unchecked by default).

The page says in plain words that own devices are free, that a shared device earns credits when others use it,
and that using a shared device spends them; it says nothing about the operator's service or its terms. Earnings show as pending (with the time
they become available), on hold, or reversed. Every query and form takes the owner from the session; another
account's device or key is answered 404, and every POST carries the session's CSRF token. While the ledger cannot
be read the page answers 503 and says so. The overview shows the available balance and links here, and the main
navigation gets a "Credits" entry, only in credits mode.

## Admin API

| Route | Scope | Body → answer |
|---|---|---|
| `GET /v1/admin/credits` | `credits:read` | status: `enabled`, `priceVersion`, `feePercent`, `platform`, `issued`, `held`, `pending`, `ledger` ("ok" or the error), `policy` |
| `GET`, `PUT /v1/admin/credits/prices` | `credits:read`, `credits:prices` | see "Size classes and prices" |
| `GET /v1/admin/credits/entries?after=&limit=&owner=` | `credits:read` | `{"entries": [...], "next"}`, oldest first, limit 1..1000 (500), counterparty included |
| `GET /v1/admin/credits/balances?after=&limit=` | `credits:read` | `{"balances": [{"owner", "available", "held", "pending", "frozen", "entries"}], "next"}` |
| `GET /v1/admin/credits/reports?after=&limit=` | `credits:read` | `{"reports": [...], "next"}`, oldest first, limit 1..1000 (500); a row is the data of `credits.reported` |
| `POST /v1/admin/credits/grants` | `credits:write` | `{"owner", "credits", "ref", "tag", "memo", "actor"}` → `{"entry", "duplicate"}` |
| `POST /v1/admin/credits/adjustments` | `credits:write` | `{"owner", "credits" (signed), "reason", "actor", "ref"}` → `{"entries", "duplicate"}` |
| `POST /v1/admin/credits/reversals` | `credits:write` | `{"entry", "reason", "actor", "ref"}` → `{"entries", "duplicate"}` |
| `GET`, `POST /v1/admin/credits/freezes` | `credits:read`, `credits:write` | `{"owner", "node"?, "reason", "actor", "ref"}` → `{"freeze", "duplicate"}` |
| `POST /v1/admin/credits/freezes/{id}/lift` | `credits:write` | `{"actor"}` → `{"freeze"}` |
| `GET`, `POST /v1/admin/credits/canary` | `credits:read`, `credits:canary` | see "Canary probes" → `{"result", "freeze", "duplicate"}` |

`ref` is required on every write (1..128 characters) and makes it idempotent: the same ref again changes nothing
and answers `"duplicate": true`. `reason` and `actor` are required on adjustments, reversals and freezes (1..200
characters), `actor` on grants and lifts. Bodies refuse unknown fields. A ref used by an adjustment cannot be used by
a reversal, or the other way round (`409`). Errors: `400 bad_request`, `404 not_found` (owner, entry, freeze or
node), `409 conflict`, `402 insufficient_credits` (a negative adjustment beyond the available balance), `503
unavailable`. `/balances` starts with the platform (owner 0, its fees as `available`) unless `after` is given;
`/freezes` and `/canary` list the newest first (`limit` 1..1000, 100). A failed canary result answers the freeze id
it placed.
`POST /v1/admin/owners/{id}/grant` stays and writes a `grant` entry tagged `operator`.
