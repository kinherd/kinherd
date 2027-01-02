# Accounts

People get an account on a hub and use it without asking the operator for each step: they sign in with a passkey,
see their own nodes, keys and usage, create and revoke their own client keys, and pair their own devices. The operator
(the admin key) keeps full control over every account. An account's keys reach its own nodes and the ones shared with it
in a [group](GROUPS.md), not the operator's nodes.

## Principles

- **No passwords.** Sign-in is a passkey (WebAuthn). Ten single-use recovery codes, shown once at registration, are
  the fallback for a lost passkey. A recovery code signs you in once and asks you to add a new passkey.
- **Accounts are owners.** The hub already has owners (`owners`, owner 1 = the operator); every key carries one. An
  account is a sign-in identity for one owner. All existing data stays owner 1's.
- **Owner-scoped, never admin-scoped.** Everything under `/account` reads and writes only rows of the signed-in
  owner. Queries take the owner id from the session, never from the request.
- **The operator decides who may join.** Registration policy: `invite` (default), `open`, or `closed`.
- **Separate from the admin dashboard.** `/admin` keeps its admin-key login and its own cookie. An account session
  never grants admin rights, and the admin key is not an account.

## Registration policy

| Policy | Who can create an account |
|---|---|
| `invite` (default) | anyone holding a valid invite link from the operator (single-use by default, expires after 7 days) |
| `open` | anyone who reaches the hub, subject to the rate limits and the account cap |
| `closed` | nobody; existing accounts keep working |

Config `accounts.registration` / `AIGW_ACCOUNTS_REGISTRATION` sets the default; the operator can change it in
`/admin/accounts` or with `PUT /v1/admin/accounts/policy`, which store it in the database and win over the config.
`accounts.maxAccounts` (default 50) caps the total, and the operator can change the cap the same way. New accounts get default limits from `accounts.defaults` (client keys, nodes, rate per minute, daily quota);
the operator can change any account's limits later.

## Passkeys

- Library: `github.com/go-webauthn/webauthn`.
- Relying party ID: the host of `publicBase` (for example `ai.example.com`) unless `accounts.rpID` /
  `AIGW_ACCOUNTS_RP_ID` names a registrable parent of it (`example.com`), so that passkeys also work on sibling hosts
  listed in `accounts.extraOrigins`. Anything else (another domain, a deeper name, a public suffix such as `co.uk`,
  an IP address) stops the hub at startup with an `accounts.rpID` error. Passkeys are bound to the RP ID, so changing
  it later means everyone registers a new passkey (recovery codes still work). Allowed origins: `publicBase` plus
  `accounts.extraOrigins`. WebAuthn does not accept IP addresses as an RP ID, so the LAN listener
  (`https://192.168.x.y:8443`) cannot offer passkey sign-in. Sign-in happens on the public URL, or on `localhost`
  for a hub on the same machine (`PUBLIC_BASE=http://localhost:8080`; pairing codes and links then name `localhost`
  too). A hub without a domain of its own therefore has no accounts for other people; its
  operator uses the dashboard and the admin key.
- Resident keys (discoverable credentials) are preferred, so sign-in is "Sign in with a passkey" with no username;
  user verification is required. Attestation: `none` (we do not restrict authenticators).
- An account may hold several passkeys (phone, laptop, security key) and name and remove them; removing the last one
  is refused unless unused recovery codes remain.
- The sign counter and backup flags are stored and updated. A counter that does not go up is a sign of a copied
  passkey: the sign-in, confirmation or export is refused (401, with the reason on the page), with one log line and one
  entry in the account's activity. Passkeys that always report 0, as synced ones do, are not affected.

## Sessions and CSRF

- The session token is 256 bits from `crypto/rand`, stored hashed (SHA-256) in `account_sessions`, so a hub
  restart or redeploy does not sign people out and a database leak does not hand out sessions.
- Cookie `aigw_account`: `Secure; HttpOnly; SameSite=Strict; Path=/account`; without `Secure` only over plain http on
  `localhost` or a loopback address, without a proxy header and without an `https://` `PUBLIC_BASE`. 12 h idle
  timeout, 30 days absolute. The token rotates on sign-in and on every privilege change (adding a passkey, using a
  recovery code).
- **Clean-up.** At the start and every 6 hours the hub deletes what stopped working more than 30 days ago: ended
  sessions, pairing codes, device requests, enrolment codes and used recovery codes (the newest pairing code and device
  request [stay](PAIRING.md)). Invites are kept for good, and the account's activity follows
  `audit.accountEventsDays`. Failed dashboard sign-ins are held in memory only, for the 15 minutes they count. The
  operator's list takes an account's last activity from its sessions, passkeys and keys, so for an account unused for
  longer than that it shows the last sign-in or key use.
