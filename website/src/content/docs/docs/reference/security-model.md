---
title: "Security model"
description: "Threat model, trust boundaries and the controls in the hub, the nodes and the client library."
---

## Trust boundaries

| Party | Trusted with | Not trusted with |
|---|---|---|
| Hub | keys (as hashes), routing, audit, and the requests that pass through it | keeping them: it stores request metadata, never bodies |
| Node | the jobs it runs | other nodes' jobs; it accepts jobs only from its hub, or with a ticket from its hub |
| Client | its own key's scope | other models, admin endpoints, node endpoints |
| Network between them | nothing | use TLS: the hub's own certificate at home, a public one outside. The hub's port 8080 is plain http, for the same computer, a reverse proxy or a network you trust |

## Hub

- **Keys:** client and node keys `sk-aigw-` + 43 base62 characters (≈ 256 bits). Stored as `HMAC-SHA256(pepper, secret)`;
  compared in constant time. The admin key is never stored.
- **Least privilege:** client keys are scoped to model globs (others answer 404), rate limited and quota'd. A node key
  connects its device, reads what a device needs (packages, recipes, trust and revocation lists, its owner's listings and
  wallet) and reports results. It can pause or price its own device's models, but cannot ask a model or change anything
  else on the hub. Key checks happen before role checks.
- **Client addresses:** `X-Forwarded-For` / `X-Forwarded-Proto` are believed only from `trustedProxies`;
  `CF-Connecting-IP` only when the hop before them is inside Cloudflare's published ranges.
- **Input:** bodies are limited (10 MB default; 64 KB for registrations, 8 KB for the waitlist) and content-sniffed.
  Data-URL images are decoded and checked; remote URLs are never fetched (no SSRF).
- **Audit:** time, key name, IP, method, path (no query), model, node, status, ms, bytes, request id. Never keys or
  bodies. Retention 30 days by default; usage aggregates are kept.
- **Dashboard:** random session (memory only) in a `Secure; HttpOnly; SameSite=Strict; Path=/admin` cookie, CSRF token
  on every form, `Origin`/`Referer` checks, lock-out after 10 failed logins in 15 minutes, strict CSP, `no-store`.
  Put Cloudflare Access in front of `/admin` as a second factor.
- **Image:** distroless/static, uid 65532, no shell; Compose adds `read_only`, `cap_drop: ALL`, `no-new-privileges`.
  Metrics live on a separate listener; keep it unpublished.

## Nodes

- **To the hub they dial out:** TLS with the system trust store and host-name verification, or a `certSha256` pin for a
  self-hosted hub; redirects are not followed. You open nothing on your router.
- **Direct requests:** on the home network a phone or TV also listens on port 9443. It uses TLS, answers only private
  network addresses, and runs a model only for a request with a short-lived ticket signed by its hub.
  `"direct": false` closes the port. The Linux and Mac node opens no network port.
- **Secrets:** a paired phone or TV keeps the node key encrypted under a key in the Android Keystore, a computer in
  `credentials.json`, which only its user can read. It is never logged or shown. Only a key you write into `gateway.conf`
  by hand stays there.
- **Bounded work:** the hub can only run installed models, through the same body limits, queues and timeouts as any
  client. Nodes never forward.
- **Stand-alone phone** (the app as LAN server, without a hub): the server binds to the private address of Wi-Fi or Ethernet only, rejects
  non-private client addresses, and pins self-signed certificates between hub and nodes. mDNS-discovered gateways are
  shown but never trusted automatically.

## Model packages

- The SHA-256 of the model file is checked before it is served; unknown manifest fields are rejected.
- A hub stores and hands out only packages with an Ed25519 signature from a publisher key it trusts.
- A device installs a package from the hub only if it trusts the key too. You choose those keys when you pair the device.
- The Linux node refuses unsigned packages. An Android device accepts an unsigned one only when someone copies it onto the
  device by hand; `"requireSignature": true` stops that as well.
- A [revocation list](/docs/reference/revocation/) can withdraw a package, a recipe or a key.

## Client library (Android)

Same-device IPC is protected by a `signature`-level permission. Before binding, the library verifies the installed
gateway app's signing certificate (pinned, or the same signer as the app), the permission's declaring package and
protection level, and the exact service component, which defeats package-name squatting.

## Reporting

Write to the address on the [security page](/security/). Please include steps to reproduce and no third-party data.
