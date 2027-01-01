---
title: "Revocation lists"
description: "Signed lists that withdraw packages, recipes and keys from every node: format, delivery and what a node does."
---

<!-- Imported from docs/REVOCATION.md by pnpm sync:docs. Edit the source. -->

A revocation list switches a model or recipe off everywhere. A publisher signs it. The hub stores it, stops
offering what it names, and sends it to every node. Each node unloads what it names and moves it to the
quarantine. A node that cannot get a fresh list stops serving other owners.

Deleting a package on the hub is not enough: installed copies stay on the nodes. Removing a publisher key
([RECIPES.md](/docs/reference/recipes/), *When a key is removed*) stops everything that key signed. A revocation list is the
finer tool: one package version, one manifest, or one recipe.

## Format

```json
{"type": "revocations", "schema": 1,
 "serial": 7,
 "issuedAt": "2026-11-26T12:00:00Z", "notAfter": "2026-12-03T12:00:00Z",
 "packages": [{"id": "clip-l14-336", "version": "1"},
              {"id": "qwen2.5-1.5b-instruct", "version": "*", "manifestSha256": "<64 hex>"}],
 "recipes": [{"id": "google-pixel-7-pro", "version": 2}, {"id": "tcl-smart-tv-pro-mt9689", "version": "*"}],
 "note": "bad weights in clip 1",
 "signature": {"keyId": "<16 hex>", "sig": "<base64 Ed25519>"}}
```

| Field | Rule |
|---|---|
| `type`, `schema` | `"revocations"`, `1`. Unknown fields are refused, at every level. |
| `serial` | Integer ≥ 1. A list replaces every earlier one. The hub only stores a serial above its highest, and at most 1000 above it. A node never takes a serial below the one it has, nor more than 1000 above it (a node without a list takes any serial). So one list with a huge serial cannot lock every later list out. A node that fell more than 1000 serials behind (offline a long time while lists were published) refuses the hub's list: pair it again, or delete its `revocations.json` (Linux `<state>/revocations.json`, Android app data) so it takes the current list as its first. |
| `issuedAt`, `notAfter` | UTC, `YYYY-MM-DDTHH:MM:SSZ`. `notAfter` is at most 31 days after `issuedAt`. A list is refused after `notAfter`, and when `issuedAt` is more than 5 minutes ahead of the reader's clock. |
| `packages` | At most 256. `id`, `version` (a package version, or `"*"` for all), optional `manifestSha256` (the SHA-256 of one signed `manifest.json`). A model that does not report a manifest hash matches every entry for its id and version. |
| `recipes` | At most 256. `id` and `version` (an integer, or `"*"`). |
| `note` | Optional, at most 500 characters. |
| `signature` | The manifest signature ([RECIPES.md](/docs/reference/recipes/), *Signing*): Ed25519 over the canonical JSON of the document without `signature`. The signer must be a publisher key the reader trusts now. |

The document is at most 64 KiB. A list is complete: entries left out of the next list are no longer revoked.
Any trusted publisher key can revoke anything, not only what it signed.

The shared test vector is `server/internal/revocation/testdata/revocations-vector.json`. The Linux node
(`node-linux/internal/trust/testdata`) and the app (`app/src/test/resources`) read the same file. Regenerate it with
`KINHERD_WRITE_VECTOR=1 go test ./internal/revocation` in `server`, then copy it.

## CLI

```sh
cd server
# a new list: repeat every entry that should stay revoked (-from copies the last list's entries)
go run ./cmd/kinherd revoke new -serial 8 -from revoke-7.json -package clip-l14-336@1 -recipe google-pixel-7-pro@2 \
  -days 7 -key ~/secure/aigw/publisher.key -o revoke-8.json
go run ./cmd/kinherd revoke verify -pub ~/secure/aigw/publisher.pub revoke-8.json
go run ./cmd/kinherd revoke push revoke-8.json      # stored and sent to every connected node
go run ./cmd/kinherd revoke list                    # the current list, and whether other owners are refused
```

`-package` takes `ID@VERSION`, `ID@*` or `ID@VERSION#MANIFEST_SHA256`. `-recipe` takes `ID@VERSION` or `ID@*`.
Without `-key`, sign later with `kinherd revoke sign -key K.key FILE`. Keep the files: the next list starts from
the last one.

