---
title: "Public endpoints"
description: "Key-less, read-only registry data and the waitlist, for websites."
sidebar:
  order: 4
---

`/public/v1/*` needs no key. CORS is allowed only for the exact origins in `public.origins`
(`AIGW_PUBLIC_ORIGINS`), and each client IP is rate limited.

| Method | Path | Notes |
|---|---|---|
| GET | `/public/v1/registry?model=&device=&status=&backend=` | latest result per model/device/backend: `{"results":[{"model","version","device":{"name","manufacturer","model","soc","os","ramMB","accelerators","notes"},"backend","status","p50ms","p95ms","accuracy","tweaks","notes","source","date"}],"count"}` |
| GET | `/public/v1/registry/devices`, `/public/v1/registry/models` | lists |
| POST | `/public/v1/waitlist` | JSON or form: `{"email","name"?,"company"?,"useCase"?,"consent":true,"website":""}` |

- Registry answers send `Cache-Control: public, max-age=300` and an `ETag` (`If-None-Match` → 304). No submitter
  names, ids, node names or addresses are exposed. Default limit: 60 requests per minute per IP.
- The waitlist always answers `202 {"ok":true,"message":"Thanks, you are on the list."}` for new and duplicate
  sign-ups (no enumeration; the email is never echoed). `email` must be valid, `consent` true, `name`/`company`
  ≤ 100 and `useCase` ≤ 1000 characters. `website` is a honeypot: leave it empty and hide it. Default limit: 5 per hour
  per IP.
- An operator can close the waitlist (`public.waitlistEnabled: false`, `AIGW_WAITLIST_ENABLED=false`): every post
  then answers `410 {"error":{"code":"gone","message":"the waitlist is closed"}}` and nothing is stored; entries
  already stored stay.

```js
const r = await fetch('https://<hub-host>/public/v1/registry');
const { results } = await r.json();
```
