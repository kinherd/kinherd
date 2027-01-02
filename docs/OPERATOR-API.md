# Operator API v1

For whoever builds a service that manages accounts on a hub: a sign-up page, a hosting service with one or many hubs, a
billing job. This page says what such a service may rely on. With it, [SERVER.md](SERVER.md) and the hub's image you can
run your own hosting service; nothing else is needed, and no service has a private way into the hub.

The contract itself is a file for programs: [schema/operator-api-v1.json](schema/operator-api-v1.json), an OpenAPI 3.1
document with every path, method, field, scope, event and setting name. Most languages have a generator that makes a client
from it. The project's tests compare it with a running hub: what the hub sends and the file does not name fails them, and
so does the other direction.

- [The promise](#the-promise)
- [A hub for other people's accounts](#a-hub-for-other-peoples-accounts)
- [Keys and scopes](#keys-and-scopes)
- [From an invite to an account](#from-an-invite-to-an-account)
- [Looking after accounts](#looking-after-accounts)
- [Events](#events)
- [Usage and billing](#usage-and-billing)
- [Credits](#credits)
- [Moving an account](#moving-an-account)
- [Errors, repeats and pages](#errors-repeats-and-pages)
- [Not part of v1](#not-part-of-v1)

## The promise

Within v1:

- **Fields may be added** to answers and events, and so may paths, event types, scopes, optional parameters and values of
  `code`. Ignore what you do not know.
- **Nothing is removed or renamed**, and nothing changes its meaning: no path, method, field, scope, event type or setting
  in the file. That needs a v2, and then the file has a new name.
- **A setting that is removed is still accepted for one release.** The hub ignores it and writes a warning to its log. An
  unknown key in the configuration file is refused at every other time, so a slip of the pen does not pass unseen.
- **Ids are for good.** An invite is never deleted, and its id never belongs to another one. The same goes for event ids,
  owner ids and the ids of ledger entries. (A hub restored from a backup counts on from the backup.)
- Texts for people (`message`, `note`, `notes`, the pages) may change at any time. Programs look at `code` and the status.

Send only what the file names. An unknown field in a body is refused with 400. An unknown query parameter is ignored
everywhere, so check its spelling.

## A hub for other people's accounts

One hub is one container with one volume: the image listens on port 8080 and keeps everything in `/data`. Run one
replica per volume. `GET /healthz` answers 200 and the hub's `version` while the process runs, `GET /readyz` answers 200
while it can also read its database. Inside the container `/server -healthcheck` asks the first. See
[SERVER.md](SERVER.md#deploy-with-docker).

A configuration to start from:

```yaml
hosted: true                            # sealed requests only, short retention: SERVER.md, "Hosted mode"
publicBase: https://hub.example.com     # invite and enrolment links begin with it
brandName: Example                      # on the account pages
trustedProxies: [10.0.0.2]              # your reverse proxy, as the hub sees it
admin:
  allowFrom: [10.0.0.0/8]               # the admin key and operator keys work only from here
accounts:
  registration: invite
  rpID: example.com                     # passkeys belong to this domain: set it before anybody registers
  signupURL: https://example.com/start
  footerLinks:
    - {label: Terms, url: https://example.com/terms}
  defaults: {maxKeys: 10, maxNodes: 10, ratePerMin: 60, dailyQuota: 10000}
trust:
  publisherKeys: [<your public key>]    # who may sign the recipes, packages and releases you offer
operatorKeys:
  - {name: signup, keyFile: /run/secrets/signup, scopes: [accounts:read, accounts:invites]}
  - {name: billing, keyFile: /run/secrets/billing, scopes: [events:read, usage:read, accounts:limits, accounts:disable, accounts:enable]}
events:
  webhook: {url: https://example.com/hub-events, secretFile: /run/secrets/webhook}
```

The admin key and the pepper come from `AIGW_ADMIN_KEY_FILE` and `AIGW_KEY_PEPPER_FILE`. Keep the pepper with your backups:
without it no key on the hub works again, and a hub that has keys does not start. The settings have variables too
(`x-settings` in the file), and a variable wins. Only the limits of new accounts, `accounts.defaults`, have none:
they need the configuration file.

## Keys and scopes

Every request to `/v1/admin` carries `Authorization: Bearer <key>`. The **admin key** may do everything. An **operator
key** may make only the requests its scopes name and gets 403 for the rest, so give each part of your service its own:

| Scope | May |
|---|---|
| `accounts:read` | list the accounts |
| `accounts:invites` | make, list and revoke invites |
| `accounts:limits` | set an account's limits |
| `accounts:disable`, `accounts:enable` | turn an account off, and on again |
| `events:read` | read the event feed |
| `usage:read` | read usage |
| `credits:read`, `credits:prices`, `credits:write`, `credits:canary` | read the ledger and the reports of people, push prices, book, report probes |

The registration policy, exports, imports, enrolment links, deletes, owners and keys need the admin key. Neither kind has a
rate limit; keep to a few requests at a time.

## From an invite to an account

```bash
curl -H "Authorization: Bearer $KEY" -d '{"note":"order 1042","days":7,"handle":"alice"}' "$HUB/v1/admin/accounts/invites"
# → 201 {"invite":{"id":5,"note":"order 1042",…,"usesLeft":1,"handle":"alice","state":"active"},
#        "code":"9f2c…","link":"https://hub.example.com/account/register?invite=9f2c…", …}
```

1. Make an invite and keep its `id` with your order. Send the person the `link`. It is shown once.
2. They open it, choose a handle (unless you gave one) and register a passkey. You never see a password; there is none.
3. The event `account.created` comes with the account's `owner` and `data.invite`, the id from step 1. Now you know whose
   account it is. From here on the account is `{id}` = `owner` in every path.

With `handle` the invite registers that name and no other. Ask for another name when the answer is 409, which means taken
(also by an account that was deleted), or 400, which means reserved (`admin`, `hub`, `support` and the like) or badly formed.
A name has 3 to 32 of `a-z 0-9 _ -` and starts with a letter or digit.

People sign in at `/account/signin`, and make their keys and pair their devices there; a service needs to do neither.

Making an invite is not safe to repeat blindly: after a lost answer, list the invites and look for your `note` first.

## Looking after accounts

```bash
curl -H "Authorization: Bearer $KEY" "$HUB/v1/admin/accounts?limit=100&offset=0"
curl -H "Authorization: Bearer $KEY" -X PUT -d '{"maxKeys":10,"maxNodes":5,"ratePerMin":120,"dailyQuota":20000}' "$HUB/v1/admin/accounts/2/limits"
curl -H "Authorization: Bearer $KEY" -X POST "$HUB/v1/admin/accounts/2/disable"
```

- **Limits** replace the old ones at once. `monthlyBytes` and `maxInFlight` keep their value when you leave them out. 0 in
  `maxKeys` or `maxNodes` allows none: no new key, no new device. In the other four 0 is no cap.
- **Keys follow the account**: a new `ratePerMin` or `dailyQuota` holds at once for every key that has none of its own, as
  all keys made on the account page ([what happens to keys of older hubs](ACCOUNTS.md#limits)). With a `ratePerMin` of 0
  each key has the hub's `defaultRatePerMinute` (120).
- **Disable** signs the account out everywhere, turns its keys off and disconnects its devices. **Enable** turns back on
  what disable turned off. Repeating either is harmless and sends its event again. Somebody whose account is disabled can
  still download their data.
- **Delete** asks for the handle as `confirm` and cannot be undone.
- A **service of your own** (a probe, a demo) needs no sign-in: make an owner with `POST /v1/admin/owners` and its keys with
  `POST /v1/admin/owners/{id}/keys`.

## Events

Everything that happens to an account is an event with an id, a type, a time, an owner and a few numbers. There are two
ways to get the same events; use the feed when in doubt, and both when you want to be quick and complete.

**The feed.** Ask with the cursor of the last answer, and again at once while `more` is true:

```bash
curl -H "Authorization: Bearer $KEY" "$HUB/v1/admin/events?after=$CURSOR&limit=1000"
# → {"events":[{"seq":17,"event":{"id":"evt_…","type":"account.created","timestamp":"…","owner":2,
#      "data":{"account":1,"invite":5}},"delivery":{…}}],"next":"17","more":false}
```

Save `next` together with what you did with the events. The feed goes back `events.retentionDays` days (30). After you
restore a hub from a backup, its feed goes on from the backup's last event, and a cursor you saved may lie ahead of it: you
would get nothing. Start again from `0` then, and skip the event ids you have.

**The webhook.** The hub posts each event to `events.webhook.url`, signed as in
[Standard Webhooks](https://www.standardwebhooks.com/), and tries again for about 12 hours. Deliveries can come twice and
out of order.

Receivers must check `Webhook-Signature` over the raw body, refuse a `Webhook-Timestamp` more than 5 minutes off, and skip a
`Webhook-Id` they have seen. Code for it is in [SERVER.md](SERVER.md#webhook); a test vector is in the file
(`x-webhook-vector`).

Types: `account.created`, `account.disabled`, `account.enabled`, `account.deleted`, `node.paired`, `node.removed`,
`quota.reached`, `usage.daily`, four of `provision.*` and ten of `credits.*`. The file has the fields of each. Events
never carry names, addresses, secrets or content.

## Usage and billing

`usage.daily` comes once per owner and UTC day, 15 minutes after the day ends, for every owner that made a request. The same
numbers, and those of today, are at:

```bash
curl -H "Authorization: Bearer $KEY" "$HUB/v1/admin/usage?by=owner&days=31"
```

`requests` is the sum of requests through the hub, `routes` and `direct`. `bytesIn` and `bytesOut` went through the hub;
`directBytesIn` and `directBytesOut` are what devices report and the hub did not see. Owner 1 is you: the requests of your
admin and operator keys count there, so leave it out of every bill.

An answer has at most 10,000 rows with `by=owner` and 5,000 without. With `"truncated": true` it has that many, and rows may
be missing: ask for fewer `days` or for one `owner`, and do not bill from it.

When somebody does not pay, lower the limits or disable the account. `quota.reached` tells you when a limit was hit, once
per limit and day (month for bytes, hour for requests at once).

## Credits

Optional, and off unless `market.enabled` and `market.priceTable` are on: accounts use each other's devices and pay with
credits. [CREDITS.md](CREDITS.md) explains them. What a service does:

- **Prices:** push one table with `PUT /v1/admin/credits/prices`. It holds the suggested prices: they apply to every device
  whose owner set none, and they are the most a key pays unless its limit or its program allows more. Every content needs
  a `version` of its own; the same table again answers `"duplicate": true`, other content under an old version 409. Prices
  lie between `market.minPrice` and `market.maxPrice`, or the answer is 400. It works before credits are turned on.
- **Bookings:** grants, adjustments, reversals and freezes. Each takes a `ref` of yours, and the same `ref` again changes
  nothing: repeat after a lost answer. A new account gets the table's `welcomeGrant` under the ref `welcome:<owner>`.
- **A copy of the ledger:** read `/entries` with `after`; the ids only rise. `/balances` must match your sums. `ledger` in
  the status is `ok`, or says what does not add up.
- **Reports:** both people of a use can report it, with a reason from a fixed list and no text. Each report is the event
  `credits.reported` and a row of `/reports`, which takes `after`. The hub does nothing else with it: look at it, then
  reverse, freeze or leave it. Rows have owner ids and entry ids, no names and no addresses. A report and its event
  are deleted 90 days after the use, and with the account that made it.

Amounts have up to six decimals. Read them as decimals, not as floating point.

## Moving an account

From one of your hubs to another, with the admin key of each:

```bash
curl -H "Authorization: Bearer $OLD_ADMIN" "$OLD/v1/admin/accounts/2/export" > alice.json
curl -H "Authorization: Bearer $NEW_ADMIN" --data-binary @alice.json "$NEW/v1/admin/import?keepLimits=1"
# → 201 {"account":{…,"owner":7},"keys":[{"id":9,"name":"alice.app","secret":"sk-aigw-…"}],
#        "enrolment":{"link":"https://new.example.com/account/enrol?code=…",…},"nodesAwaitingPairing":2, …}
```

The person opens the enrolment link (valid for a day, once) and registers a passkey; `POST …/enrolment` makes a new link.
Their keys have new secrets, shown in this answer only, and their devices pair again. Leave `keepLimits` out for a file that
somebody else gives you. Disable the old account when the new one works.

## Errors, repeats and pages

Every refusal is JSON: `{"error":{"code":"not_found","message":"no such account"}}`.

| Status | Means |
|---|---|
| 400 | the request is wrong; do not repeat it |
| 401 | no key, a wrong one, or a right one from outside `admin.allowFrom` |
| 402 | not enough credits for the adjustment |
| 403 | the key's scopes do not allow it, or the feature is off (`market_disabled`) |
| 404 | no such account, invite, entry or path |
| 409 | taken: a handle, a name, a `ref` or a version |
| 413 | the body is too large |
| 5xx, or no answer | try again later, with growing pauses |

Safe to repeat: every `GET`, `PUT` and `DELETE`, disable and enable, and every booking with a `ref`. A repeated `DELETE`
answers 404.

Lists of accounts have `limit` and `offset`. Events, ledger entries and balances have `after`: pass the last answer's `next`.

## Not part of v1

- The signed recipes, packages and releases you offer: [RECIPES.md](RECIPES.md) and [UPDATES.md](UPDATES.md), with the
  `kinherd` command. Its formats have versions of their own.
- What accounts themselves call: [INTEGRATION.md](INTEGRATION.md).
- The dashboard at `/admin`, `/metrics`, the log, and every `/v1/admin` path that the file does not name. They may change
  with any release.
- `hub.db`. Do not read or write it; take copies of it for backups only ([SERVER.md](SERVER.md#backup-and-restore)).
