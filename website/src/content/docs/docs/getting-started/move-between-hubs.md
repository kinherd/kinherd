---
title: "Move between hubs"
description: "Take an account to another hub: what moves, what does not, and which directions work today."
sidebar:
  order: 7
---

You can take an account from one hub to another in one file. It works for people with an account; the hub's own operator
account (the admin key) has nothing to sign in with, so there is nothing to move.

| From | To | Today |
|---|---|---|
| a hub that someone runs | another hub that someone runs | works |
| Kinherd Cloud | your own hub | works |
| your own hub | Kinherd Cloud | does not work yet: the file cannot be imported there. Make a new account and pair your devices again |

**What moves:** the account name, its alert settings, your client keys with their settings, the names of your
devices, and the groups and teams you own. The limits are in the file too, but the new hub gives the account its own
limits unless its operator keeps those of the file.

**What does not move, and what you do instead:**

| Does not move | Do this on the new hub |
|---|---|
| the secrets of your client keys | every key gets a new secret, shown once. Put the new secrets and the new address into your apps |
| passkeys, recovery codes and sign-ins | create a passkey with the enrolment link (it works once, for 24 hours) |
| the devices' own keys | pair each device again; it keeps its name and its settings on the device |
| devices shared in a group | share them again after pairing |
| group members | they need an account on the new hub, and are invited again |
| the address of an alert webhook | enter it again |
| usage history and account events | they stay readable in the file |
| credits | they stay on the old hub |

## The steps

1. **On the old hub** choose *Security*, *Download my data*. If your account is disabled, use *Download your data* on the
   sign-in page. Both ask for your passkey.
2. **On the new hub** the operator imports the file. On your own hub that is you, with the
   [`kinherd` command](/docs/getting-started/image-models/#1-make-a-publisher-key) and the admin key:

   ```sh
   export AIGW_HUB=http://localhost:8080 AIGW_ADMIN_KEY=<admin key>
   kinherd import aigw-export-NAME-DATE.json
   ```

   For a move between two hubs of your own, `kinherd import -keep-limits FILE` (from version 0.3.8) keeps the limits of the file.

   The account name must be free there. The command prints the new secrets and the enrolment link. The link needs the
   hub's https address with a domain name, because passkeys do not work without one; only on the hub's own computer
   `PUBLIC_BASE=http://localhost:8080` is enough
   ([Accounts for your family](/docs/getting-started/hub/#accounts-for-your-family)).
3. **Open the link**, create a passkey and save the new recovery codes.
4. **Pair each device again.** On a computer: `kinherd-node reset`, `kinherd-node pair <new hub>`, then
   `kinherd-node install --restart`. In the app: *Reset pairing* in its settings, then *Pair with your hub*. The reset also
   removes the device's old key on the old hub when that one can be reached (`kinherd-node uninstall` does not).
5. **Try an app with its new key** before you delete the account on the old hub.

<!-- Below: "Export and import" of docs/ACCOUNTS.md, imported by pnpm sync:docs. Edit the source. -->

## Export and import

Every account can take its data elsewhere, **always and free**: also when the operator has disabled it (it cannot
sign in, but it can still download its file). Only a deleted account cannot: its sign-in and passkeys are gone.

- **The account**: *Security → Your data → Download my data*, or on the sign-in page *Download your data* (for a
  disabled account). Both ask for a passkey: a signed-in session confirmed in the last 10 minutes, or the export
  ceremony, a passkey assertion that grants one download within 5 minutes and creates no session.
  `GET /account/export` serves the file.
- **The operator**: `GET /v1/admin/accounts/{id}/export` or `kinherd export -owner ID > alice.json`.
- **Import** (operator, on the new hub): `POST /v1/admin/import` or `kinherd import alice.json`. The handle must be
  free there (409 otherwise); the answer shows the re-issued client key secrets once and a **one-time enrolment
  link** (`/account/enrol?code=…`, 24 hours, single use, stored as a SHA-256 hash). The person opens it, registers a
  passkey on the new hub and gets new recovery codes. `POST /v1/admin/accounts/{id}/enrolment` makes a new link when
  the first one expired. The account gets the limits this hub gives a new account; from version
  0.3.8 `kinherd import -keep-limits alice.json` (`POST /v1/admin/import?keepLimits=1`) keeps the ones in the file, for a move
  between two hubs of your own.

The file is `aigw-export-v1`, one JSON object ([JSON Schema](https://github.com/kinherd/kinherd/blob/main/docs/schema/aigw-export-v1.schema.json)):

| Part | Exported | On import |
|---|---|---|
| `owner`, `account` | owner id and name, handle, display name, status, limits and caps, alert settings with the webhook's origin only | a new owner and sign-in with the same handle, active, no passkey (enrolment link); the limits of this hub, unless the operator keeps the file's |
| `keys` | client keys: name, scopes, rate, quota, enabled, routing, local, shared, team, budget, token limit, created, last used | re-issued: same settings, new secrets shown once (hub A's secrets stop at hub A) |
| `nodes` | name, created, last seen, models served, public device key (`alg`, `pub`), fingerprint and short fingerprint | placeholders awaiting pairing; the device pairs again (device flow) and keeps its device key, so client pins stay valid; when it proves the same key, it takes the placeholder's place |
| `pairings` | approval history (node, status, source, dates) | kept in the file only |
| `groups` | groups the account owns, members by handle, shared devices | the groups, under the same names; members with an active account on the new hub are invited again, unless they already have 2 open invitations from this account or 50 in all; shares are made again after pairing |
| `teams` | name, budget, period, rate and token limits, model allow-list | created; keys keep their team |
| `usage`, `events` (optional) | daily usage rows (13 months), account events (12 months, without IP addresses) | kept in the file only |

**Never in the file**: key secrets, their hashes or prefixes, node tokens, passkeys and credential ids, WebAuthn
ids, recovery codes, sessions, the hub's pepper, ticket keys or admin key, webhook URLs (their path and query are
often secret) and request content. Import treats the file as untrusted: at most 16 MiB, the version is checked
first, unknown fields are refused, every array and string is bounded, names are checked with the hub's rules and
kept inside the account's namespace (`<handle>.<name>`), a device fingerprint must be the SHA-256 of its key, and
everything is created in one transaction or not at all.

With [credits](https://github.com/kinherd/kinherd/blob/main/docs/CREDITS.md): the prices set for devices, which models they share for credits and the price limits of keys are
not in the file, and an imported key uses only its account's devices. Set them again after the move.