## Hub

| Method | Path | Key | Notes |
|---|---|---|---|
| POST | `/v1/admin/revocations` | admin | body: a signed list → 201 `{"list":{"serial","signer","notAfter"},"pushedTo":N}`; 403 not signed by a key the hub trusts now, 409 serial not above the stored ones, 400 invalid, expired or issued in the future |
| GET | `/v1/admin/revocations` | admin | `{"published","current":{"serial","signer","issuedAt","notAfter","expired","packages","recipes","note"},"lists":[{"serial","signer","notAfter","createdAt"}],"otherOwnersRefused"?}` |
| GET | `/v1/revocations` | node, admin | `{"published": bool, "list": <signed list or null>}`: what nodes poll |

The hub's **current list** is the stored list with the highest serial whose signature verifies against the
publisher keys it trusts now. If its key is removed, the next lower list signed by a trusted key counts. Removing a
key never un-revokes: the newest stored list was checked when it was uploaded, so its entries stay enforced too
until a fresh list from a trusted key is uploaded. Until then the hub also counts itself stale and refuses other
owners' jobs, as nodes do. `GET /v1/admin/revocations` then says *list in force signed by a removed key* (`warning`,
`newestSignedByRemovedKey`). **A removed signer means: upload a fresh list now**, signed by a key the hub still
trusts. A newest stored list that no longer parses (a damaged row) is logged as an error and fails closed the same
way. The hub loads its stored lists at start also when its trust
chain cannot be read; no list verifies then, so it fails closed for other owners.

While the current list names a package or recipe, the hub:

- routes no job to a node model it names (relay, chat, sealed, market, groups, credits), and issues no ticket for it;
- answers 403 for its files and leaves it out of `GET /v1/packages` for node keys (admin keys see `"revokedBy": N`);
- does not offer it for sharing (a chat model must match a stored, non-revoked manifest);
- does not push, match or list the recipe (node pushes, `GET /v1/recipes/match`, the public registry), and flags it
  on the admin recipe list.

After an upload the hub sends `{"type":"revocations","list":…}` to every connected node, then their recipes again.
After every welcome it sends the trust chain, then the list, then the recipes ([NODE_PROTOCOL.md](/docs/reference/node-protocol/)).

**The switch.** A hub that never stored a list changes nothing: no list, no rule. Once a list is stored, the hub
*publishes lists*: every welcome carries `"revocations": true`, and that never goes back. From then on, nodes and
the hub fail closed for other owners.

**The hub's own max age.** Once it publishes lists, the hub refuses every job for another owner (market, groups,
credits) while no current list exists or the current one is past its `notAfter`. The owner's own jobs keep
running. `GET /v1/admin/revocations` and `kinherd revoke list` then say why in `otherOwnersRefused`. Upload a
freshly signed list to end it.

Every run frame and every ticket the hub issues says `"otherOwner"`, `true` or `false`; a node registered over
HTTPS gets the header `X-Kinherd-Other-Owner: 1` or `0`. A node that holds a list (or whose hub publishes lists)
treats a job that does not say as another owner's.

**Old nodes.** Nodes that apply lists announce the hello feature `revocations`. Once the hub publishes lists, it
offers other owners' jobs only to nodes that announced it. Older nodes, and nodes registered over HTTPS (they send
no hello), keep serving their own owner only.

## Nodes

The Linux node and the app behave the same.

- **Taking a list.** From the `revocations` frame, and from `GET /v1/revocations`, asked after every welcome and
  every `revocationFetchMinutes` (default 15). The list must be signed by a publisher key the node trusts, not
  expired, and its serial not below the stored one. The same list again only confirms it. The list and its serial
  are stored (`<state>/revocations.json` on Linux, app-internal `revocations.json` on Android) per pairing: a node
  paired with another hub starts over. If the stored list no longer parses, its serial is kept.
- **Android in HTTP registration mode** (a `hub` block without the WebSocket link) asks `GET /v1/revocations` with
  its node token after each registration (every 30 s) and applies the list the same way. The hub's calls carry
  `X-Kinherd-Other-Owner`.
