---
title: "Admin API"
description: "Manage keys, devices, accounts, packages and recipes, and read usage and the audit log."
sidebar:
  order: 3
---

All `/v1/admin/*` endpoints need the admin key (`AIGW_ADMIN_KEY`). The dashboard at `/admin` does the
everyday part of it.

| Method | Path | Notes |
|---|---|---|
| GET | `/v1/admin/keys` | active keys (`?all=1` includes revoked) |
| POST | `/v1/admin/keys` | `{"name","kind":"client"\|"node","scopes":[…],"ratePerMinute","dailyQuota"}` → 201 with the secret, shown once |
| DELETE | `/v1/admin/keys/{id}` | revoke (also `POST …/{id}/revoke`); a node key's sessions close at once (4401) |
| PATCH | `/v1/admin/keys/{id}` | change a key's `owner` or `routing` |
| GET | `/v1/admin/usage` | per day, key and model (`?days=7`), or per account (`&by=owner`); `"truncated": true` when rows may be missing |
| GET | `/v1/admin/audit` | paged audit entries, filter by key or model |
| GET | `/v1/admin/events` | account, key and device events, to poll |
| GET, POST | `/v1/admin/approvals`, `/v1/admin/device-auth` | devices that wait for approval; `POST …/{id}/approve` lets one in |
| GET, POST, DELETE | `/v1/admin/pairings` | pairing codes |
| GET, POST, PUT | `/v1/admin/accounts` | accounts, invites, limits, disable, export |
| POST | `/v1/admin/import` | an account's export file from another hub ([Move between hubs](/docs/getting-started/move-between-hubs/)); `?keepLimits=1` keeps its limits |
| GET, POST, DELETE | `/v1/admin/packages`, `/v1/admin/recipes` | signed model packages and recipes |
| GET, POST, DELETE | `/v1/admin/releases` | signed releases that the hub hands out to nodes |

Do you build a service that manages accounts on a hub, such as a sign-up page or billing? The
[operator API](https://github.com/kinherd/kinherd/blob/main/docs/OPERATOR-API.md) says what stays the same between versions. It
comes with an OpenAPI file and has keys that may do only a part of this.

All of it, with fields and answers: [the API part of the server documentation](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#api).

```sh
curl -H "Authorization: Bearer $ADMIN" \
  -d '{"name":"homeassistant","scopes":["clip-*"],"ratePerMinute":30,"dailyQuota":5000}' https://<hub-host>/v1/admin/keys
```

| Field | Meaning |
|---|---|
| `name` | `[A-Za-z0-9._-]{1,64}`, unique among active keys; shown in audit and usage; a node key's name is the node's name |
| `kind` | `client` or `node` |
| `scopes` | model globs (`*`, `clip-*`, `openai/*`); `nodes:read` also shows full node details |
| `ratePerMinute` | sliding one-minute window; 0 = the account's own limit for a key of an account, else the default (120) |
| `dailyQuota` | requests per UTC day; 0 = no limit of the key's own (an account's limit still counts) |