- CSRF: every request with a method other than GET and HEAD must carry the session's CSRF token (a separate 256-bit
  value, compared in constant time) and pass the same-origin check (Origin/Referer must be the hub); `/admin` has the
  same rule. WebAuthn ceremonies are JSON POSTs with the token in a header. A form whose token no longer matches (a tab left
  open across a sign-out or a new sign-in) is refused with a page that links back to where it came from, or, with
  no session at all, with the sign-in page; API calls get a JSON error.
- Return path: a signed-out visit to an account page (for example a device's `/account/devices?code=…` link) goes to
  `/account/signin?next=<that page>`, and both the passkey sign-in and a recovery-code sign-in return there (the
  recovery-code one by way of the Security page). `next` must be a relative `/account/…` page; anything else (another
  host, `//`, dot segments, encoded slashes, the API, sign-in, sign-out or one-time pages) is ignored.
- "Sign out everywhere" deletes all of the account's sessions. Disabling an account deletes them too.

## Rate limits and abuse

| What | Limit |
|---|---|
| sign-in ceremonies (begin + finish) | 20 per 10 min per IP |
| recovery-code attempts | 5 per 15 min per IP and 10 per day per account and IP (an IPv6 address counts as its /64); another address is not held back by them. A recovery code has 80 random bits |
| registrations | 5 per hour per IP; global cap `maxAccounts` |
| invite lookups | 20 per 10 min per IP (invites are 128-bit; this only stops noise) |
| device-flow approvals | 10 per 10 min per account |

Ceremony state (the WebAuthn challenge) lives server-side, keyed by a random id in a short-lived cookie, expires
after 5 minutes and works once.

## What an account can do (`/account`)

- **Overview:** its nodes (online, models, last seen, path indicator `local`/`hub-lan`/`hub-public`), client keys,
  today's usage and limits.
- **Client keys:** create (name, model scopes, `local` flag; `reach` is fixed to `own` while the credits module is off),
  shown once, then only the prefix; revoke. Count capped by the account's limit.
- **Devices:** pair a device with the device flow: the device (app or `kinherd-node`) shows a user code, the person
  enters it at `/account/devices`, compares the device fingerprint and IP, and approves. The node key is created for
  that owner. LAN discovery (mDNS `_aigw._tcp`) only finds the hub; the device then starts the device flow, so
  ownership always comes from a signed-in person entering the code, never from being on the LAN. On a hub with
  accounts the device flow's `verificationUrl` is `<publicBase>/account/devices`, and it never points to the
  operator. When the request comes from another network address than the approver's, the page warns about
  device-code phishing. Node and key names of an account are namespaced `<handle>.<name>`; handles cannot contain
  "." and some names are reserved (admin, home, operator, support, …), so no account can name something inside
  another's namespace. A device of the operator (device flow or operator pairing code) whose name would start with
  an account's handle and a dot gets dashes instead of the dots (`bob.pixel` becomes `bob-pixel`).
  When the request's name is already one of the account's devices (the same device paired again after a reset), the
  page offers **Replace** (preselected only when the old one is not connected and the request comes from the
  approver's own network address; a request from elsewhere gets a warning that replacing hands over the device's name
  and shares, since the requesting device picks its own name): approving then revokes the old device's key in the
  same transaction as the approval, which also frees its slot under the device limit, and the new key gets the old
  name, so its shared models and recipe state (kept by name) carry over. Replace is refused, leaving the request
  waiting, when the old device is already gone or another approved request is about to take its name. Without
  Replace the new device is added as `<name>-2`.
  A phone with a camera can pair the other way round: **Pair with a QR code** (a CSRF-protected POST) makes a
  one-time code owned by the account and shows it once as a QR code plus the typed code and `<publicBase>`, for the
  app's *Scan QR code*. It is valid for 15 minutes, at most 3 can be open per account (the page lists them with
  Cancel, never the code itself; only its hash is stored), and the node that redeems it becomes the account's,
  named `<handle>.<name>`. Creating the code is the account's approval of that node (as approving a device request
  is), so it does not wait for `requireNodeApproval`; the account's device limit is checked when the code is made
  and again when it is redeemed. The QR names `<publicBase>` and carries no `hubCertSha256` (the public address
  has a publicly trusted certificate, also on a hosted cell behind a TLS-terminating proxy). Operator codes keep
  their behaviour: no owner, and pending approval when `requireNodeApproval` is on.
  Rename, disable and remove their own nodes.
- **Security:** passkeys, recovery codes (regenerate), sessions (list, sign out others), the account's audit trail.

Not available to accounts: approving anonymous pending nodes (`/admin` approvals), the registry, releases, trust
updates, hub settings, other owners' anything.

## The operator's role

