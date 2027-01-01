---
title: "The hub"
description: "The one address clients know: authentication, quotas, audit and routing in front of your nodes."
sidebar:
  order: 1
---

One device or server per home or office is the **hub**. Clients and apps only ever know the hub; the hub knows the
nodes. The hub:

- **Authenticates** every request with a client key (`sk-aigw-…`). Keys carry model-glob scopes
  (`*`, `clip-*`), a per-minute rate limit and a daily quota. Out-of-scope models answer 404 as if they did not exist.
- **Audits** every request: time, key name, IP, method, path (no query), model, node, status, latency, bytes in/out,
  request id. Never keys or bodies.
- **Routes** each job to a node (see [Routing](/docs/concepts/routing/)).
- **Speaks three APIs:** the [native API](/docs/api/native/) (raw image bytes in), the
  [OpenAI-compatible API](/docs/api/openai/) under `/openai/v1` and the
  [Anthropic-compatible API](/docs/api/anthropic/) under `/anthropic`.
- **Keeps the registry** of benchmark results reported by nodes.

The server edition runs no models itself. The phone can also act as a LAN-only hub with its own models (the original
mode, with pinned self-signed certificates), but the recommended setup is a server hub with phones and TVs as nodes.

## Key kinds

| Kind | Can |
|---|---|
| admin (`AIGW_ADMIN_KEY`, not stored) | `/v1/admin/*` and the dashboard, no rate limit |
| `client` | the three APIs, within its scopes |
| `node` | connect its device, read what a device needs (packages, recipes, trust and revocation lists, its owner's listings and wallet) and report results; it cannot ask a model ([every path](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#keys)) |

Only `HMAC-SHA256(pepper, secret)` is stored, so a copied database cannot be used to test guessed keys.
