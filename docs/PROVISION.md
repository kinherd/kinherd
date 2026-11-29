# Provision requests: asking your group to run a model

A **provision request** lets the owner of a [trusted group](GROUPS.md) ask the group's members to run one exact
signed recipe on their devices. The request names a recipe that already exists on the hub (what to install and how:
packages, adapter, gates, device match) and adds a small demand wrapper: how much capacity, which privacy class,
until when. Members whose devices match see it, and opt their own devices in with their own limits.

This page describes phase 1: requests inside one trusted group, free, public content only.

`groups.provision` / `AIGW_GROUPS_PROVISION` (default **false**; needs `groups.enabled` and `accounts.enabled`)
turns the feature on. While it is off, every endpoint below answers 404.

## Rules (phase 1)

- **Requester:** the group's owner only. Members get 403, everyone outside the group 404.
- **Recipe:** must be stored on this hub at the given id and version, validate, be signed by a publisher key the
  hub trusts and not be revoked. The request stores the recipe's digest (`recipeSha256`: SHA-256 of the recipe's
  canonical JSON, RFC 8785, signature included), so it pins one exact document. A changed recipe needs a new
  request; a published request cannot be edited (close it and create a new one).
- **Revocation:** a request whose recipe version, recipe signer or one of the packages it names is revoked is
  **closed** with `closedReason` `revoked` and its opt-ins are withdrawn. The hub checks when a revocation list or a
  trust change is applied, at start-up, and again on details, the list and every opt-in (409 then). A recipe that
  names a revoked package cannot be requested (400).
- **Privacy class:** `public-content` ("requests contain public information only, no personal data"). `personal`
  needs sealed requests and is refused (400) in phase 1, as is any other value. The class is the requester's
  declaration; the hub does not inspect payloads.
- **Credits:** group traffic is free. `creditsOffered` is stored and must be 0 (400 otherwise).
- **Validity:** `validUntil` is required and at most 30 days ahead. A request past its validity is **expired**:
  it reads as expired at once, counts as closed for every rule, and its opt-ins are withdrawn (account event
  `provision-closed` with the reason `expired` for the requester).
- **Limits:** at most 3 open requests per group and 1 open request per recipe id in a group.
- **Opt-in:** by the group's owner or an active member, for an approved device (node key) of their own; it starts
  as `offered`. One opt-in per device and request; a withdrawn device may opt in again.
- **Withdraw:** immediate (`withdrawn`, with `withdrawnAt`). Closing a request, its expiry or revocation, the member
  leaving or being removed from the group, and revoking the device's key or rejecting its approval withdraw the
  opt-ins too, in the same transaction, and tell each device's owner (events below). Deleting an account deletes
  its opt-ins and requests.
- **Visibility:** every member sees the open requests and the opt-in counts by state. Device and owner names are
  shown only to the requester (all opt-ins) and to each device's owner (their own opt-ins).

## Owner limits

Each opt-in carries limits as JSON (unknown fields are refused):

| field | type | default | meaning |
|---|---|---|---|
| `wifiOnly` | bool | false | serve only on Wi-Fi (tightens the device's own protections) |
| `chargingOnly` | bool | false | serve only while charging |
| `hours` | `{"from":"HH:MM","to":"HH:MM"}` | none (any time) | local-time window; `from` after `to` spans midnight; they must differ |
| `maxPerHour` | int 1..600 | 60 | requests per hour from this opt-in (0 or absent = 60) |

## Data model

```
provision_requests  id, group_id, requester_id, recipe_id, recipe_version, recipe_sha256, models (id@version, …),
                    capacity_nodes, capacity_min_tps, privacy_class, credits_offered (0), note, valid_until,
                    status open|closed|expired, created_at, closed_at, closed_reason closed|expired|revoked
provision_optins    request_id, owner_id, node_key_id, limits (JSON), status
                    offered|applying|gating|serving|paused|failed|withdrawn, gate_result, opted_in_at, updated_at,
                    withdrawn_at                                       (one row per request and node key)
```

Deleting a group deletes its requests and their opt-ins.

## API

The same JSON API is served twice:

- on `/v1/…` with a **client key of an account** (`Authorization: Bearer …`; node keys and the operator's keys get
  403);
- on `/account/api/…` with the signed-in account's session: every POST, PATCH and DELETE needs the session's
  `X-CSRF-Token` and an `Origin` naming the hub. Changes there are limited to 60 per hour per account.

| method | path | who | body → answer |
|---|---|---|---|
| POST | `/v1/groups/{g}/provision-requests` | the group's owner | `{recipeId, recipeVersion, capacity: {nodes, minTps}, privacyClass, creditsOffered, validUntil, note}` → 201 `{id, recipeSha256, request}` |
| GET | `/v1/groups/{g}/provision-requests` | the owner and members | → `{requests: [{request, optins, mine, matches, devices?}]}` (open requests, newest first) |
| GET | `/v1/provision-requests/{id}` | the owner and members | → `{request, optins, mine, matches, devices?}` |
| POST | `/v1/provision-requests/{id}/optins` | the owner and members | `{nodeKeyId, limits}` → 201 `{optin}` (status `offered`) |
| PATCH | `/v1/provision-requests/{id}/optins/{nodeKeyId}` | the device's owner | `{limits}` → `{optin}` |
| DELETE | `/v1/provision-requests/{id}/optins/{nodeKeyId}` | the device's owner | → `{optin}` (status `withdrawn`) |
| POST | `/v1/provision-requests/{id}/close` | the requester or the group's owner | → `{request}` (status `closed`) |

In the answers, `optins` counts opt-ins by state (every state, 0 when none); `mine` is the viewer's own opt-ins;
`matches` lists the viewer's connected devices the recipe matches (`nodeKeyId`, `node`); `devices` (every opt-in
with its owner and device) is present for the requester only. `capacity.nodes` is 1..50 (default 1), `minTps`
0..10000, `note` at most 280 characters.

Errors: 400 invalid input or a rule above, 403 not allowed (a member creating, someone else's device, not the
requester closing), 404 unknown or not visible (also everything while the feature is off), 409 a limit (open
requests, already opted in, the request is closed or expired).

## Events

Every change is an account event (`provision-requested`, `provision-closed`, `provision-optin`,
`provision-withdrawn`) and an event in the outbox (`provision.requested`, `provision.closed`, `provision.optin`,
`provision.withdrawn`; [SERVER.md](SERVER.md#events-and-webhooks)) with ids only: `request`, `group`, `node` (the
opted-in node's key id) and `reason`:

| event | reasons |
|---|---|
| `provision.closed` (to the requester or the closer) | `closed`, `expired`, `revoked` |
| `provision.withdrawn` (to the device's owner) | `withdrawn` (by the owner), `closed`, `expired`, `revoked`, `left-group`, `device-removed` |

Withdrawals the hub makes itself are recorded with the actor `system`.