The operator is not part of normal use: people register, sign in, create keys and approve their own devices
without the admin. The admin key is for **first setup, emergencies, recovery, abuse handling and automation**:
`/admin/accounts` (policy, invites, limits, disable) and `/admin/pair` (oversight: list, revoke, disable; approving
for someone is an explicit admin action). The admin key's requests run only on the operator's own nodes, never on
an account's devices.

## Limits

An account's `ratePerMin` and `dailyQuota` cap **all of its client keys together** (and each key on its own), so
revoking a key and creating another does not reset them. Uses through direct tickets ([DIRECT.md](DIRECT.md)) count
too: the uses a ticket still holds are taken off what the account's other keys may do. `maxKeys` and `maxNodes` cap
active keys and devices (approved device requests not yet redeemed count too, and redemption checks again).

A key made on the account page has no rate or quota of its own (0 in the API): the account's hold for it, always the
present ones. An operator can give a key smaller ones when making it; those stay whatever happens to the account's.
Hubs before version 0.3.8 copied the account's limits into each key made on the page. Such a key follows the account
from the next time the operator saves the account's limits, the same numbers included; the hub knows these keys by
their `key-created` entry in the account events. A key without that entry (made by the operator, imported, or older
than `audit.accountEventsDays`) keeps its numbers, and the person can make a new one.