- **Applying it at once.** A loaded package it names stops serving, is unloaded and moved to the quarantine
  `<models>/.quarantine/<id>@<version>-<unix time>` with reason `revoked by list serial N`
  ([MODEL_PACKAGE.md](/docs/reference/model-package/), *When a publisher key is removed*). Copies on disk move too, also at the
  next start. A chat model it names leaves the hub's list; on Linux its llama-server stops and stays off. A waiting recipe it names is dropped. An applied one is
  marked `revoked` (reported to the hub as recipe status `revoked`) and its model tweaks are dropped. A recipe it names is never chosen or applied, also when the
  list arrives while the recipe waits. The app reloads its core for this. The model leaves the list the hub routes
  to straight away.
- **Max age.** Once the node holds a list, or a welcome said the hub publishes lists, it refuses jobs for other
  owners while the list is missing, past `notAfter`, no longer signed by a key it trusts, or not confirmed by the
  hub for longer than `revocationMaxAgeHours` (default 24). A confirmation time in the future (a clock moved back,
  an edited file) counts as stale. That covers hub jobs and direct tickets with
  `"otherOwner": true`. They get 503 `unavailable` with the reason. The owner's own jobs keep running.
  `kinherd-node status` and the app's home screen show the list and the warning.
- **Direct tickets** ([DIRECT.md](https://github.com/kinherd/kinherd/blob/main/docs/DIRECT.md)) stay short (60 s). A node refuses a ticket for a model the list names,
  or one it does not serve, and a ticket for another owner follows the max-age rule.

## Cadence

Sign a new list before the current one expires. The CLI default is 7 days, the maximum 31. A good rhythm: sign
weekly with `-days 7`, or daily from a scheduled job with `-days 3`. The serial must rise each time, even when
nothing changed. A node that cannot reach its hub stops serving other owners after `revocationMaxAgeHours`; it
serves them again once the hub confirms the list.

## Local access

The Linux node opens no port of its own. Jobs come over the outbound hub link only. Its one listener is
llama-server on loopback (`--host 127.0.0.1`); a test checks the sources for other listeners.

The app's LAN API accepts bearer tokens from `gateway.conf` (`"tokens"`) and, in HTTP registration mode, a random
per-start callback token. The hub cannot see or revoke these. So on a node paired with a hub they work only under a
**hub lease**:

- every accepted hub contact renews the lease for `localTokenHours` (default 24): a welcome, a 200 from
  `GET /v1/revocations` (every 15 minutes), an accepted node registration;
- a refused contact ends it at once: HTTP 401, or close code 4401 (the hub revoked or unpaired this node). A 403 on
  `GET /v1/revocations` ends it only once the hub said it publishes lists; from a hub that never did, 403 and 404
  mean it has no revocation lists (an older hub refuses the path for node keys), and the lease is kept;
- a welcome that says `pending` (not approved yet) does not renew it;
- until the first contact after pairing there is no lease. The lease is kept in app-internal `hub-lease.json` with
  the pairing it belongs to, so a restart keeps what is left and a new pairing starts with none. A confirmation
  time in the future does not count.

A node the hub switches off stops serving its LAN clients within one check. A node cut off from its hub stops
after the lease runs out. Without a hub (standalone), tokens work as before. Any token may carry an expiry of its
own: `"<token>": {"client": "ha", "expiresAt": "2026-12-31T00:00:00Z"}`. The home screen shows each token's age
(from when this device first saw it) and when it expires, or *refused (no hub lease)*.

## Configuration

| Where | Setting | Default |
|---|---|---|
| Linux `config.json` | `revocationMaxAgeHours`, `revocationFetchMinutes` | 24, 15 |
| `gateway.conf` | `revocationMaxAgeHours`, `revocationFetchMinutes`, `localTokenHours` | 24, 15, 24 |
| `gateway.conf` tokens | `"expiresAt"` per token | none |

## Accepted limits

- **One trust tier.** Any publisher key the hub and nodes trust can publish the next list. A trusted key can therefore
  un-revoke something by publishing a list without it. Keep publisher keys few and offline.
- **Nodes report their own models.** A dishonest node can misreport a model's version or manifest digest to slip
  past an entry for one version or one manifest. Against a bad actor, revoke with `"version": "*"` and no
  `manifestSha256`. Honest nodes also check what is on their disk.
- **The hub labels jobs.** A node trusts the hub's `otherOwner` flag, as it trusts the hub's routing.
