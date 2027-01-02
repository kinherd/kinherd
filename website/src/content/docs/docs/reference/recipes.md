---
title: "Recipes"
description: "Signed device recipes: format, matching, signing, the recipe flow on the node link and chat recipe gates."
---

<!-- Imported from docs/RECIPES.md by pnpm sync:docs. Edit the source. -->

A **recipe** says, for one kind of device, which node build and settings work, which signed model packages to
install with which tweaks, how to check that it worked, and what goes wrong. The hub keeps recipes and model
packages, pushes matching recipes to each node after it connects, serves the packages, and counts on how many
devices each recipe was verified. Pairing new devices is in [PAIRING.md](https://github.com/kinherd/kinherd/blob/main/docs/PAIRING.md).

```
 kinherd sign ──▶ recipe.yaml / manifest.json (signed, Ed25519)
      │ kinherd recipe push / package push (admin key)
      ▼
 hub: recipes (SQLite) · /data/packages/<id>/<version>/ ──▶ "recipes" frame after hello ──▶ node
                                                     ◀── GET /v1/packages/… (Range, ETag)
                                                     ◀── "benchmark" + "recipeStatus"
 /public/v1/registry/recipes: "verified on N devices"
```

## Recipe format (schema 1)

YAML or JSON; the same document either way.

```yaml
schema: 1
id: tcl-smart-tv-pro-mt9689         # [a-z0-9][a-z0-9._-]{0,63}
version: 1                          # integer ≥ 1; raise it for every change
title: TCL Smart TV Pro (MediaTek MT9689) — int8 models on the MDLA NPU via NNAPI
match:                              # every field given must match; at least one field
  manufacturer: TCL                 # case-insensitive, glob * ? allowed
  model: Smart TV Pro               # same
  soc: [MT9689, mt5879]             # any entry is a case-insensitive substring of the device's soc
  os: {android: ">=14"}             # android | sdk (API level) | linux | mac: version constraints
  abi: [armeabi-v7a]                # any entry equals one of the device's ABIs
  minRamMB: 2000
  minDiskReadMBps: 1500             # optional: the node's model volume reads at least this fast (MB/s)
node:
  adapter: android                  # android | linux | mac
  flavor: nnapi                     # android only: litert2 | nnapi (the APK to install)
  config: {listen: false, memoryBudgetMB: 300}   # node config keys, applied as given (queueSize, keepAwake, …)
prerequisites:                      # manual steps the node shows to the user
  - id: low-power-standby
    title: Let the gateway keep its network in standby
    steps: ["Settings → System → Power and energy: turn off Low Power Standby"]
models:
  - id: efficientnet-lite4-int8     # a package in the store
    version: 1.0.0                  # in quotes when it looks like a decimal number: "1.10"
    accelerators: [npu, cpu]        # optional override of the manifest's order
    nnapiAccelerator: mtk-mdla_shim # optional override
    tweaks: {mmapModel: true, allowFp16: true, numThreads: 2}   # booleans / integer 1..64; others passed through
verify:
  benchmark:
    model: efficientnet-lite4-int8  # one of models[].id
    expect: {p50InvokeMs: "<40"}    # p50InvokeMs p95InvokeMs p50TotalMs p95TotalMs p50ms p95ms: <N <=N >N >=N
knownIssues: ["The TV suspends about 3 minutes after power-off."]
author: Your name
signature: {keyId: 9f5f41fe560113f7, sig: "<base64>"}   # added by kinherd sign
```

Unknown fields inside `match` are rejected (a typo would widen the match); elsewhere extra fields are kept, signed
and passed to nodes. Recipes are at most 256 KB. `minDiskReadMBps` is newer than the rest of `match`: hubs from
before it reject a recipe that has it, so publish such recipes only to updated hubs.

### Device fingerprint and matching

Recipes are matched against the node's hello `device` object ([NODE_PROTOCOL.md](/docs/reference/node-protocol/)):
`manufacturer`, `model`, `soc`, `os`, `ramMB`, and the optional `abi` (string or array), `osVersion`, `sdkInt`,
`diskReadMBps`.
When `osVersion` / `sdkInt` are missing, they are read from `os` (`"Android 14 (API 34)"`). The OS family
(android / linux / mac) comes from `sdkInt` or `os`, and a recipe for another `adapter` never matches.

Linux nodes (node-linux/) send `os: "Linux <kernel> (<distro>)"`, `osVersion` = the kernel version, `abi` =
`["aarch64","arm64"]` or `["x86_64","amd64"]`, `soc` = the device-tree SoC and/or the CPU model, and
`manufacturer`/`model` from DMI or the device tree ([DEVICE_PROBE.md](https://github.com/kinherd/kinherd/blob/main/docs/DEVICE_PROBE.md), *Hello device facts*). A
Linux recipe (`node.adapter: linux`) applies `node.config` keys `queueSize`, `maxInFlight` and `threads`, and the
model tweak `numThreads`; others are reported as ignored in the `recipeStatus` notes. So is `numThreads` for a chat model:
its package says `threads`.

`diskReadMBps` is the sequential read speed of the volume that holds the node's chat model files (the slowest one,
when there are several): at its start the node reads up to 256 MB or 3 seconds of a model file, without writing,
bypassing the page cache where the system allows it (macOS `F_NOCACHE`; Linux drops the cached pages of that range
first), once per volume, under a hard deadline of 5 seconds (a hung mount gives no figure and never holds up the
start or the hello; a file that is not a regular file is not read). A node without chat models, or with only small ones, does not send it, and then a recipe
with `match.minDiskReadMBps` does not match: a model used through mmap (a large MoE) pages from disk and needs a
fast one.

**Version constraints** are comma-separated comparisons, all of which must hold: `>=14`, `<16`, `>=14,<16`,
`14` / `=14` (prefix: 14, 14.0.1), `!=13`, `^6` (same major), `~6.1` (≥ 6.1, < 6.2). Versions are up to four
numeric parts; the first number in the value is used (`"Android 14"` → 14).

**Ranking:** only the highest version of each recipe id takes part. A matching recipe scores model 16, soc 8,
manufacturer 4, each os constraint 2, abi 2, minRamMB 1, minDiskReadMBps 1; higher scores come first, then higher version, then id.
The node applies the first one (it may skip a recipe it cannot apply and report `skipped`).

## Signing

- **Algorithm:** Ed25519. A publisher key is identified by its **keyId** = the first 16 hex characters of
  SHA-256 of the raw 32-byte public key.
- **What is signed:** the canonical JSON of the document without its top-level `signature` field. Canonical
  JSON follows RFC 8785 (JCS): object keys sorted (by UTF-16 code units; byte order for ASCII), no whitespace,
  UTF-8, strings escaped only for `"`, `\` and control characters (`\b \f \n \r \t`, else `\u00xx`), numbers in
  ECMAScript form (`1.0` → `1`, `1e21` → `1e+21`, `1e-7`). YAML is converted to that JSON first, so comments and
  layout are not signed, and a YAML recipe and its JSON form share one signature.
- **Field:** `"signature": {"keyId": "<16 hex>", "sig": "<standard base64 of the 64-byte signature>"}`.
- **Model package manifests** carry the same field ([MODEL_PACKAGE.md](/docs/reference/model-package/)); because the manifest
  holds the model file's `sha256`, the signature covers the model too.
- **Trust:** the hub accepts recipes and packages only from `trust.publisherKeys` (`AIGW_PUBLISHER_KEYS`), plus
  the DEV seed key while `trust.devKey` is true. Nodes keep their own list of trusted publisher keys, learn the
  hub's keyIds out of band from the pairing payload, and can fetch the keys from `GET /v1/publishers`. After
  pairing, a node's trusted keys change only through **trust updates** signed by keys it already trusts (below).

### Keys

| Key | Where | Use |
|---|---|---|
| DEV publisher key, keyId `9f5f41fe560113f7` | public half `server/seed/keys/dev-publisher.pub`; private half `tools/secrets/dev-publisher.key` (git-ignored, never published) | **development only**: signs `server/seed/recipes/*.yaml` (`server/scripts/sign-seeds.sh`, which generates a new DEV key when the private file is missing) |
| Real publisher key | offline (password manager or a hardware-backed machine), never in the repository | signs recipes and packages for real hubs and nodes |

Make a real key and use it:

```sh
cd server
go run ./cmd/kinherd keygen -out ~/secure/aigw -name publisher        # publisher.key (secret, 0600) + publisher.pub
go run ./cmd/kinherd sign -key ~/secure/aigw/publisher.key my-recipe.yaml models/clip-l14-336/manifest.json
go run ./cmd/kinherd verify -pub ~/secure/aigw/publisher.pub my-recipe.yaml models/clip-l14-336/manifest.json
# hub: AIGW_PUBLISHER_KEYS=$(cat ~/secure/aigw/publisher.pub) and AIGW_TRUST_DEV_KEY=false
```

`trust.devKey` is off by default ([SERVER.md](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#upgrade-note-dev-key-off)): the hub refuses anything
signed with the DEV key unless `AIGW_TRUST_DEV_KEY=true` is set, which is for development, or for a hub still
moving off DEV-signed content (below). Seed recipes are embedded in the binary and always verified against the
seed keys (`server/seed/keys/*.pub`), whatever `trust.devKey` says.

### Moving to a production publisher key

A hub whose content is DEV-signed (uploaded packages, older seed recipes, `linux-cpu-xnnpack`) runs with
`AIGW_TRUST_DEV_KEY=true`, set explicitly since the default is off, and its paired nodes may trust only keyId
`9f5f41fe560113f7`. Turning the flag off before the steps below would make the hub refuse its own content and
the nodes refuse anything new. Work through the steps in order:

1. **Make the key offline:** `kinherd keygen -out ~/secure/aigw -name publisher`. Keep `publisher.key` in the
   password manager or on a hardware-backed machine, never in the repo or on the server. Note its keyId
   (`kinherd sign` prints it).
2. **Trust both keys on the hub:** deploy with `AIGW_PUBLISHER_KEYS=<publisher.pub>` and leave
   `AIGW_TRUST_DEV_KEY=true` during the transition.
3. **Re-sign and push:** for every package, run `kinherd sign -key publisher.key models/<id>/manifest.json` and
   then `kinherd package push -replace models/<id>`. For every recipe, run `kinherd sign` and then
   `kinherd recipe push -replace`. Raise the recipe `version` wherever nodes cache by id+version. Upload re-signed
   copies of the seed recipes too, because the embedded seeds stay DEV-signed.
4. **Make the nodes trust the new keyId with a trust update** (next section), no re-pairing: create update 1
   that adds the production key, sign it with the DEV key, and push it. Every connected node applies it at once,
   others on their next connection. Check on each node that it logs `publisher trust updated … serial 1` and
   accepts a package signed with the new key.
5. **Turn the DEV key off:** check that `GET /v1/publishers` and the dashboard show only production-signed
   content in use, then deploy with `AIGW_TRUST_DEV_KEY=false`. Push trust update 2, signed
   with the **production** key, that removes the DEV keyId from the nodes. Generate the QR codes for new pairings
   only after this deploy, so their payload lists the production keyId alone.

### Rotating the publisher key with a trust update

A **trust update** is a small signed JSON document that changes the set of publisher keys a node trusts. A key the
node already trusts signs it, so the node can move to a new key without being paired again. The hub stores the
updates as a chain and hands them to nodes. The nodes check them, and the hub follows the same chain for its own
trust (*The hub's trusted keys*, below).

```json
{"type": "trustUpdate", "schema": 1,
 "serial": 1, "prev": 0,
 "notBefore": "2026-11-19T00:00:00Z", "notAfter": "2027-05-18T00:00:00Z",
 "add": [{"keyId": "<16 hex>", "publicKey": "<standard base64 of 32 bytes>", "name": "production"}],
 "remove": ["9f5f41fe560113f7"],
 "threshold": 1,
 "note": "DEV → production",
 "signatures": [{"keyId": "9f5f41fe560113f7", "sig": "<base64 Ed25519>"}]}
```

| Field | Rule |
|---|---|
| `type`, `schema` | `"trustUpdate"`, `1`. Unknown top-level fields are refused (strict, so the hub and the two node implementations cannot read one document differently). |
| `serial` | Integer ≥ 1. A node applies only an update whose serial is above the one it applied last, which blocks replay and rollback. |
| `prev` | The serial this update follows (0 for the first), and below `serial`. A node that has applied updates needs `prev` = its serial. A node that never applied one (serial 0) accepts any `prev`, so a node paired after a rotation, or one that missed an update it could not verify, can still pick up the chain. The hub accepts only `prev` = its latest stored serial. |
| `notBefore`, `notAfter` | UTC, `YYYY-MM-DDTHH:MM:SSZ`. The node applies it only in `[notBefore − 5 min, notAfter)`. A node that stays offline past `notAfter` must be paired again. `kinherd trust new` defaults to 180 days. |
| `add` | `{keyId, publicKey, name?}`. `keyId` must equal the key's id. Re-adding a trusted key only renames it. |
| `remove` | keyIds. A key cannot be both added and removed. An update that would leave no key is refused. |
| `threshold` | Optional, 1–32: how many trusted keys must sign **future** updates (stored by the node; default 1). It can't exceed the resulting number of keys. |
| `signatures` | `[{keyId, sig}]`, each an Ed25519 signature of the canonical JSON (as in *Signing*) of the document **without `signatures`**. A node counts only the distinct keys it trusts **before** the update, and it needs at least its current threshold. A signature by a key the update adds never counts, so an update signed only by its new key is refused as self-escalating. A trusted key's signature that fails to verify rejects the whole document. Signatures by keys the node doesn't know are ignored, so one document can serve nodes with different key sets. |

**Delivery.** The hub sends the whole chain as a `trust` frame after every welcome, before `recipes`, and again to
every connected node after an upload ([NODE_PROTOCOL.md](/docs/reference/node-protocol/)). The chain is also in both pairing
answers (`trustUpdates`, [PAIRING.md](https://github.com/kinherd/kinherd/blob/main/docs/PAIRING.md)) and at `GET /v1/trust`. While the hub cannot read the chain it
sends it later on the same connection, and `GET /v1/trust` answers 500, never an empty list. Each node applies the newer
updates in serial order. It writes the new key set and serial together before it trusts them: Linux in `trust.json` beside
`credentials.json` (a new pairing starts over from the keys pinned then), Android in `gateway.conf`
(`trustedPublishers` plus `"_trust": {"serial"}`, followed by a core reload). Each node logs every applied update
(`publisher trust updated`, with signers, added and removed keys) and every refused one, with the reason.
`kinherd-node status` shows the serial.

**Rotating DEV → production** (the checklist above, steps 4–5). Use throwaway keys to rehearse it on a test hub
first.

```sh
cd server
# update 1: the DEV key vouches for the production key
go run ./cmd/kinherd trust new -prev 0 -add ~/secure/aigw/publisher.pub=production -note "DEV → production" -o trust-1.json
go run ./cmd/kinherd trust sign -key ../tools/secrets/dev-publisher.key trust-1.json
go run ./cmd/kinherd trust verify -dev trust-1.json          # simulates a node that trusts only the DEV key
go run ./cmd/kinherd trust push trust-1.json                 # hub refuses it unless a key it trusts signed it
# … re-sign and push content with the production key, deploy AIGW_TRUST_DEV_KEY=false …
# update 2: the production key retires the DEV key
go run ./cmd/kinherd trust new -prev 1 -remove 9f5f41fe560113f7 -o trust-2.json
go run ./cmd/kinherd trust sign -key ~/secure/aigw/publisher.key trust-2.json
go run ./cmd/kinherd trust verify -dev trust-1.json trust-2.json   # → result: serial 2, trusted <production keyId>
go run ./cmd/kinherd trust push trust-2.json
go run ./cmd/kinherd trust list
```

Keep the trust update files: they are public, and the chain can't be rewritten. A stored serial is permanent
(the hub has no delete), so a wrong update is fixed with the next serial. With two production keys, set
`-threshold 2` in an update, then sign each later update once with each key (`kinherd trust sign` adds a
signature and keeps the others).

**What a trust update can't do.** It can't help a node that trusts none of its signers: re-pair that node. It
can't bring back a key the hub's configuration dropped. Recipes and packages signed by a removed key stop working
at once, so re-sign content before you remove a key.

#### The hub's trusted keys

The hub trusts an **effective set**: the stored chain replayed from the keys configured now
(`trust.publisherKeys` / `AIGW_PUBLISHER_KEYS` plus `trust.devKey`), exactly as a node applies it. Each update
counts only if keys trusted at that point signed it, with that point's threshold, and only from its `notBefore`
on: an update stored ahead of time is kept and applied when it is due, and the adds of every later update wait
for it. A later update that is already due still removes keys at once when enough keys of the state built from due
updates only signed it (never a key a pending update adds), so a future-dated update cannot delay a revocation. The
hub refuses an update whose `notBefore` is more than 7 days ahead. Once applied, an update is
never treated as pending again, even if the hub's clock moves back. Keys the chain adds are then trusted, keys it
removes are not.

**Keep the chain's root keys configured.** The replay starts from the configuration, so the key that signed the
first update (and any key a later update relies on) must stay in `trust.publisherKeys`. A hub deployed without it
stops trusting what the chain added, which means it stops offering packages, recipes and releases signed by those
keys, the release-signed seed recipes included. Removing a key from the configuration is final: the hub also
keeps a record of every key it was ever configured with (in its database), and a key in that record that is not
configured now stays untrusted even when the chain adds it, until it is configured again: removing a key from
`trust.publisherKeys` / `AIGW_PUBLISHER_KEYS` after the record exists makes it untrusted for good. Such a key also
never counts as a signer when the chain is replayed; if a stored update was signed by it, the replay stops there
(its removals still apply). The record can only take keys away; it never adds or signs.

**Upgrading.** A hub without stored trust updates starts the record from its configuration by itself. A hub that
already has stored updates and no record (an upgrade to this version, or a lost database row) trusts only its
configured keys and reports `chainError` until an admin starts the record once:
`POST /v1/admin/trust/repair {"resetConfiguredRecord": true}` (its answer lists the chain-added keys that become
trusted). The record is never started again on its own. If it cannot be read, only the configured keys are
trusted and it is reported.

**Accepted limits.** Someone who can write the hub's database can raise the stored applied serial and so skip a
pending update's `notBefore` delay (the rows must still be validly signed). Removals from updates stored before a
key was dropped from the configuration still count. A `resetConfiguredRecord` rebuilds the record from the current configuration,
so keys dropped from it in the past are forgotten (a chain-added one becomes trusted again). Removals applied
past a pending update are recorded, so a clock moved back does not undo them.

Every check on the hub uses this set: package, release and recipe uploads; package downloads (the signer is
taken from the verified manifest, not the store's index); release manifests, artifacts, the latest pointer and
`install.sh` (served only while the release's manifest signer and a signer of its `SHA256SUMS.sig` are trusted,
checked again after every trust change); the recipes pushed to nodes and matched; the public recipe list; the
"check my device" catalogue; and the publisher keys handed out at pairing and in `install.sh`. Content signed by
a key outside it stays in the store, flagged (*When a key is removed*). An uploaded update is checked against the
state after every stored update, so an update a node would refuse is never stored.

**Failing closed.** If a stored update no longer parses or applies (a damaged database row), the replay stops
there: no key it or a later update adds is trusted, and a later update's removals still apply only when it is
validly signed against the state where the replay stopped (otherwise they are ignored too, and reported). If the
record of configured keys is missing while the chain has updates, or cannot be read, only the configured keys are
trusted. If the chain cannot be read at all, the trusted set stays as it was (empty at start). Every such case is
logged, reported as `chainError` by `GET /v1/admin/trust` and shown on the dashboard overview, and while the
replay is stopped new updates are refused.

**Repairing.** `POST /v1/admin/trust/repair` (admin key) fixes only damage, and each repair is written to the
audit log. Rows can be deleted only from the serial where the replay stopped on, and only when that row is damaged
(it does not parse, or no key the stored chain held signed it); a stop caused by the configuration (the update is
validly signed, by a key the configuration dropped or with too few configured signers) answers 409 with the cause:
fix the configuration instead. The record is started again only when its row is missing (not when the database
cannot be read), and the answer lists the chain-added keys that become trusted.

```sh
# delete the stored updates from the damaged one on (refused for a chain that replays cleanly, for a serial before
# the stop, and for a stop the configuration caused)
curl -X POST -H "Authorization: Bearer $AIGW_ADMIN_KEY" https://<hub>/v1/admin/trust/repair -d '{"fromSerial": 5}'
# start a new record of configured keys from the configuration (only when its row is missing)
curl -X POST -H "Authorization: Bearer $AIGW_ADMIN_KEY" https://<hub>/v1/admin/trust/repair -d '{"resetConfiguredRecord": true}'
```

Then push the corrected updates again with `kinherd trust push`.

#### When a key is removed

(To switch off one package or recipe and keep the key, use a signed revocation list: [REVOCATION.md](/docs/reference/revocation/).)

Removing a publisher key takes effect at once, on every node and on the hub. This holds for a trust update that
removes it, and for any other way a key leaves the trusted set: a node paired again without it, an edited
`trust.json` (the Linux node re-reads it while running; one that is lost, unreadable, empty, from another pairing
or older than the serial recorded in `trust-serial.json` makes the node trust no key at all, never the keys pinned
at pairing, until the hub's chain gets it back to that serial, unless `trust.json.prev` holds a copy that new; a
`trust-serial.json` that does not parse locks trust the same way) or `gateway.conf` (at the app's next core start), or a hub
restarted without it in its configuration.

Whether something loads or is offered depends on the trusted set alone. Each side also records the keys it trusted
last (`publisher-keys.json`: the Linux node's state directory, the app's internal storage, the hub's `dataDir`),
only to tell which keys were newly removed: that decides what is moved to quarantine and what is logged. A missing
record moves nothing; a corrupt one is kept aside as `publisher-keys.json.bad` and logged. Either way the removed
key's packages are still refused.

- **Nodes** refuse every package and recipe whose manifest names a key they do not trust, whatever
  `requireSignature` says (an unsigned package, with no key named, keeps the old rule). A loaded package whose key
  is removed stops being offered and run at once, is unloaded, and is moved to the quarantine,
  `<models>/.quarantine/<id>@<version>-<unix time>` ([MODEL_PACKAGE.md](/docs/reference/model-package/), *When a publisher key
  is removed*). If the move fails the package stays where it is, is listed as rejected, and is not loaded. The model
  leaves the list the hub routes to straight away: the Linux node sends a heartbeat, and the app's core reload
  sends a new hello. A recipe signed by the key stops applying: a waiting one is dropped, an applied one is marked
  `revoked` and its model tweaks are no longer used, and one whose key is removed while it installs is recorded as
  revoked, never as applied. `kinherd-node status` lists the quarantine with the key; the app says it in plain
  words in the notes on its home screen.
- **The hub** keeps what the key signed but stops offering it. Its package files answer 403, its recipes are no
  longer pushed (every connected node gets the trust chain and then its recipes again), and new uploads signed by
  it are refused. The Packages and Recipes pages and `GET /v1/packages` (`"revoked": true`) flag them. Delete them
  there, or upload copies signed by a trusted key.

A key that is trusted again (added back by a later update, or configured again) is offered again on the hub, and
an app's revoked recipe outcome is forgotten so the recipe applies again. Recipe outcomes and tweaks recorded
before nodes kept the recipe's publisher key are dropped once, on both nodes: the recipe applies again when the
hub sends it. On a node the quarantined packages stay
where they are: install them again from the hub.

## Package store

Uploaded packages live under `<packages.dir>/<id>/<version>/` (default `/data/packages`): `manifest.json`, the
model file it names, its labels file when `output.labels` is set, and a hub-written `.index.json` (size and
SHA-256 per file, signer, upload time). Nothing else is accepted. An upload is checked before it is moved into
place: the manifest's signature against the trusted keys, `schema`, `id`, `version` (a safe directory name),
and every file's SHA-256 against the signed manifest (`sha256` for the model, `output.labelsSha256` for the
labels, `files[]` for anything else; a labels file without a hash, an unlisted file or a missing listed file is
refused). From version 0.3.8 the hub, and `kinherd sign` before it, also refuse a manifest that no node would take, for
example without `task`, `runtime` or `memoryMB` ([MODEL_PACKAGE.md](/docs/reference/model-package/#fields)); what is stored already stays. Versions are immutable unless `?replace=1`. An optional manifest `compute` object (operations per
invoke, invokes per request, weight dtype, peak activations, delegates; [MODEL_PACKAGE.md](/docs/reference/model-package/)) is
validated too; the hub's estimator prefers it over the seeded catalogue's entry for the same model.

**Choosing a recipe for a new device.** Before a recipe exists, `GET /v1/nodes/{name}/estimate` (and the
dashboard's node page) predicts from the node's device probe which catalogue models it can run, on which backend
and how fast ([DEVICE_PROBE.md](https://github.com/kinherd/kinherd/blob/main/docs/DEVICE_PROBE.md), *Estimates*); a recipe's `models` and `verify.benchmark.expect`
can start from those numbers, and the node's `benchmark` frames then replace them.

## API

| Method | Path | Key | Notes |
|---|---|---|---|
| GET | `/v1/packages` | node, admin | `{"packages":[{"id","version","name","task","files":[{"name","size","sha256"}],"size","keyId","uploadedAt","manifest":{…signed manifest…},"urls":{"<file>":"/v1/packages/<id>/<version>/<file>"}}]}` |
| GET | `/v1/packages/{id}/{version}` | node, admin | one package |
| GET, HEAD | `/v1/packages/{id}/{version}/{file}` | **node only** | the file; `ETag: "<sha256>"`, `X-Content-SHA256`, `Accept-Ranges: bytes`, `Range` → 206, `If-Range`, `If-None-Match` → 304. Not limited by the HTTP write timeout |
| GET | `/v1/recipes/match` | node, admin | `{"device","recipes":[<signed recipe>…],"matches":[{"id","version","title","score","adapter","flavor","keyId"}]}` for the calling node's own hello device, or for query parameters `manufacturer, model, soc, os, osVersion, sdkInt, abi (comma list), ramMB`. 500 when the recipes cannot be read: try again later |
| GET | `/v1/publishers` | node, admin | `{"publishers":[{"keyId","publicKey"}]}` (the hub's trusted keys) |
| GET | `/v1/revocations` | node, admin | `{"published","list":<signed revocation list or null>}` ([REVOCATION.md](/docs/reference/revocation/)) |
| POST, GET | `/v1/admin/revocations` | admin | upload a signed revocation list / show the current one ([REVOCATION.md](/docs/reference/revocation/)) |
| GET | `/v1/trust` | node, admin | `{"updates":[<signed trust update>…]}`, oldest first; 500 while they cannot be read |
| GET | `/v1/admin/trust` | admin | `{"serial","trustedKeys","updates":[{"serial","prev","signers","createdAt","add","remove","notBefore","notAfter","doc"}]}` |
| POST | `/v1/admin/trust` | admin | body: a signed trust update → 201 `{"update":{"serial","prev"},"pushedTo":N}`; 409 if `prev` is not the latest serial or the serial exists, 403 for an unsigned update, a bad signature, or no signature by a hub-trusted key or one the chain added, 400 if invalid or expired |
| GET | `/v1/admin/recipes` | admin | latest version per id: `{"recipes":[{"id","version","title","adapter","flavor","keyId","source","createdAt","verifiedOn","failedOn","match","versions"}],"trustedKeys"}` |
| POST | `/v1/admin/recipes[?replace=1]` | admin | body: signed YAML or JSON → 201 `{"recipe":{"id","version","title","keyId"},"pushedTo":N}`; 403 bad/unknown/missing signature, 409 version exists, 400 invalid |
| POST | `/v1/admin/recipes/match` | admin | `{"device":{…fingerprint…}}` → as `/v1/recipes/match`, also the 500 |
| GET | `/v1/admin/recipes/{id}[/{version}]` | admin | `{"id","versions":[<signed>…],"status":[{"recipe","version","node","device","status","notes","createdAt"}]}` |
| DELETE | `/v1/admin/recipes/{id}[/{version}]` | admin | every connected node gets its recipes again |
| GET | `/v1/admin/packages` | admin | as `/v1/packages` |
| POST | `/v1/admin/packages[?replace=1]` | admin | body: a tar, tar.gz or zip of the package (one top-level directory is stripped), or `multipart/form-data` with the files (parts ending in `.tar`, `.tar.gz`, `.tgz`, `.zip` are unpacked) → 201 `{"package":…}`; 403 signature, 400 invalid / sha256 mismatch, 409 exists. Up to `packages.maxUploadMB` per file; Cloudflare caps bodies at 100 MB: push a larger package through an SSH tunnel to the hub's own port (`ssh -L 8080:localhost:8080 <hub host>`, then `kinherd package push -hub http://localhost:8080 <dir>`). The LAN listener (port 8443) does not take it: it serves nodes only |
| DELETE | `/v1/admin/packages/{id}/{version}` | admin | |
| GET | `/public/v1/registry/recipes` | none | latest version per id: `{"recipes":[{"id","version","title","match","node":{"adapter","flavor"},"models":[{"id","version","accelerators"}],"knownIssues","author","keyId","verifiedOn","failedOn","verifiedDevices":[{"name","manufacturer","model","soc","os","ramMB","accelerators"}],"updated"}],"count"}`; no node names, keys or addresses; cached like the other registry endpoints |

## Recipe flow on the node link

1. The node sends `hello` (with its fingerprint) and gets `welcome`.
2. The hub sends `{"type":"recipes","recipes":[<signed recipe>, …]}`, best match first (an empty list when
   nothing matches). It sends it again whenever recipes are uploaded or deleted. Pending (unapproved) nodes get
   none until they are approved.
3. The node verifies the recipe signature, downloads the packages it names (`GET /v1/packages/…`), verifies each
   manifest's signature and the files' SHA-256, installs them, applies `node.config` and the model tweaks,
   benchmarks `verify.benchmark.model`, and compares with `expect`. On Linux and on a Mac a chat model gives one short
   answer instead, and the notes have its speed in tokens per second; `expect` is not checked for it.
4. It sends the usual `benchmark` frame and `{"type":"recipeStatus","recipe":"<id>","version":<n>,
   "status":"applied|failed|skipped|revoked","notes":"…"}`. For a chat model the Linux and Mac node sends only the
   `recipeStatus`; the speed is in its notes.
5. From version 0.3.8 a node tries a recipe again by itself when a try failed for a reason that may pass. Before, the
   Android app waited for **Apply** or a new version, and the Linux and Mac node tried again each time the hub sent its
   recipes, whatever the reason was.

   The Android app does so when the hub was not reached or answered 5xx, the download was cut or the app did not survive
   the apply, and when there was too little memory: after 1, 5, 30, 120 and 360 minutes. With too little free storage
   it tries again every 2 hours, and that counts as no try. A refusal (a signature, a digest, a recipe that does not fit)
   is not repeated; **Apply** in the app or a new version starts it again. After each welcome the app starts nothing by
   itself until the trust updates, the revocation list and the recipes of that welcome are in. A recipe with packages also
   waits while the network is metered (mobile data); **Apply** starts it at once.

   The Linux and Mac node does the same after 1, 5, 30, 120 and then every 360 minutes, also when a
   package is not on the hub yet (404), so a recipe may be pushed before its package, when too little RAM was free
   for the model, and when the disk has no room for the model file and 1 GiB more. A chat model that did not load or
   answer is tried again too, for example without a llama-server or after the node paused. Without a connection to the hub
   it does not try, and no try counts. It stops when the hub no longer lists the recipe. Any other failure, such as a wrong digest or signature or a failed benchmark, is not repeated until
   the recipe (also under the same version, `kinherd recipe push -replace`), the trusted publisher keys, the pairing or
   the node's version changes. A recipe that was applied is applied again only for a new version, so raise `version` for
   every change.

   When the hub could not read the recipes in its database, it sends the list later on the same connection. With
   the first list of each connection a node sends the last `recipeStatus` again, because the earlier connection may have
   been dead already when the recipe ended: the app for every recipe on the list, the Linux and Mac node for its last one.
6. The hub stores the latest status per recipe version and node, with the node's device in the registry's device
   table. "Verified on N devices" counts distinct devices (manufacturer, model, SoC, OS) with `applied`.

## Share a chat model from a computer

Other people can use a chat model on your Linux computer or Mac only when it is a signed package of the hub. You need the
admin key of the hub, a model as one `.gguf` file, and a node from version 0.3.8 on. `kinherd` is the
[admin command](#cli-servercmdkinherd); it reads `AIGW_HUB` and `AIGW_ADMIN_KEY`.

1. **Install llama.cpp** on the computer: [how to](/docs/reference/chat-models/#1-install-llamacpp).
2. **Make a publisher key** and note the key id it prints. Put the content of `publisher.pub` into `AIGW_PUBLISHER_KEYS` of
   the hub and restart the hub.

   ```sh
   kinherd keygen -out ~/.aigw -name publisher
   ```
3. **Let the computer trust the key.** Pair it with the key id, then start the node:

   ```sh
   kinherd-node pair <hub address> --publisher <key id>
   kinherd-node install
   ```

   On a computer that is paired already, add `--again` to `pair` and a `--publisher` for every key it should trust, also
   for those it trusts now: packages of a key you leave out stop. The hub then lists the computer as a new node, and you
   approve it again.
4. **Make the package.** Put the model and a `manifest.json` into a folder, here `my-chat/`. `memoryMB` is what the model
   needs when it is loaded. All fields: [Chat packages](/docs/reference/model-package/#chat-packages).

   ```json
   {
     "schema": 1, "id": "my-chat", "version": "1",
     "name": "My chat model",
     "task": "chat", "runtime": "llama.cpp",
     "file": "my-chat.gguf", "sha256": "",
     "accelerators": ["cpu"], "memoryMB": 2000,
     "llm": {"contextSize": 4096, "maxTokens": 2048}
   }
   ```
5. **Sign it and push it.** The hub takes files up to 4096 MB; for a larger model raise `AIGW_PACKAGES_MAX_UPLOAD_MB` first.

   ```sh
   kinherd sign -hash -key ~/.aigw/publisher.key my-chat/manifest.json
   kinherd package push my-chat
   ```
6. **Say which computers get it** in `my-chat.yaml`. For Linux write `os: {linux: ">=5"}` and `adapter: linux`.

   ```yaml
   schema: 1
   id: my-chat-mac
   version: 1
   title: My chat model on my Macs
   match:
     os: {mac: ">=14"}
   node:
     adapter: mac
   models:
     - id: my-chat
       version: "1"
   verify:
     benchmark: {model: my-chat}
   ```

   ```sh
   kinherd sign -key ~/.aigw/publisher.key my-chat.yaml
   kinherd recipe push my-chat.yaml
   ```
7. **Look at the computer.** It starts when it may serve: by default on mains power and after 10 minutes without use. It
   downloads the model, loads it and asks it for one short answer. `kinherd-node status` then says under *Recipe*
   `applied` with the speed, or `failed` with the reason and whether it tries again. Under *Chat* it names the package,
   its version and who signed it, and says `others may use it: yes`, or `no` with the reason. After a new connection
   the *Recipe* line has only the result and the time; the hub keeps the speed.
8. **Offer it.** `yes` means that the computer takes requests of others. Who may send them is up to you: for family
   and friends share the computer in a [group](https://github.com/kinherd/kinherd/blob/main/docs/GROUPS.md). On a hub with credits open *Credits* while the model is loaded,
   switch the model on for others and set its price. The hub needs a suggested price for the model first
   ([CREDITS.md](https://github.com/kinherd/kinherd/blob/main/docs/CREDITS.md)).

What others can ask of it, and what stops it: [A chat model from a package](/docs/reference/chat-models/#a-chat-model-from-a-package).

## Chat recipe gates

`kinherd-node gates` checks that a llama.cpp chat model really works on this machine and prints a **proof
record**: six gates (and a recipe's own task gate, below), run in order against any OpenAI-compatible endpoint (llama-server's `/v1`, or a hub's
`/openai/v1` with a client key). It exits 1 when a gate fails.

```sh
# the node's own llama-server: -llm finds its address (a unix socket or a port, under *Chat* in `kinherd-node status`)
kinherd-node gates -llm qwen2.5-1.5b-instruct -recipe linux-qwen2.5-1.5b@1 -o proof.json
# through the hub, with a client key
OPENAI_API_KEY=sk-aigw-… kinherd-node gates -url https://<hub-host>/openai/v1 -model qwen2.5-1.5b-instruct -ctx 4096 -min-tps 10
```

| Gate | Passes when |
|---|---|
| `load` | `GET /models` answers 200 and lists the model (`-wait` retries while it loads); when it fails, the other gates are skipped |
| `chat` | asked to repeat a random word, the answer contains it and `finish_reason` is `stop` |
| `reasoning` | a two-step word problem with random numbers: the number after `Answer:` (else the last number) is right; a separate `reasoning_content` or `<think>` block is allowed and noted |
| `tool` | with one tool, `get_code`, the model calls it; after the tool result (a random code such as `K7QM-3XPD`) its answer repeats the code exactly |
| `needle` | a random code hidden at a random depth (10–90 %) of filler that fills 85 % of `-ctx` comes back exactly; the reported `prompt_tokens` must be between 80 % and 100 % of `-ctx`, so a server with a smaller real context fails |
| `speed` | a streamed answer of 128 tokens: tokens per second between the first and the last token reach `-min-tps` (default 5), over at least 16 tokens |

`-ctx` is what one request may use: with `-llm` it is the model's `contextSize / parallel`, because llama-server
splits the context between its slots. The needle sizes its prompt from two short calibration requests, so it needs
`usage.prompt_tokens` in answers (llama-server and the hub send it). Prefill speed is llama-server's own
`timings.prompt_per_second` when the answer has it, else prompt tokens divided by the request time (a lower bound).
Requests use `temperature: 0`.

The record (schema 1):

```json
{"type": "recipeProof", "schema": 1,
 "recipe": "linux-qwen2.5-1.5b", "recipeVersion": 1, "model": "qwen2.5-1.5b-instruct",
 "at": "2026-11-24T12:00:00Z", "device": {"manufacturer": "…", "model": "…", "soc": "…", "os": "…", "ramMB": 16000},
 "backend": "llama.cpp-vulkan", "contextSize": 4096,
 "launchSha256": "<64 hex>", "sandbox": "systemd", "logSha256": "<64 hex>",
 "modelSha256": ["<64 hex>"], "binarySha256": "<64 hex>", "librarySha256": {"libllama.so": "<64 hex>"},
 "specType": "ngram-mod",
 "gates": [{"gate": "load", "pass": true, "ms": 12, "detail": "listed by /models"}, …],
 "passed": ["load", "chat", "reasoning", "tool", "needle", "speed"], "failed": [],
 "tps": 41.3, "prefillTps": 812.5, "minTps": 5, "result": "pass", "harness": "kinherd-node 0.1.0"}
```

- `device` is the hello device facts (`kinherd-node probe -facts`; `-no-device` leaves it out).
- `launchSha256` is the SHA-256 of the rendered llama-server command line, as the compact JSON array of its
  strings (no HTML escaping). The node renders it the same way on every machine: the binary and the `--model` /
  `--mmproj` / `-md` (draft) values and the `--lora-scaled` file cut to their file names (the adapter's
  `:<scale>` stays; [LLM.md](/docs/reference/chat-models/#lora-adapters)) (with a draft and `gpuLayers`, the node adds
  `--gpu-layers-draft <gpuLayers>` unless `args` set the draft's layers), and `--host 127.0.0.1 --port 0` (also when llama-server
  listens on a unix socket: the address is not part of it). A model with `env` ([LLM.md](/docs/reference/chat-models/#llama-servers-environment))
  has its pairs first, sorted, as `KEY=VALUE` strings before the binary (as a shell writes them:
  `["GGML_METAL_PQ2_COEF=1", "llama-server", …]`); a model without `env` has none, so its hash is the same as
  before the key existed. `runtime` is not part of it. With `-llm` it is computed from `config.json`; for a
  server you start yourself, pass `-launch-sha256`.
- `sandbox` is what contained the node's own llama-server for the `-llm` model during the run (`systemd`,
  `bwrap`, `sandbox-exec` or `none`; [LLM.md](/docs/reference/chat-models/#sandbox)), from the running node's status; absent when no node
  runs the model or `-url` names another server. `sandboxChecked` says the node checked that sandbox on the
  running process (Linux), and `sandboxMissing` lists the protections that were not in place.
- `specType` is the launch's speculative decoding type (`none`, `ngram-mod`, `draft-mtp`; [LLM.md](/docs/reference/chat-models/#speculative-decoding)):
  `draft-mtp` is not bit-exact on every backend. `env` lists the model's env pairs and `runtime` its `runtime`
  label (where the pinned binary comes from, such as `PrismML-Eng/llama.cpp@prism-b12178-03ec600`).
- `modelSha256` (one per shard), `mmprojSha256`, `draftSha256`, `loraSha256`, `binarySha256` and `librarySha256` (file name →
  digest) are the digests of the `-llm` model's files, checked against their pins in this run ([LLM.md](/docs/reference/chat-models/#pinning)). The run
  stops when a pin does not match.
- What the record takes from the running node's status (`sandboxMissing`, `engineTail`) has the user's home
  directory replaced by `~`, so a record can be shared; the node's own status keeps the full paths.
- `engineTail` is set only when the speed gate failed: the last lines (at most 8, each cut to about 200
  bytes) of the node's llama-server output during the run, from its status (`lastOutput`).
- `logSha256` is the SHA-256 of the file given with `-log` (llama-server's output during the run), so the log can
  be shown later and matched to the record.

### Task gate

A recipe for one job (a home assistant, a coding helper) can add a seventh gate, `task`: its own held-out prompts,
scored strictly, with a floor per suite. The six gates say the model works; the task gate says it still does the
job it was tuned for, and has not lost its general skills.

```sh
kinherd-node gates -llm home-assistant-e2b -task ha-task.jsonl -task-sha256 <64 hex> \
  -task-min generic=0.93,conventions=0.70,general=0.93 -task-template-kwargs '{"enable_thinking":false}'
```

The fixture is JSON Lines, one row per prompt: `suite`, `messages` (sent as they are), optional `tools` and
`maxTokens` (default 400), and `expect`. Every request uses `temperature: 0`. Unknown fields, a row without a
suite or messages, and a suite without a floor (or a floor without rows) are refused before anything runs; the
file must have the pinned SHA-256. `expect.kind` is one of:

| Kind | Passes when |
|---|---|
| `call` | the first tool call is `name` with every `args` value: numbers equal (also when sent as strings), `true`/`false` as booleans, strings case- and space-insensitive and without a leading "the" or "my"; an argument listed in `fuzzy` passes when it has all the expected key words (stop words left out) |
| `calls` | each of `calls` (`name`, `args`, `fuzzy`) is matched by a different returned call, and no call is left over; an empty list means no call |
| `none` | no tool call |
| `chat` | a non-empty answer without a tool call that does not contain `refusal` (when set) |
| `followup` | no tool call, and the answer contains every `mustContain` (case-insensitive) |
| `exact` | no tool call, and the answer without punctuation is `text` (case-insensitive) |
| `reasoning` | no tool call, and the last integer in the answer (`1,234` counts) is `answer` |

A failed request counts as a wrong answer. The gate passes when every suite's share of right answers reaches its
floor; the record gets `task`: the fixture's digest and, per suite, `n`, `acc` (3 decimals), `min` and `pass`.
Without `-task` there is no seventh gate and the record is as before.

## Dashboard

- **Recipes:** list (version, adapter/flavor, verified-on count, signer, source), a page per recipe (signed
  document, versions, node reports, delete), upload of a signed recipe (file or pasted).
- **Packages:** list (files with size and SHA-256, signer), upload (archive or files), delete.

## CLI (`server/cmd/kinherd`)

```sh
go build -o kinherd ./cmd/kinherd
export AIGW_HUB=https://<hub-host> AIGW_ADMIN_KEY_FILE=path/to/admin.key
kinherd keygen -out DIR -name publisher                    # Ed25519 key pair
kinherd sign -key publisher.key recipe.yaml manifest.json  # in place; YAML keeps comments; -o OUT for one file; refuses what the hub would refuse
kinherd sign -hash -key publisher.key models/x/manifest.json  # first fill sha256, output.labelsSha256, files[] from disk
kinherd verify -pub publisher.pub [-dev] FILE…             # also checks a manifest's model sha256 when the file is beside it
kinherd recipe push [-replace] recipe.yaml…
kinherd recipe match -adb SERIAL                           # the hub's recipes for a device on adb
kinherd package push [-replace] models/clip-l14-336        # streams the directory as tar
kinherd trust new -prev N [-add K.pub=NAME] [-remove KEYID] [-days 180] [-threshold N] -o FILE   # unsigned trust update
kinherd trust sign -key K.key FILE                         # add a signature (repeat with other keys for a threshold)
kinherd trust verify -pub K.pub [-dev] [-serial N] FILE…   # apply in order as a node would; prints the resulting keys
kinherd trust push FILE… / kinherd trust list                 # upload to the hub / show its chain
kinherd revoke new -serial N [-package ID@VER[#SHA]]… [-recipe ID@VER]… [-from OLD] [-days 7] [-key K.key] -o FILE  # REVOCATION.md
kinherd revoke sign -key K.key FILE / revoke verify -pub K.pub FILE / revoke push FILE / revoke list
kinherd pair / kinherd device add                             # see PAIRING.md
```

## Seed recipes

`server/seed/recipes/*.yaml` are embedded and stored on first start (each id+version once; deleting one keeps it
deleted):

| id | Device | Node | Models | Verify |
|---|---|---|---|---|
| `tcl-smart-tv-pro-mt9689` | TCL Smart TV Pro, MT9689 / mt5879, Android ≥ 14, armeabi-v7a | nnapi, `listen: false`, `memoryBudgetMB: 300` | efficientnet-lite4-int8 1.0.0, `nnapiAccelerator: mtk-mdla_shim`, `mmapModel` | p50 invoke < 40 ms |
| `google-pixel-7-pro` | Google Pixel 7 Pro, Tensor G2 / GS201, arm64-v8a | litert2, `keepAwake: true` | clip-l14-336 1, gpu → cpu | p50 total < 2000 ms |

After editing one, raise its `version` and run `server/scripts/sign-seeds.sh`. The hub seeds a recipe signed by any key in
`server/seed/keys/*.pub` (the DEV key, and a release key added there during a key rotation:
`KINHERD_SEED_KEY=<release.key> server/scripts/sign-seeds.sh` signs with it and copies its public half next to the DEV
key). A seed is stored once per `id@version`, so a re-signed seed reaches existing hubs only with a raised `version`.