Two more caps, off (0) by
default: `monthlyBytes`, the request and response bytes the hub relays for the account in a UTC month (429
`quota_exceeded`), and `maxInFlight`, its requests running at once (429 `busy`). Both emit `quota.reached`; details
and timing in [SERVER.md](SERVER.md#per-account-caps). A node key has one live connection at a time: a second one
replaces the first.

## Re-authentication

Adding or removing a passkey and creating new recovery codes need a proof of the person within the last 10 minutes
(the sign-in itself, a recovery-code sign-in, or "Confirm with a passkey"), so a stolen session cookie alone
cannot take the account over.

## Operator controls (`/admin/accounts` and `/v1/admin/accounts`)

Registration policy and account cap, invites (create, list, revoke), accounts (list, limits, disable/enable,
delete), and the account events log. The dashboard page and the JSON API (admin key; reference in
[SERVER.md](SERVER.md#accounts-operator-api)) call the same code, and every admin action writes an account event
with actor `admin` and the operator's IP. For a service that does this for you (invites, limits, usage, events):
[OPERATOR-API.md](OPERATOR-API.md).

In the API an account is named by its owner id (`owner` in the list), as everywhere under `/v1/admin`:

```bash
curl -H "Authorization: Bearer $ADMIN" "$HUB/v1/admin/accounts?limit=50&offset=0"
# → {"accounts":[{"id":1,"owner":2,"handle":"alice","displayName":"Alice","status":"active",
#     "createdAt":"2026-11-20T09:12:00Z","passkeys":2,"lastSeen":"2026-11-21T08:03:11Z","keys":1,"nodes":2,
#     "limits":{"maxKeys":10,"maxNodes":10,"ratePerMin":60,"dailyQuota":10000}}],"total":1,"limit":50,"offset":0}

curl -H "Authorization: Bearer $ADMIN" -X PUT -d '{"registration":"invite","maxAccounts":20}' $HUB/v1/admin/accounts/policy
# → {"registration":"invite","maxAccounts":20,"accounts":1}

curl -H "Authorization: Bearer $ADMIN" -d '{"note":"for Bob","days":3}' $HUB/v1/admin/accounts/invites
# → 201 {"invite":{"id":4,"note":"for Bob",…,"usesLeft":1,"state":"active"},"code":"9f2c…",
#        "link":"https://hub.example.com/account/register?invite=9f2c…"}
curl -H "Authorization: Bearer $ADMIN" $HUB/v1/admin/accounts/invites          # state: active, used, revoked, expired
curl -H "Authorization: Bearer $ADMIN" -X DELETE $HUB/v1/admin/accounts/invites/4

curl -H "Authorization: Bearer $ADMIN" -X PUT \
  -d '{"maxKeys":5,"maxNodes":3,"ratePerMin":30,"dailyQuota":2000}' $HUB/v1/admin/accounts/2/limits
curl -H "Authorization: Bearer $ADMIN" -X POST $HUB/v1/admin/accounts/2/disable   # and …/enable
curl -H "Authorization: Bearer $ADMIN" -X DELETE -d '{"confirm":"alice"}' $HUB/v1/admin/accounts/2
# → {"ok":true,"account":{"id":1,"owner":2,"handle":"alice"},"revokedKeys":3}
```

API invites are single use; the dashboard can also make an invite for up to 100 registrations.

**An invite for one name.** `POST /v1/admin/accounts/invites` also takes `"handle"`: the invite then registers
that handle and no other. The registration form shows it read-only, and the server refuses any other handle (403,
"this invite is for another name") without consuming the invite; the store checks again when it creates the
account. The handle follows the normal rules (3-32 of a-z 0-9 _ -, starting with a letter or digit, lowercased),
must not be a reserved name (400) and must be free when the invite is made (409). Such an invite is single use. The
listing shows the pinned `handle`. Under the `open` policy an invite is not needed and not consumed, so a pinned
invite only binds the handle while the policy is `invite`.

```sh
curl -H "Authorization: Bearer $ADMIN" -d '{"note":"for Bob","handle":"bob"}' $HUB/v1/admin/accounts/invites
# → 201 {"invite":{"id":5,"note":"for Bob",…,"usesLeft":1,"handle":"bob","state":"active"},"code":"…","link":"…"}
```

The `account.created` event ([SERVER.md](SERVER.md#event-types)) carries the id of the invite that admitted the
account (never its code), so an automation that made the invite can match the account to it.

**Disable** signs the account out everywhere, turns its keys off and disconnects its devices at once; **enable**
turns back on exactly the keys that disable turned off.

**Delete** needs the account's handle as confirmation (`{"confirm":"alice"}`, or typed into the dashboard). In one
transaction it revokes all the account's keys (its devices disconnect at once and cannot attach again), removes
pending device requests, node approvals and device probes, its passkeys, recovery codes, sessions, limits, teams,
key limits, budget alerts, groups (with their members and shares), its memberships in other groups, its listings,
the reports it made about uses with their events, and the sign-in itself, and writes an `account-deleted` event.
Kept as history: the revoked keys (so the request audit and usage still name them), the request audit, usage, ledger
and account events, and the owner, so the handle stays reserved and is never given to someone else.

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

The file is `aigw-export-v1`, one JSON object ([JSON Schema](schema/aigw-export-v1.schema.json)):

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

With [credits](CREDITS.md): the prices set for devices, which models they share for credits and the price limits of keys are
not in the file, and an imported key uses only its account's devices. Set them again after the move.

## Usage per account

Every request is counted for the **owner** of the key that made it: requests, errors, the request and response
bytes the hub relayed, route calls and tickets, and the direct uses nodes report (with their bytes when the node
reports them). Rows are kept per day, key, owner and model, so revoking a key or reusing a name never moves usage
between accounts.

- The account sees its own keys' usage on `/account` (last 7 days).
- The operator reads any account's usage with `GET /v1/admin/usage?owner=<owner id>`, and totals per account and
  day with `GET /v1/admin/usage?by=owner` ([SERVER.md](SERVER.md#usage-and-audit)).
- After each UTC day the hub emits one `usage.daily` event per account with that day's totals, and it emits
  `account.created`, `account.disabled`, `account.enabled`, `account.deleted`, `node.paired`, `node.removed` and
  `quota.reached` as they happen: to a signed webhook and to the pull feed `GET /v1/admin/events`
  ([SERVER.md](SERVER.md#events-and-webhooks)). Events carry ids and counts, never the handle, e-mail, IPs or any
  request content.

## Audit

`account_events` (ts, owner, actor `account`/`admin`, event, ip, detail): sign-in, sign-in failure, recovery code used,
passkey added/removed, session revoked, key created/revoked, device approved/denied/removed, invite created, used and
revoked, policy changed, limits changed, account disabled, enabled and deleted, account exported and imported, enrolment
created, passkey enrolled. The request audit (`audit`) records API calls by key.

## Data model

```
users            id, owner_id UNIQUE → owners, handle UNIQUE (lowercase), display_name, webauthn_id (32 random bytes),
                 status active|disabled, created_at, invite_id
passkeys         id, user_id, credential_id UNIQUE, public_key, sign_count, aaguid, transports, backup_eligible,
                 backup_state, name, created_at, last_used_at
recovery_codes   id, user_id, hash (SHA-256), used_at
account_sessions hash PRIMARY KEY, user_id, csrf, created_at, last_seen, expires_at, ip, user_agent
invites          id, hash UNIQUE, note, created_at, expires_at, uses_left, revoked_at, handle ('' = any)
account_limits   owner_id PRIMARY KEY, max_keys, max_nodes, rate_per_min, daily_quota, monthly_bytes, max_in_flight
account_events   id, ts, owner_id, actor, event, ip, detail
account_enrolments id, user_id, hash UNIQUE (SHA-256 of the code), created_at, expires_at, used_at
node_device_keys key_id PRIMARY KEY, alg, pub, fingerprint, seen_at   (the device key each node last proved)
imported_nodes   id, owner_id, name, alg, pub, fingerprint, models, created_at, imported_at  (awaiting pairing)
```

Recovery codes are 16 random base32 characters (80 bits), so a plain SHA-256 is enough; they are compared by hash.
