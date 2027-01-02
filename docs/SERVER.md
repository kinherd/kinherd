# Server hub (Go): deployment and reference

`server/` is the **server edition of the hub**: one static Go binary (pure-Go SQLite, no CGO) that runs on a server
in Docker. It serves the same native API as a stand-alone phone
([app/README.md](../app/README.md)), an OpenAI-compatible API, and an admin dashboard.
It routes every inference to **model nodes** (a phone, a TV, a Pi) that connect to it outbound over WebSocket
([NODE_PROTOCOL.md](NODE_PROTOCOL.md)). The hub itself runs no models.

```
 clients (laptop, chat app, OpenAI SDKs, website)                nodes (phone, TV, Pi, …)
        │ https://hub.example.com                                 │ wss://hub.example.com/v1/nodes/connect
        ▼                                                         │ or wss://<hub LAN address>:8443 (LAN-first)
 optional CDN / TLS terminating reverse proxy                     │
        │ X-Forwarded-For                                         │
        ▼                                                         │
 hub container :8080 ◀────────────────────────────────────────────┘
        ├─ /v1/*, /openai/v1/*, /anthropic/v1/*, /admin, /public/v1/*
        ├─ SQLite on a volume (/data)
        └─ :9102 /metrics (METRICS_ADDR, never published)
```

## Contents

- [Run locally](#run-locally)
- [Deploy with Docker](#deploy-with-docker)
- [Behind Cloudflare (optional)](#behind-cloudflare-optional)
- [Reverse proxy](#reverse-proxy)
- [Connecting nodes](#connecting-nodes)
- [Keys](#keys) ([operator keys](#operator-keys))
- [Local only and the path indicator](#local-only-and-the-path-indicator)
- [API](#api)
- [Budgets, teams and alerts](#budgets-teams-and-alerts)
- [Events and webhooks](#events-and-webhooks)
- [Hosted mode](#hosted-mode)
- [Configuration reference](#configuration-reference)
- [Security notes](#security-notes)
- [Operations](#operations)
- [Backup and restore](#backup-and-restore)

## Run locally

```sh
cd server
go test ./...                 # unit + integration tests (fake nodes, WebSocket, dashboard)
scripts/e2e.sh                # builds, starts hub + fakenode, curls /v1/models, /run, /openai/v1/embeddings
```

With Docker Compose:

```sh
cd server
cp .env.example .env          # AIGW_ADMIN_KEY=$(openssl rand -hex 32), AIGW_KEY_PEPPER=$(openssl rand -hex 32)
docker compose up -d --build
ADMIN=$(grep ^AIGW_ADMIN_KEY .env | cut -d= -f2)
curl -s localhost:8080/healthz
# a node key and a client key (the secret is shown once)
curl -s -H "Authorization: Bearer $ADMIN" -d '{"name":"tv","kind":"node"}' localhost:8080/v1/admin/keys
curl -s -H "Authorization: Bearer $ADMIN" -d '{"name":"mac","scopes":["*"]}' localhost:8080/v1/admin/keys
go run ./cmd/fakenode -hub ws://localhost:8080 -token <node secret> &
KEY=<client secret>
curl -s -H "Authorization: Bearer $KEY" localhost:8080/v1/models
curl -s -H "Authorization: Bearer $KEY" --data-binary @photo.jpg localhost:8080/v1/models/stub-embed/run
curl -s -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d "{\"model\":\"stub-embed\",\"input\":\"data:image/jpeg;base64,$(base64 < photo.jpg | tr -d '\n')\"}" \
  localhost:8080/openai/v1/embeddings
```

The dashboard is at <http://localhost:8080/admin> (sign in with the admin key), in Safari too: the session cookie goes
without `Secure` when the hub is opened over plain http on `localhost` or a loopback address and the request carries
no proxy header, and with it in every other case. With an `https://` `PUBLIC_BASE` it always has `Secure`, so Safari
then cannot sign in on `http://localhost`. A browser that still holds an older sign-in cookie for `https://localhost`
(Safari) cannot sign in over http until that cookie is deleted. For another plain-http host set
`AIGW_COOKIE_SECURE=false`, and only there. A reverse proxy on the hub's own machine must send `X-Forwarded-For` (or
another `X-Forwarded-*` header, `Via` or `Forwarded`), as the setups in this document do; set `PUBLIC_BASE` to its
`https://` address too.

Without Docker: `go run ./cmd/server` (defaults: `:8080`, `./data`), or `go build -o server ./cmd/server`.

## Deploy with Docker

Generic deploy examples are in [`deploy/`](../deploy/README.md): a Docker Compose file (one container, a volume,
configuration from `.env`, health check) and a hardened systemd unit for running the binary without Docker.

The image is about 17 MB. Build it from `server/Dockerfile` (`docker build -t kinherd-hub server`) or use
`server/docker-compose.yml`.

**Upgrade note (server/docker-compose.yml):** the API and dashboard now listen on `127.0.0.1:8080` only, and
every line of `.env` reaches the hub. To keep the old all-interfaces behaviour, set `AIGW_LISTEN=:8080` in `.env`
(trusted LAN only). You need it for LAN clients and SDKs on `http://<hub>:8080`, the dashboard from another
machine on the LAN, and installing or pairing a node with `--hub http://<hub LAN address>:8080`. Nodes that are
already connected keep working over the LAN listener on 8443. Lines in `.env` that used to be ignored now apply
(for example `AIGW_ADMIN_ALLOW_FROM`, `AIGW_LISTEN`, `AIGW_DATA_DIR`): check yours.

For Docker Swarm or another orchestrator, these settings matter:

| Setting | Value | Why |
|---|---|---|
| Image | distroless/static, non-root (65532), `/server` | no shell in the image |
| Replicas | 1, updates `stop-first`, rollback on failure | SQLite has a single writer |
| Port | container `:8080`, published in **host mode** under Swarm | host mode keeps real source IPs (ingress mode SNATs them, which would make every client look like the swarm ingress) |
| LAN listener | `8443`, also in host mode, plus `AIGW_HOST_ADDRS` (the host's addresses) | LAN-first node links ([Connecting nodes](#connecting-nodes)) |
| Metrics | `METRICS_ADDR=:9102`, never published | scrape it over an internal network only |
| Volume | one volume → `/data` | `hub.db` (keys, audit, usage, registry, waitlist, recipes, pairings) and `packages/` |
| Health | `["CMD","/server","-healthcheck"]` | the binary probes its own `/healthz`, which answers while the process runs and does not look at the database (`/readyz` does) |
| Limits | 1 CPU, 256 MB is plenty | |

### Secrets

**Swarm secrets (preferred).** Create them once on the manager:

```sh
openssl rand -hex 32 | docker secret create ai_gateway_admin_key -
openssl rand -hex 32 | docker secret create ai_gateway_key_pepper -
# optional, for chat passthrough (add it to the stack's secrets and set OPENAI_API_KEY_FILE):
printf %s "$OPENAI_API_KEY" | docker secret create ai_gateway_openai_key -
```

Mount them under `/run/secrets/` and point `AIGW_ADMIN_KEY_FILE` / `AIGW_KEY_PEPPER_FILE` at them. Every
secret option also accepts `<VAR>_FILE`, including provider keys (`apiKeyEnv: OPENAI_API_KEY` reads
`$OPENAI_API_KEY` or the file in `$OPENAI_API_KEY_FILE`). Keep a copy of the admin key in a password manager,
since a swarm secret cannot be read back. **Never rotate the pepper casually**: every virtual key's hash depends on
it, so a new pepper invalidates all keys.

**Env file (alternative).** Put the values in an env file (mode 600, not in git) and load it with `env_file:`
instead of the `*_FILE` variables and `secrets:` entries.

### Updates and rollback

Tag each image with its commit (`-ldflags` set the version; `/healthz` reports `{"commit":"<sha>",…}`), take a backup
before an update ([Backup and restore](#backup-and-restore)), deploy, and poll `/healthz` until it shows the new
commit. With Swarm, `update_config` `monitor: 60s`, `max_failure_ratio: 0` and `failure_action: rollback` roll a
task back on its own when it exits or turns unhealthy. If the schema changed between two builds, restore the matching
backup before going back to the older one. In a version before 0.3.8 a key with `ratePerMinute: 0` is held to the hub's
`defaultRatePerMinute` (120) too, also where its account may ask for more.

`AIGW_TRUSTED_PROXIES` must be the address your reverse proxy connects **from**. Check with the request log
(`"path":"/healthz"` lines): public requests show the client's address, not the proxy's, once it is right.

## Behind Cloudflare (optional)

1. **DNS:** an `A` (and `AAAA`) record for the hub host, **proxied**.
2. **SSL/TLS:** use *Full (strict)* with a Cloudflare Origin Certificate (or any valid certificate) on your reverse
   proxy, so the Cloudflare → origin hop is encrypted too. The browser sees https either way, so the session cookie
   stays `Secure`.
3. **Network → WebSockets: on** (needed for `/v1/nodes/connect`). Cloudflare closes idle WebSockets after about
   100 s; the hub pings every 20 s, so sessions stay up.
4. **Limits:** Cloudflare waits at most **100 s** for the origin's first byte (the hub's defaults: inference
   `requestSec` 60 s, `writeSec` 95 s) and accepts request bodies up to **100 MB** on Free/Pro (the hub's own limit,
   `maxBodyMB`, is 10 MB).
5. **Cloudflare Access (recommended) for the dashboard:** Zero Trust → Access → Applications → *Self-hosted*,
   domain `hub.example.com`, path `/admin`, policy "emails: you". The admin-key login still applies behind it.
   Do **not** put Access in front of `/v1`, `/openai`, `/anthropic`, `/public` or `/v1/nodes/connect`; those use
   bearer keys.
6. **WAF rate-limiting rules** (Security → WAF → Rate limiting rules), per IP:

   | Rule | Expression | Rate | Action |
   |---|---|---|---|
   | Waitlist | `http.host eq "hub.example.com" and http.request.uri.path eq "/public/v1/waitlist"` | 5 / 10 min | Block 1 h |
   | Dashboard login | `http.host eq "hub.example.com" and http.request.uri.path eq "/admin/login" and http.request.method eq "POST"` | 5 / min | Managed challenge |
   | API | `http.host eq "hub.example.com" and (starts_with(http.request.uri.path, "/v1/") or starts_with(http.request.uri.path, "/openai/"))` | 600 / min | Block 10 min |
   | Public registry | `http.host eq "hub.example.com" and (starts_with(http.request.uri.path, "/public/v1/registry") or starts_with(http.request.uri.path, "/public/registry") or http.request.uri.path eq "/public/market")` | 120 / min | Block 10 min |

   A custom WAF rule can also block `/metrics` outright (`http.request.uri.path eq "/metrics"`). The public port
   does not serve unauthenticated metrics anyway.
7. **Waitlist:** it is on by default and stores the e-mail addresses people send to `/public/v1/waitlist`. If you do not
   use it, `AIGW_WAITLIST_ENABLED=false` closes it.
8. **Caching:** `/public/v1/registry*` sends `Cache-Control: public, max-age=300` and an `ETag`; a Cache Rule
   "eligible for cache" on that path lets Cloudflare serve it. Everything else is dynamic (the pages of `/admin` are
   `no-store`; their static files carry a version in the address, [Dashboard](#dashboard-admin)).

## Reverse proxy

Any HTTP reverse proxy works (nginx, Caddy, Traefik, …). What the hub needs from it:

- Route the hub's host name to the container's `:8080`, health check `GET /livez`.
- Pass WebSocket upgrades (`Connection: Upgrade`) and keep upgraded connections open for an hour or more (node
  sessions are kept alive by 20 s pings). Wait at least 100 s for an answer. Most answers start within `requestSec` (60 s)
  after the upload; two kinds can take longer: a chat answer that is not streamed, as every sealed one is (`openai.chatTimeoutSec`, 300 s), and a batch on
  `/openai/v1/embeddings`, which runs 4 inputs at a time and may take `requestSec` for every 4 of them plus 10 s. Behind
  a proxy with a fixed limit of 100 s, stream long chats and send small batches.
- Append the peer to `X-Forwarded-For` and set `X-Forwarded-Proto: https` when the visitor used https (behind a TLS
  terminating CDN, derive it from the CDN's header). Reject bodies above the hub's limit (10 MB) early if you like.
- The hub believes `X-Forwarded-For` / `X-Forwarded-Proto` **only** from `AIGW_TRUSTED_PROXIES` (the proxy's
  address). It walks `X-Forwarded-For` from the right, skipping trusted proxies; the first other address is the
  client.
- `CF-Connecting-IP` is used only with `AIGW_TRUST_CF_CONNECTING_IP=true` **and** when that first address is inside
  Cloudflare's published ranges (built in, overridable with `cloudflarePrefixes`; refresh from
  <https://www.cloudflare.com/ips/>). A LAN client talking to the proxy directly therefore cannot spoof it.

**Firewall:** nodes on another network segment that should use the LAN listener need TCP 8443 to the hub (see
*Segmented networks / VLANs* in NODE_PROTOCOL.md). Nothing may reach 9102 from outside the internal network.

## Connecting nodes

1. Create a node key: dashboard → *Keys* → kind **node**, name `tv` (or `POST /v1/admin/keys {"name":"tv","kind":"node"}`).
   The secret is shown once, together with the connect URL.
2. On the node (the Android app's `gateway.conf`), set the hub:
   - from anywhere: `wss://hub.example.com/v1/nodes/connect` (public certificate, no pin needed);
   - on the LAN: `ws://<hub LAN address>:8080/v1/nodes/connect` (plain WebSocket inside the LAN; the node key is
     still required). The Compose files and the systemd example keep port 8080 on `127.0.0.1`. To open it, set
     `AIGW_LISTEN=:8080` in `.env` (`server/docker-compose.yml`) or `hub.env` (systemd), or
     `AIGW_HTTP_PUBLISH=0.0.0.0:8080` in `.env` for `deploy/docker-compose.yml`; its override
     `docker-compose.host.yml` fixes the port to `127.0.0.1`.

   Better, and the default: keep the public URL and let nodes find the LAN themselves (*LAN-first*,
   [NODE_PROTOCOL.md](NODE_PROTOCOL.md)). The hub starts a TLS listener on **8443** (or the next free port) that
   serves only the node and pairing endpoints, with a self-signed certificate generated in `<dataDir>/lan-tls/`
   (keep it in the data volume; a new certificate reaches nodes with their next public welcome), detects its LAN
   addresses, advertises them in every welcome with the certificate's SHA-256 for nodes to pin, and announces itself
   over mDNS (`_aigw._tcp`). `server/docker-compose.yml` uses host networking for that; under Swarm, publish 8443 in host
   mode and pass the host's addresses in `AIGW_HOST_ADDRS`. Nothing else to set.
   Nodes on another VLAN need a firewall rule for 8443 (*Segmented networks / VLANs* in NODE_PROTOCOL.md).
3. Within seconds the node shows up on *Nodes* (`GET /v1/nodes` with the admin key) and its models on
   `GET /v1/models` with `"location": "peer:tv"`. Its benchmark results appear on *Registry*.

Revoking the key (dashboard or `DELETE /v1/admin/keys/{id}`) disconnects the node immediately (close code 4401).

Nodes that register over HTTPS (`POST /v1/nodes/register`, the hub calls the node back over pinned HTTPS; the older way,
see [app/README.md](../app/README.md#self-registration)) are accepted too (`nodes.allowHTTPSNodes`), but only on the
LAN, because the hub must reach the node's own address.

### Pause one model on one device

One model of one device can be paused without touching the device or its other models:

```sh
curl -X PUT -H "Authorization: Bearer $ADMIN" -d '{"node":"tv","model":"clip-l14-336","enabled":false}' $HUB/v1/listings
```

From then on nobody gets that model from that device, neither its owner nor the members of a group it is shared with (a
direct ticket handed out before works for up to 90 seconds). When no other device has the model, `GET /v1/models`
does not list it. `"enabled": true` brings it back. A pause survives restarts and works on every hub, with or without
credits. The request needs the admin key, the device's own node key, or a client key of its owner with the scope
`listings:write`. A device of another account is `404`, like one that does not exist. `GET /v1/listings` shows what is
paused.

## Keys

Virtual keys (LiteLLM style) live in SQLite. Only `HMAC-SHA256(pepper, secret)` is stored, so a copied database
cannot be used to test guessed keys without the pepper.

| Field | Meaning |
|---|---|
| `name` | `[A-Za-z0-9._-]{1,64}`, unique among active keys; shown in audit, usage and as the node name |
| `kind` | `client` (API callers) or `node` (a device): only `/v1/nodes/connect`, `/v1/nodes/register`, `/v1/nodes/unpair`, `POST /v1/registry/results`, its own `/v1/nodes/{name}/probe` and `…/estimate`, what a device needs to read (`/v1/packages`, `/v1/recipes/match`, `/v1/publishers`, `/v1/trust`, `/v1/revocations`), and its owner's `/v1/listings` (it changes only its own), `/v1/wallet`, `/v1/earnings`, `/v1/spend` |
| `scopes` | model globs (`*`, `clip-*`, `openai/*`); out-of-scope models answer 404 as if absent. `nodes:read` also shows full node details on `GET /v1/nodes` |
| `ratePerMinute` | sliding one-minute window; 0 = the account's `ratePerMin` for an account's key, else `defaultRatePerMinute` (120) |
| `dailyQuota` | requests per UTC day, 0 = the account's `dailyQuota` for an account's key, else unlimited; counted from the usage table, so it survives restarts; requests that a limit refused do not count |
| `enabled`, `createdAt`, `lastUsedAt`, `revokedAt` | |
| `owner` | the owner (account) the key belongs to; default 1 ("home", the operator). Keys from before owners were moved to owner 1 |
| `routing`, `maxPrice` | client keys: preference and price limit for priced requests (`balanced`, no limit); the price limit matters only with [credits](#credits): in credits mode the lower of it and the request's `X-Max-Price` counts, and without both the suggested price is the limit ([CREDITS.md](CREDITS.md)); change with `PATCH /v1/admin/keys/{id}` |
| `local` | `true` = **local only**: served only on a path that never leaves the owner's LAN, refused with 409 `not_local` otherwise (default `false`; set at creation or with `PATCH /v1/admin/keys/{id}` `{"local":true}`, or the dashboard's *Local only* box) ([Local only and the path indicator](#local-only-and-the-path-indicator)) |
| `maxBudget`, `budgetPeriod`, `tpmLimit`, `team` | optional tokens per minute and team, and a spend cap that counts only the credits of priced requests (per `none`/`daily`/`weekly`/`monthly` UTC window); shown as `limits`, changed with `PUT /v1/admin/keys/{id}/limits` ([Budgets, teams and alerts](#budgets-teams-and-alerts)) |

Secrets look like `sk-aigw-` + 43 base62 characters. The **admin key** (`AIGW_ADMIN_KEY`, ≥ 32 characters) is not
stored. It is the only key for the dashboard and it opens all of `/v1/admin/*`, of which [operator keys](#operator-keys)
can open parts; it has no rate limit. Wrong keys are limited only on the dashboard's sign-in page, not on `/v1/admin`, so
the admin key must be a random one of at least 32 characters (`openssl rand -hex 32`), never words.
`admin.allowFrom` (`AIGW_ADMIN_ALLOW_FROM`, IPs or CIDRs) limits where the admin key and operator keys work: from any
other client address (as worked out from `trustedProxies`) they are refused like a wrong key (401) and `/admin`
answers 404. Set it to the networks the operator's tools use, so a leaked key does not work through the public front.

```sh
curl -H "Authorization: Bearer $ADMIN" -d '{"name":"my-app","scopes":["clip-*"],"ratePerMinute":30,"dailyQuota":5000}' $HUB/v1/admin/keys
# → 201 {"key":{"id":3,"name":"my-app",…,"prefix":"sk-aigw-Ab12"},"secret":"sk-aigw-…","note":"store the secret now…"}
curl -H "Authorization: Bearer $ADMIN" -d '{"name":"camera","local":true}' $HUB/v1/admin/keys   # local only
curl -H "Authorization: Bearer $ADMIN" -X PATCH -d '{"local":false}' $HUB/v1/admin/keys/3        # switch it off again
curl -H "Authorization: Bearer $ADMIN" $HUB/v1/admin/keys            # ?all=1 includes revoked keys
curl -H "Authorization: Bearer $ADMIN" -X DELETE $HUB/v1/admin/keys/3   # or POST …/3/revoke
```

**The page in the browser.** `/account/try` lets a signed-in person send a picture or a message to their own devices
without a key. No secret goes to the browser: `GET /account/api/try/keys?model=…` and `POST /account/api/try/run?model=…`
(a sealed body, [E2E.md](E2E.md)) need the session, and the second one also the page's CSRF token and origin. They answer
like `/v1/sealing/keys` and `/v1/models/{id}/run` do for a key that may use its owner's devices only, so they cost no
credits. In credits mode the page has one switch for other people's devices, for the models of its forms (`chat`,
`image-classification`, `image-embedding`) that no own device can answer with now. It is off each time the page loads. It adds
`others=1` to both requests: they then answer like to a key that may use other accounts' devices too, those shared in a
[trusted group](GROUPS.md) before those on the market, the cheapest first,
and the first one names what the account can spend in `X-Credits-Available`. For a model of any other task `others=1`
changes nothing. An own device still comes first and is free. A device shared in a group is free too, also when it is on the
market: the page asks no question and sends `X-Max-Price: 0`. Else the page shows the price for the size of this message or
picture, and sends it only after the person agreed, with that price as `X-Max-Price`. Two pictures to compare are two
requests: the page asks once, with the sum, and sends neither when the credits do not cover both. It makes a picture at
most 1024 pixels wide and high. Where a request of size `S` costs less ([CREDITS.md](CREDITS.md#size-classes-and-prices)), a
larger picture is made smaller until its sealed request is an `S`: lower JPEG quality first (0.8 instead of 0.9), then at most
768 pixels (0.8, then 0.7). The first that fits is sent, and the page says when the picture got fewer pixels. When none fits,
the first one goes at its own price.
Each of the two requests counts as one against the account's limits. Usage and audit show them under the name `<account>.browser page`.
That row is not a key: nobody can sign in with it, it does not count towards `maxKeys`, and `GET /v1/admin/keys`
shows it only with `?all=1`, as revoked. A question to a chat model carries the wish for plain text in at most 200 words,
`enable_thinking: false` and `max_tokens: 500`.

### Operator keys

An **operator key** is a credential for part of the admin API, for a service that manages accounts for the
operator (an invite front end, a billing job) and should not hold the admin key. Each key has a name and scopes;
it reaches exactly the requests below and is refused (403) everywhere else on the hub, the model and node APIs
included. It has no rate limit, is not stored (the secret file is read at startup, at least 32 characters, never
the admin key), shows as `operator:<name>` in the audit log and the log, and is subject to `admin.allowFrom`. What such a
service may rely on from version to version is in [OPERATOR-API.md](OPERATOR-API.md), with an OpenAPI file.

| Scope | Requests |
|---|---|
| `accounts:read` | `GET /v1/admin/accounts` |
| `accounts:invites` | `GET`, `POST /v1/admin/accounts/invites`, `DELETE /v1/admin/accounts/invites/{id}` |
| `accounts:limits` | `PUT /v1/admin/accounts/{id}/limits` |
| `accounts:disable` | `POST /v1/admin/accounts/{id}/disable` |
| `accounts:enable` | `POST /v1/admin/accounts/{id}/enable` |
| `events:read` | `GET /v1/admin/events` |
| `usage:read` | `GET /v1/admin/usage` |
| `credits:read` | `GET /v1/admin/credits`, `…/credits/prices`, `…/credits/entries`, `…/credits/balances`, `…/credits/freezes`, `…/credits/canary`, `…/credits/reports` |
| `credits:prices` | `PUT /v1/admin/credits/prices` |
| `credits:write` | `POST /v1/admin/credits/grants`, `…/adjustments`, `…/reversals`, `…/freezes`, `…/freezes/{id}/lift` |
| `credits:canary` | `POST /v1/admin/credits/canary` |

The `credits:*` scopes are for the optional credits module ([CREDITS.md](CREDITS.md)).

```yaml
operatorKeys:
  - {name: invites, keyFile: /run/secrets/invites_key, scopes: [accounts:read, accounts:invites, events:read]}
```

or `AIGW_OPERATOR_KEYS=invites=accounts:read+accounts:invites+events:read@/run/secrets/invites_key` (entries
comma separated). Exports, imports, deletes, owner enrolment codes, keys and every other admin request stay with the
admin key.

## Local only and the path indicator

Every request takes one of these paths. The first three are **local** ("Local ✓"): neither the request nor the
node path leaves the owner's LAN. Everything else is **cloud** ("Not on your network", or "Cloud provider").

| `X-AIGW-Path-Detail` | `X-AIGW-Path` | Path |
|---|---|---|
| `ipc` | `local` | same device: the Android client library talking to the gateway app over Binder (reported by the library; the hub never sees it) |
| `direct-lan` | `local` | straight to a node's **private** LAN endpoint with a hub ticket ([DIRECT.md](DIRECT.md)) |
| `hub-lan` | `local` | relayed by the hub, with **both** halves on the LAN: the client reached the hub over the LAN, and the node is linked to the hub over the LAN |
| `hub-public` | `cloud` | relayed, but the client or the node link used the public URL (Cloudflare) |
| `direct-public` | `cloud` | a direct endpoint that is not a private address |
| `cloud-provider` | `cloud` | the OpenAI-compatible passthrough to a configured upstream provider (`openai.providers`) |

**Client → hub is LAN** when the client's address, as resolved by the trusted-proxy rules ([Reverse proxy](#reverse-proxy)),
is private (RFC 1918, IPv6 ULA `fc00::/7`, link-local, loopback) **and** the request did not pass through
Cloudflare: no Cloudflare edge address before the trusted proxies (the built-in ranges or `cloudflarePrefixes`)
and none of Cloudflare's headers (`CF-Connecting-IP`, `CF-Ray`, `CF-Visitor`, `CF-IPCountry`, `Cdn-Loop:
cloudflare`, so a `cloudflared` tunnel on the LAN counts as cloud). CGNAT (`100.64.0.0/10`, e.g. VPN overlays) and
public addresses are never LAN. Those headers can only make a request *less* local, so sending them gains a
client nothing. **Hub → node is LAN** when the node's WebSocket link came in the same way (the LAN listener, or a
private address without Cloudflare on the main listener: [NODE_PROTOCOL.md](NODE_PROTOCOL.md), "LAN-first"), or
for an HTTPS node, when its URL is a private IP literal. The dashboard's Nodes page shows each node's *Hub link*
(LAN / public URL); `GET /v1/nodes` (admin) has `lanLink`.

**The indicator.** Served answers carry `X-AIGW-Path: local|cloud` and `X-AIGW-Path-Detail: <detail>`; only a streamed
chat that began with a [keep-alive line](#silent-chat-streams) lacks them, because no node had answered yet.
Native run answers (`/v1/models/{id}/run`, `/v1/embed`) also get `"path"` next to `servedBy` / `via`; the
OpenAI-compatible API (`/openai/v1/*`) carries the headers only, so its bodies keep OpenAI's schema (an embeddings
batch is `cloud` if any input went via the cloud). `/v1/route` candidates carry `"path"` (`direct-lan`,
`direct-public`, and `hub-lan` / `hub-public` for the relay); the hub also tells the node each relayed job's path
(run frame `"path"`), so the app's dashboard can show it. The audit log stores the path of every request (`path`,
shown as *Local ✓*, *Not on your network* or *Cloud provider* in the dashboard's audit and recent-request tables; direct uses reported by nodes
are `direct-lan` when the client address the node saw is private). Clients: the Android library's
`Result.pathDetail()` / `isLocal()` ([client/README.md](../client/README.md)) and `tools/gateway_client.py`
(`"path"`, `"served"`).

**Local-only keys** (`"local": true`). The hub serves such a key only on a local path and never falls back to a
cloud provider. Anything else is refused with **409 `not_local`**, and `X-AIGW-Path-Missing` lists what was
missing:

| Missing | Meaning |
|---|---|
| `client-lan` | the request reached the hub over the public URL / Cloudflare (or from a public address): call the hub's LAN address |
| `node-lan` | no node that could serve the model is linked to the hub over the LAN (they use the public URL) |
| `no-cloud` | the model is a cloud-provider alias (`/openai/v1/chat/completions`, an embeddings alias with no node) |
| `direct-lan` | `/v1/route` only: no direct LAN endpoint near the client either, so nothing local is left |

The refusal also carries `X-Should-Retry: false`: the same request gets the same answer, and the official OpenAI
SDKs (Python, Node), which retry every 409 twice by default, read this header and raise the error after one try.
Clients that do not know the header see the same status and body as before.

On `/v1/route` a local-only key gets only direct candidates whose endpoint is a private address, and the relay
candidate only when the route call itself came over the LAN and a node is linked over the LAN; the route call may
itself come over the public URL (it carries no image), so a phone on the LAN with the hub's public URL still gets
its direct LAN candidates. A device on another VLAN than the hub, without a router rule for the hub's LAN address,
uses the public URL and therefore shows *Not on your network* (and gets `not_local` with a local-only key) until that rule
exists.

## API

All endpoints need `Authorization: Bearer <key>` (on `/anthropic/v1` also `x-api-key: <key>`) except `/livez`,
`/readyz`, `/healthz`, the dashboard's login page, and `/public/v1/*`. Errors on the native API always look like
`{"error":{"code","message"}}`. New codes: `429 quota_exceeded` (daily quota), and for the credits market
`402 insufficient_credits`, `402 max_price_exceeded`, `409 duplicate_request` and `403 market_disabled` (a
credits endpoint while `market.enabled` is off; a policy refusal like `forbidden`, not worth retrying), and
`409 not_local` (a local-only key on a path that is not local; [Local only](#local-only-and-the-path-indicator)). On
`/openai/v1` the error object also carries OpenAI's `"type"`; on `/anthropic/v1` errors use Anthropic's shape
([Anthropic Messages API compatibility](#anthropic-messages-api-compatibility-anthropic)).

### Probes

| Path | Answer |
|---|---|
| `GET /livez` | `{"ok":true}` |
| `GET /readyz` | `{"ok":true}`, or 503 while shutting down or when the database does not answer |
| `GET /healthz` | `{"ok","name","version","commit","uptimeSec"}`: deploys check `commit` |

### Native API

| Method | Path | Notes |
|---|---|---|
| GET | `/v1/models` | models of all online nodes in the key's scope: `{"models":[{"id","version","name","task","state","backend","input"?,"output"?,"memoryMB"?,"location":"peer:<best node>","nodes":[…]}],"rejected":[],"hint"?,"servedBy"}`. `hint`: why a client key can use no model now, in a sentence |
| GET | `/v1/models/{id}` | one model |
| POST | `/v1/models/{id}/run` | image body (JPEG/PNG/WebP/GIF/BMP/HEIF/AVIF, sniffed; text for `text-embedding` models), ≤ `maxBodyMB` → the node's run JSON with `"servedBy":"<node>","via":"<hub>"` |
| POST | `/v1/embed` | the default embedding model (`defaultEmbeddingModel`, else the first `image-embedding`), plus legacy `dim` / `embedding` |
| GET | `/v1/nodes` (`/v1/peers`) | admin or `nodes:read`: the phone hub's shape (`name,url,certSha256,source,reachable,models,modelDetails,lastSeenSecondsAgo,error,label,version,capacity`) plus `device,queue,inFlight,latencyMs,served,failures,connectedSecondsAgo`; other keys only see `{name,reachable,online,models}` for nodes with models in their scope |
| POST | `/v1/nodes/refresh` | same as GET (nodes push their state; nothing to poll) |
| POST | `/v1/nodes/register` | node keys: phone-hub HTTPS heartbeat → `{"ok","hub","node","ttlSeconds":90,"intervalSeconds":30}` |
| GET | `/v1/nodes/connect` | node keys: WebSocket ([NODE_PROTOCOL.md](NODE_PROTOCOL.md)) |
| POST | `/v1/route` | client keys: `{"model","version"?,"preference"?,"maxPrice"?,"client":{"addrs","subnets"}}` → `{"model":{"id","version"},"reusable"?,"candidates":[{"type":"direct","node","url","certSha256","ticket","expiresAt","match","uses"?,"price"},…,{"type":"relay","url","price"}],"directUnavailable"?,"directRetryAfter"?}`: the caller's own nearby nodes with multi-use 60 s tickets (other accounts' devices are relay only), relay last; without direct candidates `directUnavailable` says why (`no_node_near`, `quota_reserved`, `disabled`) ([DIRECT.md](DIRECT.md) §3). Ticket uses are reserved against rate limit and quota until reported |
| GET, POST | `/v1/admin/tickets`, `/v1/admin/tickets/rotate` | admin: the ticket keys; rotate (connected nodes get a `tickets` frame) |
| GET | `/health` | `{"ok","name","version","models":{"installed","loaded","rejected"},"queue","served","model","backend","nodes"}` |
| GET | `/metrics` | admin key only on the public port, and 404 there when `METRICS_ADDR` is set; use the metrics listener |

`X-Gateway-Hop` above 1 answers `508 loop_detected`.

### OpenAI-compatible API (`base_url = https://hub.example.com/openai/v1`)

```python
from openai import OpenAI
import base64
c = OpenAI(base_url="https://hub.example.com/openai/v1", api_key="sk-aigw-…")
img = "data:image/jpeg;base64," + base64.b64encode(open("photo.jpg", "rb").read()).decode()
v = c.embeddings.create(model="clip-l14-336", input=[img]).data[0].embedding

# a chat model on one of your nodes (kinherd-node with llama.cpp, docs/LLM.md)
r = c.chat.completions.create(model="qwen2.5-1.5b-instruct", messages=[{"role": "user", "content": [
    {"type": "text", "text": "What is in this photo?"},
    {"type": "image_url", "image_url": {"url": img}}]}])          # images only as data URLs
print(r.choices[0].message.content, r.usage.total_tokens)
for chunk in c.chat.completions.create(model="qwen2.5-1.5b-instruct", stream=True,
                                       messages=[{"role": "user", "content": "Write a haiku"}]):
    print(chunk.choices[0].delta.content or "", end="", flush=True) if chunk.choices else None
```

Thin wrappers that set `base_url`, read `KINHERD_HUB` / `KINHERD_KEY` (else the older names `AIGW_HUB` / `AIGW_KEY`),
expose the `X-AIGW-Path` headers and have a `run()` for image models on the native API are in
[`sdk/python`](../sdk/python) and [`sdk/js`](../sdk/js). They are not published; install them from a checkout.

| Method | Path | Notes |
|---|---|---|
| GET | `/models`, `/models/{id}` | `{"object":"list","data":[{"id","object":"model","created","owned_by","task"}]}`: node models (chat models have `task: "chat"`) plus configured chat aliases, only those the key may use |
| POST | `/embeddings` | `model`, `input`: a string, or an array of up to 64 items, each a `data:image/…;base64,…` string, `{"type":"image_url","image_url":{"url":"data:…"}}` (or `"image_url":"data:…"`), or `{"type":"text","text":…}`. `encoding_format` `float` or `base64` (little-endian float32; the OpenAI SDKs' default). Remote `http(s)` image URLs are refused (the hub does not fetch). Text goes only to `text-embedding` models; text sent to an image model is a 400 that says so. `dimensions` must equal the model's size. `usage` is 0. |
| POST | `/chat/completions` | **Node chat models first** (`task: "chat"`, e.g. llama.cpp on `kinherd-node`, [LLM.md](LLM.md)): `model`, `messages` (content a string or `text` / `image_url` parts; images only as `data:image/…;base64,…` URLs, at most 16, remote URLs refused), every other field (`temperature`, `tools`, `tool_choice`, …) passed to the node unchanged (tool calling: at most 128 tools / 256 KiB, `tool` messages need `tool_call_id`, answers keep `tool_calls` and `finish_reason: "tool_calls"`, [LLM.md](LLM.md#tool-calls)), except `max_tokens` / `max_completion_tokens`, capped at `openai.maxTokens` (4096; set when absent). `n` must be 1 (or absent) on node models: 400 otherwise; providers keep any `n` and count the usage they report. Answer: an OpenAI `chat.completion` with `usage` `{prompt_tokens, completion_tokens, total_tokens}` from the node's count, which also counts against `tpmLimit` ([Budgets](#budgets-teams-and-alerts)). When the node reports no usage, or the run is cancelled by the client, times out, is lost midway or ends with the node's error after the text has begun, the hub counts the node's late report (it asks for it with the cancel) or an estimate (about 4 characters per token of the messages and of the text already delivered, 256 per image, at least `openai.minChatTokens`), whichever is larger. Which node model a key gets is decided on what that key may see (its own nodes): another account's node never shadows a model, and nodes may not offer ids that are `openai.models` aliases (they are ignored). `stream: true` answers `text/event-stream` `data:` chunks ending with `data: [DONE]`, relayed as the node produces them (nodes with the `chat-stream` feature; others answer in one piece that the hub sends as chunks); `stream_options.include_usage` adds the usage chunk. A node lost mid-stream ends the stream with an error event and no `[DONE]`; so does a provider whose stream breaks off, is late or ends inside an event (`peer_unavailable` or `timeout`: the answer is incomplete, send the request again); a client that disconnects makes the hub cancel the node's run. Scopes, `reach` (own nodes, shared devices per `keys.shared`), `local` keys, rate and token limits, budgets, `X-AIGW-Path*` headers and the audit log apply as for every relayed run. The run is bounded by `openai.chatTimeoutSec` (300 s); the listener's `writeSec` does not cut it (the hub extends the write deadline for chat), while each streamed event must be written within 30 s, so a client that stops reading frees the node. Node chunks are compacted to one line each. **Otherwise** (no node the key may use offers the model): 404 unless `openai.providers` is configured; then passed through to the provider behind the alias (or `provider/model`), streaming SSE included. Providers serve the operator's keys (owner 1) and the admin key only, unless the provider sets `allowAccounts: true`. The provider's reported `usage` counts against `tpmLimit` (for streams the hub requests the usage chunk and drops it again when the client did not ask for it); when an answer, streamed or not, comes without one or not whole, or the caller leaves or `timeoutSec` passes once the provider has the request, the hub's estimate counts. Scopes apply to the alias name. A model alias also works on `/embeddings` |
| POST | `/responses` | **The OpenAI Responses API on node chat models**, stateless. The hub translates the request to a chat completion and runs it exactly as `/chat/completions` on a node (every rule above: scopes, reach, `local` keys, rate and token limits, budgets, `openai.maxTokens`, `openai.chatTimeoutSec`, path headers, audit). `input` a string or items: `message` (roles `user`, `assistant`, `system`, `developer`; parts `input_text`, `input_image` with a `data:image/…;base64` `image_url`, `output_text`), `function_call`, `function_call_output` (`reasoning` items are dropped); `instructions` becomes the leading system message; `tools` of type `function` only; `tool_choice` (`auto`, `none`, `required`, `{type: "function", name}`), `parallel_tool_calls`, `max_output_tokens` (→ `max_tokens`, clamped), `temperature`, `top_p`, `text.format` (`json_object`, `json_schema`), `user` / `safety_identifier`. **Nothing is stored**: `store` is accepted and always answered as `false`; `previous_response_id`, `conversation`, `background: true` and `item_reference` items are 400s (send the whole conversation in `input`), and `GET /responses/{id}` is 404. Answer: a `response` object (`status` `completed`, or `incomplete` with `incomplete_details.reason` `max_output_tokens`), `output` `message` / `function_call` items, `usage` `{input_tokens, output_tokens, total_tokens}` (the hub's estimate when the node reports none). `stream: true`: `response.created`, `response.in_progress`, `response.output_item.added`, `response.content_part.added`, `response.output_text.delta`… / `response.function_call_arguments.delta`…, the matching `.done` events, `response.output_item.done`, then `response.completed` (or `response.incomplete`; `response.failed` when the node is lost midway); each event has `event:` and `sequence_number`. Built-in tools (web search, file search, computer use), file inputs and remote image URLs are refused. Only node models: cloud provider aliases are a 404 here (use `/chat/completions`). Sealed bodies: 415 ([E2E.md](E2E.md) §6) |

```python
r = c.responses.create(model="qwen2.5-1.5b-instruct", instructions="Be brief.", input="Why is the sky blue?", store=False)
print(r.output_text, r.usage.total_tokens)      # previous_response_id is not supported: pass the history in input
```

<a id="silent-chat-streams"></a>
**Silent chat streams.** When a streamed chat on a node has sent nothing for 45 seconds, the hub sends the comment line
`: keep-alive` and repeats it while the stream is silent, so that a proxy does not give up during a long prompt. SSE
clients ignore it. If that happens before the first token, the status is already 200: the `X-AIGW-Path` headers are
missing and a later failure arrives as an error event, not as 503 or 504. This holds for `/chat/completions`, `/responses`
and Anthropic `/messages`. Answers that are not streamed, sealed chats and the streams of cloud providers get no such line:
a proxy in front needs a limit above `openai.chatTimeoutSec` for them.

### Anthropic Messages API compatibility (`/anthropic`)

The Anthropic Messages API on **node chat models** (llama.cpp on `kinherd-node`, [LLM.md](LLM.md)), so Anthropic SDKs and
other Messages API clients work against your own machines. Requests are translated to an OpenAI chat completion and run
exactly like `/openai/v1/chat/completions` on a node: the same key checks (client keys and the admin key; node keys
403), scopes, reach (own nodes, shared devices per `keys.shared`), `local` keys (never through the public URL),
rate and token limits, daily quotas, budgets, `openai.maxTokens`, `openai.chatTimeoutSec`, body size limit,
`X-AIGW-Path*` headers and the audit log. Cloud provider aliases are not served here (404).

Authentication: `x-api-key: <key>` (what `ANTHROPIC_API_KEY` sends) or `Authorization: Bearer <key>`
(`ANTHROPIC_AUTH_TOKEN`). `anthropic-version` and `anthropic-beta` are accepted and ignored, as is the `?beta=true`
query some clients add. Errors use the Messages API error shape, `{"type":"error","error":{"type":"invalid_request_error",
"message":…,"code":…}}` (`code` is the hub's code from the table above; types `authentication_error` 401,
`billing_error` 402, `permission_error` 403, `not_found_error` 404, `request_too_large` 413, `rate_limit_error`
429, `overloaded_error` 503, `timeout_error` 504, `api_error` other 5xx, `invalid_request_error` the rest).

| Method | Path | Notes |
|---|---|---|
| POST | `/anthropic/v1/messages` | `model` (a node chat model id), `max_tokens` (required; clamped to `openai.maxTokens`), `messages` (`user` / `assistant`, content a string or blocks: `text`, `image` with a `base64` source, `tool_use`, `tool_result` with string or `text` / `image` content and `is_error`; `thinking` / `redacted_thinking` blocks are dropped), `system` (a string or `text` blocks), `tools` (custom tools: `name`, `description`, `input_schema`), `tool_choice` (`auto`, `any`, `tool`, `none`, `disable_parallel_tool_use`), `stop_sequences`, `temperature`, `top_p`, `metadata.user_id`. Ignored: `top_k` (the node does not pass it to llama.cpp), `thinking`, `cache_control`, `service_tier`. Refused (400): image `url` / `file` sources, `document` blocks, server tools (web search, bash, code execution, …). Images inside a `tool_result` go to the model in a user message right after the tool answer (OpenAI tool messages carry text only). Answer: a `message` with `text` and `tool_use` blocks, `stop_reason` `end_turn`, `max_tokens`, `tool_use` or `stop_sequence` (only when the node says which stop word matched: llama.cpp does not, so a stop sequence reads as `end_turn`), and `usage` `{input_tokens, output_tokens}` (the hub's estimate when the node reports none). `stream: true`: `message_start`, `ping`, per block `content_block_start`, `content_block_delta` (`text_delta`, or `input_json_delta` for `tool_use`), `content_block_stop`, then `message_delta` (`stop_reason`, `usage`) and `message_stop`; `message_start` carries the hub's prompt estimate, `message_delta` the usage the hub counts: the node's report, or the hub's estimate when the node reports none. A node lost midway ends the stream with an `error` event and no `message_stop`. Sealed bodies: 415 ([E2E.md](E2E.md) §6) |
| POST | `/anthropic/v1/messages/count_tokens` | Same body (`max_tokens` optional); `{"input_tokens": n}`, **an estimate** (about 4 characters per token, 256 per image; no node runs, no tokens are counted against limits; scopes and reach apply, and a `local` key gets it only over the LAN) |
| GET | `/anthropic/v1/models`, `/anthropic/v1/models/{id}` | The node chat models the key may use: `{"data":[{"type":"model","id","display_name","created_at"}],"has_more":false,"first_id","last_id"}` |

```sh
# any Messages API client on a model of your own nodes (a client key; a local key works from the LAN address)
export ANTHROPIC_BASE_URL=https://hub.example.com/anthropic
export ANTHROPIC_API_KEY=sk-aigw-…
curl -s $ANTHROPIC_BASE_URL/v1/messages -H "x-api-key: $ANTHROPIC_API_KEY" -H 'anthropic-version: 2023-06-01' \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen3-coder-30b","max_tokens":256,"messages":[{"role":"user","content":"Hi"}]}'
```

```python
import anthropic
c = anthropic.Anthropic(base_url="https://hub.example.com/anthropic", api_key="sk-aigw-…")
m = c.messages.create(model="qwen2.5-1.5b-instruct", max_tokens=256, messages=[{"role": "user", "content": "Hi"}])
print(m.content[0].text, m.stop_reason, m.usage.output_tokens)
```

Tool use needs a model and llama-server set up for tools (`"tools": true`, [LLM.md](LLM.md#tool-calls)); coding
clients need tool use and a large context (`ctxSize` 32k or more), so pick a coding model that knows tools.

### Compatibility registry (does model X run on device Y?)

| Method | Path | Notes |
|---|---|---|
| GET | `/v1/registry?model=&device=&status=&backend=&latest=1&limit=` | any key; the admin key sees every result, other keys the operator's and their own owner's (each result carries `owner` and `via`: `frame`, `api`, `seed`). `model` accepts globs; `device` matches name, manufacturer, model or SoC (substring) or the id; `status` `works`/`tweaks`/`fails` |
| GET | `/v1/registry/devices`, `/v1/registry/models` | client keys and the admin key (node keys: 403). Scoped like `/v1/registry`: the admin key sees every row; other keys the device rows the seed or the operator filed plus the rows a result or recipe status of the operator or of their own owner references, and the catalogue's model versions plus the versions the operator's or their own owner's results name. Another owner's model ids, versions and device rows are never listed. The operator's own keys also see rows no result references and unattributed ones (so a hub without accounts lists every row) |
| POST | `/v1/registry/results` | admin (`source: "manual"`) or node keys (`"auto"`; a connected node may omit `device`). One result or `{"results":[…]}`: `{"model","version","device":{"manufacturer","model","soc","os","ramMB","accelerators"},"backend","status","p50ms","p95ms","accuracy","tweaks","notes"}` |

The registry starts from [`server/seed/registry.json`](../server/seed/registry.json) (embedded; the owner's
measured TV and Pixel results, and the model catalogue with each model's `memoryMB`, `accelerators` and `compute`
metadata for the estimator). It is applied once per seed `version`; raising the version replaces only the
seeded rows. Node `benchmark` frames are filed automatically.

### Device probes and estimates ("what can this device run")

Details: [DEVICE_PROBE.md](DEVICE_PROBE.md) (*Hub*, *Estimates*).

| Method | Path | Key | Notes |
|---|---|---|---|
| GET | `/v1/nodes/{name}/probe` | admin, the node's own key, client keys of the node's owner | the latest sanitised probe from the node's `hello`: `{"node","receivedAt","excluded","probe":{…}}`; 404 for other owners' nodes (not 403: names are not confirmed) |
| GET | `/v1/nodes/{name}/estimate` | same | every catalogue model on that node (the catalogue as the node's owner may see it: the seed's, the operator's and that owner's model versions, the package store and the node's own models): `{"node","estimate":{"basis","confidence","device":{…,"runtimes":[…]},"notes","estimates":[{"model","version","verdict","confidence","reasons","backend","p50ms","source","memory":{"needMB","availableMB","basis"},"backends":[{"backend","class","p50ms","source","status"}],"installed","price"?:{…suggestion}}]}}` |
| POST | `/v1/estimate`, `/public/v1/estimate` | none | "check my device": a probe document, or `{"probe":…,"device":{hello facts}}` (≤ 68 KB). Same answer as above over the public catalogue (the seed's and the operator's model versions), compared with the operator's registry results of the same device model; nothing is stored. `estimatePerMinute` (10) per IP; the `/public` path has the website CORS |
| GET | `/v1/registry/probes`, `/public/v1/registry/probes` | any key / none | anonymous aggregate per device class (vendor, product, CPU model, distro): node count, medians of RAM, threads, memory bandwidth and per-backend reference-model p50 and FC throughput, majority ISA. A class appears only with ≥ `probeMinNodes` (3) approved nodes of ≥ `probeMinOwners` (2) owners within `probeMaxAgeDays` (90); containers and VMs never count |
| GET | `/v1/admin/probes` | admin | every stored probe: node, owner, received (hour), class, container/VM, approved |

### Recipes, packages, pairing

Details and shapes: [RECIPES.md](RECIPES.md) and [PAIRING.md](PAIRING.md).

| Method | Path | Key | Notes |
|---|---|---|---|
| GET | `/v1/packages`, `/v1/packages/{id}/{version}` | node, admin | signed model packages in the store |
| GET, HEAD | `/v1/packages/{id}/{version}/{file}` | node | `ETag` = sha256, `Range` |
| GET | `/v1/recipes/match` | node, admin | signed recipes for the node's device, best first |
| GET | `/v1/publishers` | node, admin | trusted publisher keys `[{keyId, publicKey}]` |
| POST | `/v1/nodes/pair` | none (code) | one-time code → node key (pending when `requireNodeApproval`) |
| POST | `/v1/nodes/pair/device`, `/v1/nodes/pair/device/token` | none | device authorization flow for headless nodes |
| * | `/v1/admin/recipes[…]`, `/v1/admin/packages[…]`, `/v1/admin/pairings[…]`, `/v1/admin/approvals[…]`, `/v1/admin/device-auth[…]` | admin | upload/list/delete, pairing codes, approvals |
| GET | `/public/v1/registry/recipes` | none | recipes with "verified on N devices" (a count over every node); the listed verified devices are seed and operator device rows only. An account's node reporting a recipe status files its device as a node row, never an operator row |
| * | `/v1/admin/releases[…]` | admin | signed node releases: list, upload (tar), delete, `…/latest` moves the channel ([UPDATES.md](UPDATES.md)) |
| GET | `/install.sh`, `/downloads/<release>/<file>`, `/updates/manifest.json` | none | installer defaulting to this hub, release files, the signed update manifest; also on the LAN listener; per-IP limits `releases.*Per10Min` ([UPDATES.md](UPDATES.md)) |

Pending (unapproved) node keys may only connect; everything else answers 403 `node_pending`.

### Credits

Credits are an optional module, off by default. A self-hosted hub does not need them; the older mode without a price
table is paused. While the module is off (`market.enabled` / `AIGW_MARKETPLACE`), keys only reach the nodes of their
own owner and the ones shared with it in a [group](GROUPS.md), nothing costs anything, and `/public/v1/market`,
`/v1/earnings` and the credits routes ([which ones](CREDITS.md)) answer 403 `market_disabled`. With it on, a key also needs
`"reach": "market"` (default `own`) to use other owners' devices. With `market.priceTable` on as well (credits mode,
[CREDITS.md](CREDITS.md)) the operator pushes one table of suggested prices, each owner may ask more or less, other owners'
devices take sealed requests only, and the market may run in hosted mode.

Two of the routes below do more than credits: `/v1/listings` also
[pauses a model](#pause-one-model-on-one-device), and teams and limits work on every hub
([Budgets, teams and alerts](#budgets-teams-and-alerts)).

| Method | Path | Key | Notes |
|---|---|---|---|
| GET, PUT | `/v1/listings` | client, node, admin (`?owner=`) | the owner's nodes × models: `enabled` (false pauses the model there), `visibility` (`market` or `private`; putting a [chat model that only its owner can use](CREDITS.md#who-sets-the-price) on the market is 400) and, for credits, price (0: the suggested one), suggested price, range, explanation and, when other accounts cannot buy it, the reason (`notOffered`), and `ownerOnly: true` for a chat model that [nobody but its owner gets](CREDITS.md#account-page), in groups neither; PUT by the node's own key, a client key with scope `listings:write`, or the admin |
| GET | `/v1/wallet`, `/v1/earnings?days=`, `/v1/spend?days=` | client, node, admin (`?owner=`) | balance, holds and history; sales per node/model/day; purchases per key/model/day |
| POST | `/v1/credits/stop` | client key with scope `listings:write`, admin (`?owner=`) | with credits: ends every offer of the account's devices to strangers ([CREDITS.md](CREDITS.md#stop-offering-everything)) |
| POST | `/v1/credits/reports` | the client key that made the request | with credits: reports a request another account's device answered ([CREDITS.md](CREDITS.md#reports)) |
| * | `/v1/admin/owners[…]`, `/v1/admin/market`, `PATCH /v1/admin/keys/{id}` | admin | owners, top-ups (`POST /v1/admin/owners/{id}/grant`), keys for an owner, platform fee |
| * | `/v1/admin/owners/{id}/teams[…]`, `…/budget`, `…/alerts`, `/v1/admin/keys/{id}/limits` | admin | teams, key limits, spend report, budget alerts ([Budgets, teams and alerts](#budgets-teams-and-alerts)) |
| GET | `/v1/teams`, `/v1/budget` | client, admin (`?owner=`) | the owner's teams and spend per key/team in the current budget windows |
| GET | `/public/v1/market` | none | models on the market with the prices owners ask and device classes (no names); `Cache-Control: no-cache` and an `ETag` |
| GET | `/public/market` | none | the same as a page for people (no JavaScript), with how to begin; 404 without credits mode; the rate limit of `/public/registry` |

### Accounts (operator API)

The operator's controls over self-service accounts ([ACCOUNTS.md](ACCOUNTS.md)), the same actions as the dashboard's
*Accounts* page (both write the same `admin` account events). They need the admin key; an [operator key](#operator-keys)
opens the list, the invites, the limits, disable and enable, each with its own scope. The promise about what stays the
same between versions, with an OpenAPI file, is [OPERATOR-API.md](OPERATOR-API.md). Errors use the usual
`{"error":{"code","message"}}` format. Bodies are JSON objects of at most 4 KiB; unknown fields are refused (400).
`{id}` is the account's **owner id** (`owner` in the list), as in `/v1/admin/owners/{id}`; the operator (owner 1), an
owner without a sign-in and a missing or deleted account all answer 404 `not_found`. `PUT …/limits` answers 500 and
changes nothing when the stored limits cannot be read. On the dashboard's page an action that was refused or failed
answers 400, with the reason on the page.

| Method | Path | Body → answer |
|---|---|---|
| GET | `/v1/admin/accounts?limit=&offset=` | → `{"accounts":[…],"total","limit","offset"}` (limit 1..1000, default 100), ordered by account id |
| GET, PUT | `/v1/admin/accounts/policy` | `{"registration"?: "open"\|"invite"\|"closed", "maxAccounts"?: 1..100000}` → `{"registration","maxAccounts","accounts"}` |
| GET, POST | `/v1/admin/accounts/invites` | list → `{"invites":[…]}` with `state` `active`/`used`/`revoked`/`expired`; create `{"note"?: ≤120 chars, "days"?: 1..90 (7), "handle"?}` → 201 `{"invite","code","link"}`, single use, the code shown once; with `handle` the invite registers exactly that handle (normal handle rules; 400 if malformed or reserved, 409 if taken; listed as `handle`) |
| DELETE | `/v1/admin/accounts/invites/{id}` | revoke → `{"ok":true}` (404 if missing or already revoked) |
| PUT | `/v1/admin/accounts/{id}/limits` | `{"maxKeys","maxNodes","ratePerMin","dailyQuota"}`, all four, 0..10⁹, and optionally `"monthlyBytes"` (0..2⁵⁰) and `"maxInFlight"` (0..10⁹), which keep their value when left out; 0 keys or devices means none, 0 for the others no limit → `{"account","limits"}` |
| GET | `/v1/admin/accounts/{id}/export` | → the account's `aigw-export-v1` file as a download (`?history=0` leaves out daily usage and account events); also for a disabled account |
| POST | `/v1/admin/accounts/{id}/enrolment` | → 201 `{"account","enrolment":{"code","link","expiresAt","singleUse"}}`: a new passkey enrolment code (replaces unused ones), shown once |
| POST | `/v1/admin/import` | an `aigw-export-v1` file (≤ 16 MiB); the account gets this hub's default limits, or with `?keepLimits=1` (`kinherd import -keep-limits FILE`) the ones in the file → 201 `{"account","keys":[{"id","name","secret"}],"enrolment","nodesAwaitingPairing","teams","groups","membersInvited","notes"}`; 409 when the handle is taken, 400 for an unknown version, unknown fields or a bad value, 413 when too large |
| POST | `/v1/admin/accounts/{id}/disable`, `…/enable` | → `{"account","keys"}` (keys turned off / back on) |
| DELETE | `/v1/admin/accounts/{id}` | `{"confirm":"<handle>"}` → `{"ok":true,"account":{"id","owner","handle"},"revokedKeys"}` |

```bash
curl -H "Authorization: Bearer $ADMIN" "$HUB/v1/admin/accounts?limit=50"
# → {"accounts":[{"id":1,"owner":2,"handle":"alice","displayName":"Alice","status":"active",
#     "createdAt":"2026-11-20T09:12:00Z","passkeys":2,"lastSeen":"2026-11-21T08:03:11Z","keys":1,"nodes":2,
#     "limits":{"maxKeys":10,"maxNodes":10,"ratePerMin":60,"dailyQuota":10000}}],"total":1,"limit":50,"offset":0}
curl -H "Authorization: Bearer $ADMIN" -X PUT -d '{"registration":"invite","maxAccounts":20}' $HUB/v1/admin/accounts/policy
# → {"registration":"invite","maxAccounts":20,"accounts":1}
curl -H "Authorization: Bearer $ADMIN" -d '{"note":"for Bob","days":3}' $HUB/v1/admin/accounts/invites
# → 201 {"invite":{"id":4,"note":"for Bob","createdAt":"…","expiresAt":"…","usesLeft":1,"state":"active"},
#        "code":"9f2c…","link":"https://hub.example.com/account/register?invite=9f2c…","note":"send the link now: …"}
curl -H "Authorization: Bearer $ADMIN" -X DELETE $HUB/v1/admin/accounts/invites/4
curl -H "Authorization: Bearer $ADMIN" -X PUT -d '{"maxKeys":5,"maxNodes":3,"ratePerMin":30,"dailyQuota":2000}' $HUB/v1/admin/accounts/2/limits
curl -H "Authorization: Bearer $ADMIN" -X POST $HUB/v1/admin/accounts/2/disable
# → {"account":{"id":1,"owner":2,"handle":"alice",…,"status":"disabled"},"keys":3}
curl -H "Authorization: Bearer $ADMIN" -X DELETE -d '{"confirm":"alice"}' $HUB/v1/admin/accounts/2
# → {"ok":true,"account":{"id":1,"owner":2,"handle":"alice"},"revokedKeys":3}
curl -H "Authorization: Bearer $ADMIN" -X PUT -d '{"maxKeys":5,"maxNodes":3,"ratePerMin":30,"dailyQuota":2000,"monthlyBytes":10737418240,"maxInFlight":4}' \
  $HUB/v1/admin/accounts/2/limits
curl -H "Authorization: Bearer $ADMIN" $HUB/v1/admin/accounts/2/export > alice.json     # or: kinherd export -owner 2 > alice.json
curl -H "Authorization: Bearer $ADMIN" --data-binary @alice.json $NEW_HUB/v1/admin/import  # or: kinherd import alice.json
# → 201 {"account":{"id":1,"owner":2,"handle":"alice",…},"keys":[{"id":7,"name":"alice.laptop","secret":"sk-aigw-…"}],
#        "enrolment":{"code":"…","link":"https://new.example.com/account/enrol?code=…","expiresAt":"…","singleUse":true},
#        "nodesAwaitingPairing":2,"notes":["1 device share(s) were not imported: …"]}
```

Export and import, the file format and what moves: [ACCOUNTS.md](ACCOUNTS.md#export-and-import).

Deleting revokes the account's keys (its devices disconnect at once), removes pending device requests and
approvals, its passkeys, recovery codes, sessions, limits, teams, budget alerts, groups and shares, and the
sign-in. The revoked keys, the request audit, usage and the account events stay, and so does the owner, so the
handle is never given to someone else.

### Public endpoints (no key)

A website of yours can show the registry, offer the estimate or take waitlist sign-ups with these; kinherd.dev calls
none of them. They have per-IP rate limits. Browsers on another origin may call them only when it is listed in
`public.origins` / `AIGW_PUBLIC_ORIGINS` (exact origins, e.g. `https://<website-domain>`). A site the hub serves itself
([Website on the hub](#website-on-the-hub)) is on the same origin and needs no CORS. A waitlist form without JavaScript
is answered with `303` to `<origin>/waitlist/thanks/` only for a listed origin, so list the hub's own origin for that.

### Website on the hub

Without a site, a browser (GET or HEAD with `text/html` in `Accept`) that opens `/` is sent to `/admin` on a
self-hosted hub and to `/account` on a hosted cell, and any other path outside the APIs gets a small HTML "not
found" page linking there; API clients and API paths keep the JSON 404.

With `web.siteDir` / `AIGW_SITE_DIR` set, the public listener (not the LAN listener) serves the static website from
that directory for every request no hub route claims. Hub routes always win: `/v1/…`, `/openai/…`, `/health`,
`/metrics`, `/admin`, `/account`, `/public/`, `/downloads/`, `/updates/`, `/install.sh`, `/healthz`, `/livez`,
`/readyz` answer as before, and unknown `/v1` and `/openai` paths keep their JSON 404. Everything else is the site:
GET and HEAD only (405 otherwise), no listings, dotfiles 404 except `/.well-known/`, files opened through an
`os.Root` (no `..`, no symlink out of the directory), `/x/` → `x/index.html`, `/x` → `x`, `x.html`, `x/index.html`,
the site's `404.html` with status 404, precompressed `.br`/`.gz` when accepted, `Cache-Control` immutable for
`/_astro/`, a week for `/ort/ /models/ /pagefind/ /fonts/`, a day for `/og/`, revalidate for HTML, and the site's own
security headers (CSP from the build's `.site-csp.txt`, `X-Frame-Options: DENY`, `Referrer-Policy:
strict-origin-when-cross-origin`, `Permissions-Policy`, COOP/CORP `same-origin`). The site's build info is
`/healthz.json` (the hub's `/healthz` stays the hub's). Site requests are not written to the audit log.

The directory may be a symlink that a deploy swaps; it is resolved per request, so a new build is live without a
hub restart. A deploy can upload `dist/` to `<site>/releases/<sha>/` on the server and swap `<site>/current` (a
relative symlink); mount `<site>` read-only at `/site` with `AIGW_SITE_DIR=/site/current` (mount the parent
directory, not the symlink: Docker would resolve a mounted symlink once, at container start).

`/downloads/latest/<file>[?channel=]` answers `302` to `/downloads/<release>/<file>` of the channel's latest release
(`Cache-Control: no-store`), so the website can link to the current APKs and `SHA256SUMS`; `latest` is
therefore a reserved release name.

| Method | Path | Notes |
|---|---|---|
| GET | `/public/v1/registry?model=&device=&status=&backend=` | the operator's results only (other owners' appear only in the aggregates below), latest per model/device/backend: `{"results":[{"model","version","device":{"name","manufacturer","model","soc","os","ramMB","accelerators","notes"},"backend","status","p50ms","p95ms","accuracy","tweaks","notes","source","date"}],"count"}`. No submitter names, ids, node names or addresses. `Cache-Control: public, max-age=300`, `ETag` / `If-None-Match` → 304. `registryPerMinute` (60) per IP |
| GET | `/public/v1/registry/devices`, `/public/v1/registry/models` | same caching; devices: the seed's and operator's device rows only, class-level fields (`slug`, `name`, `manufacturer`, `model`, `soc`); models: the seed's catalogue and the versions the operator's own results (seed, admin key, the operator's nodes) name, never a version only another owner filed |
| GET | `/public/v1/registry/index`, `/public/v1/registry/devices/{slug}`, `/public/v1/registry/models/{id}` | the public benchmark registry: k-anonymous device class × model × backend cells (≥ `registryMinOwners` owners; [DEVICE_PROBE.md](DEVICE_PROBE.md), *Public benchmark registry*); same caching |
| GET | `/public/registry`, `/public/registry/devices/{slug}`, `/public/registry/models/{id}` | the same as server-rendered HTML (no JavaScript, strict CSP); same caching and rate limit |
| GET | `/public/v1/registry/probes` | k-anonymous device-class aggregate of node probes (see *Device probes and estimates*); same caching |
| POST | `/public/v1/estimate` | a device probe → what it can run, nothing stored; `estimatePerMinute` (10) per IP |
| POST | `/public/v1/waitlist` | JSON or form: `{"email","name"?,"company"?,"useCase"?,"consent":true,"website":""}`. `email` must be valid (stored lower-case, deduplicated), `consent` must be true, `name`/`company` ≤ 100 and `useCase` ≤ 1000 characters. `website` is a honeypot: leave it empty and hide it with CSS, because a filled one is accepted silently and not stored. Always `202 {"ok":true,"message":"Thanks, you are on the list."}`, whether new or duplicate (no enumeration, the email is never echoed). `waitlistPerHour` (5) per IP. The client IP is stored with each sign-up for abuse handling. With `public.waitlistEnabled: false` (`AIGW_WAITLIST_ENABLED=false`) the waitlist is closed: every post answers `410 {"error":{"code":"gone","message":"the waitlist is closed"}}` (JSON and form posts alike, before the rate limit) and stores nothing; entries already stored stay, and the dashboard's *Waitlist* page and CSV export keep working |

The dashboard's *Waitlist* page lists sign-ups and exports CSV. Cells that start with `= + - @` are prefixed with
`'` against spreadsheet formula injection.

```js
// website
await fetch("https://hub.example.com/public/v1/waitlist", {method: "POST", headers: {"Content-Type": "application/json"},
  body: JSON.stringify({email, name, useCase, consent: true, website: honeypot.value})});
```

### Usage and audit

| Method | Path | Key | |
|---|---|---|---|
| GET | `/v1/admin/usage?days=7` | admin, `usage:read` | one row per day × key × owner × model: `requests`, `errors`, `bytesIn`, `bytesOut` (request and response bodies through the hub), `avgMs`, `routes`, `tickets`, `direct`, `directErrors`, `directBytesIn`, `directBytesOut` (as nodes report them), `directAvgMs`, `owner` |
| GET | `/v1/admin/usage?owner=<id>` | admin, `usage:read` | the same rows for one owner's keys |
| GET | `/v1/admin/usage?by=owner` | admin, `usage:read` | totals per owner and day (all keys and models, revoked keys included); combine with `owner=` and `days=`. An answer that has the most rows it can have (10,000, and 5,000 without `by=owner`) says `"truncated": true`: ask for fewer days or one owner |
| GET | `/v1/admin/audit?limit=&offset=&key=&model=` | admin | request audit, newest first; each entry names its `owner`. A chat stream that failed or was stopped is recorded with the error's status (502, 504, 499), although the client saw 200 when it began |
| GET | `/v1/admin/events?after=&limit=&owner=` | admin, `events:read` | the event outbox ([Events and webhooks](#events-and-webhooks)) |

Usage is counted per **owner** (the account of the key that made the request): two owners' rows never merge, even
when one reuses a key name another owner had before. Requests without a key, and usage written before owners were
recorded whose key name was used by more than one owner, have owner 0 and do not appear in `by=owner`.

```bash
curl -H "Authorization: Bearer $ADMIN" "$HUB/v1/admin/usage?by=owner&days=2"
# → {"usage":[{"day":"2026-11-21","owner":2,"requests":120,"errors":1,"routes":4,"tickets":10,"bytesIn":2097152,
#     "bytesOut":81920,"direct":8,"directErrors":0,"directBytesIn":65536,"directBytesOut":8192}, …]}
```

### Dashboard (`/admin`)

Server-rendered (Go templates, no JavaScript), light/dark, works on a phone. Pages: Overview (nodes online, requests and
errors per minute and per 24 h, endpoints, recent requests), Nodes (pending approvals with fingerprint and first-seen
IP, Approve/Reject; device, models, EWMA latency, load, last seen, last error, advertised direct endpoints; paired
devices that are not connected, with Remove), a node page per node (`/admin/nodes/{name}`: the stored device probe, the
probe's runtime benchmarks and the estimate table of every catalogue model with verdict, p50, source, confidence, RAM
need), Recipes (list, view, upload signed YAML), Packages (upload archive or files, list, delete),
Add device (pairing code with a server-side SVG QR; *Approve a device* at `/admin/pair` for the device flow), Models
(where each runs, registry counts), Registry (filters, model × device matrix, results with tweaks; moderation of the
public registry: registry-trusted owners, hide/unhide results, exclude/include nodes, outlier flags, moderation log),
Keys (create, revoke, secret shown once), Usage (per key, per day × key × model; relay, tickets and direct requests
apart), Audit (paged, filter by key/model), Waitlist (+ CSV), and only with credits on: Devices & prices (each node ×
model of an owner with its price, the suggested price, range and explanation, visibility and enable), Earnings, Wallet
(balance, holds, spend, history) and Owners (create, top up, platform fee, ledger check).

Login uses the admin key. It creates a random session (memory only, so a restart signs you out) in a cookie
`aigw_session` with `Secure; HttpOnly; SameSite=Strict; Path=/admin` (no `Secure` over plain http on this machine, see
above). Every form carries the session's CSRF token, and every request but GET and HEAD without it, or whose
`Origin`/`Referer` names another host, is refused. After 10 failed logins in 15 minutes an IP (an IPv6 address
counts as its /64) is locked out. A strict CSP is sent (`default-src 'none'; style-src 'self'; form-action 'self';
frame-ancestors 'none'`), with `no-store`.

The files under `/admin/static/` and `/account/static/` are linked with `?v=<hash of the file>` and may be cached for a
year under that address; with another `v` or none they are checked on every use (`no-cache`, `ETag`). A cache in front
of the hub must keep the query string in its key.

### Metrics (`METRICS_ADDR`, e.g. `:9102`, no auth, never published)

`aigateway_requests_total{model,status}`, `aigateway_request_duration_seconds{model}` (histogram),
`aigateway_forwarded_requests_total{peer,model,status}` (`status="error"` = transport failure),
`aigateway_forwarded_seconds_total{peer,model}`, `aigateway_node_up{node,source}`, `aigateway_node_inflight{node}`,
`aigateway_node_queue_depth{node}`, `aigateway_node_latency_ms{node,model}`, `aigateway_nodes_online`,
`aigateway_models_available`, `aigateway_audit_dropped_total`, `aigateway_build_info{version,commit}`,
`aigateway_direct_requests_total{node,model,status}` and `aigateway_direct_seconds_total{node,model}` (requests
nodes served directly, as reported), `aigateway_tickets_issued_total{model}`, `aigateway_budget_alerts_total{scope,threshold}`,
`aigateway_budget_alert_webhooks_total{result}` (`ok` | `failed` | `dropped`), `aigateway_budget_denied_total{scope}`,
`aigateway_tokens_total{node,kind}` (`input` | `output`; tokens as nodes and cloud providers reported them, or as the hub
[estimated](LLM.md#tool-calls) them when there is no report or the run ended midway; a provider's `node` is
`provider:<name>`) and `aigateway_tokens_estimated_total{node,kind}` (the estimated part of it).

## Budgets, teams and alerts

Everything here is optional. What to use depends on what you want to cap:

- **How much a key or a team may ask:** `ratePerMinute`, `tpmLimit` (tokens per minute) and, per key, `dailyQuota`. They
  work on every hub.
- **How many credits it may spend:** `maxBudget`. It counts only the credits of priced requests, so without
  [credits](#credits) it never stops anything. Calls to a cloud provider (`openai.providers`) are never counted in it:
  cap those with the three limits above, and with a spending limit at the provider.

**Per-key spend cap.** `maxBudget` (credits) and `budgetPeriod` (`none` | `daily` | `weekly` | `monthly`) on a key.
Spend is never a counter: it is derived from the ledger's holds as *captured + still reserved by open holds*, over
holds created in the current window. Windows are UTC-aligned (day 00:00 UTC, week Monday 00:00 UTC, month the 1st
00:00 UTC; `none` = the key's whole life), so they reset without a cron job. Admission reserves the worst case
against the remaining budget, inside the same ledger transaction as the hold: a relay run reserves its quote, so
concurrent relay calls cannot overshoot (direct tickets are for the owner's own devices only and free; a priced
ticket an older hub issued is held as price × uses). Free runs (the
owner's own nodes) cost nothing and are never refused by a budget.

**Teams.** A team belongs to one owner: `name`, optional `maxBudget` + `budgetPeriod`, `ratePerMinute`,
`tpmLimit` and `models` (allow-list of globs; empty = no restriction). A key belongs to at most one team of its own
owner. Effective model access is key scopes ∩ team models (others answer 404 `model_not_found`, as for scopes);
both the key's and the team's caps and limits apply. A hold is attributed to the key's team when it is placed, so a
key that changes team later does not move past spend. Team rate limits share one sliding minute across the team's
keys, and reserved direct-ticket uses count against it as they do for the key. The number of a deleted team is never
given to a new one.

**Token limits.** Nodes may report `usage: {input_tokens, output_tokens}` per run (and per direct use),
see [NODE_PROTOCOL.md](NODE_PROTOCOL.md). The hub puts it in the answer (`usage` with `total_tokens` on native runs,
`usage.prompt_tokens`/`total_tokens` on `/openai/v1/embeddings`, `usage.prompt_tokens`/`completion_tokens`/`total_tokens` on `/openai/v1/chat/completions`) and counts it against optional `tpmLimit` on keys
and teams in a sliding minute: a request is refused while the last minute's tokens are already at or over the
limit (one large answer may overshoot once). Runs without usage (vision models) count nothing.

*Trust model:* usage is the node's own report and is not covered by the buyer's signed use receipt, and the
node may belong to another owner (a seller). So one report counts at most `tokens.maxPerRequest` tokens (default
32768), and a report from **another owner's** node at most a quarter of the smallest token limit that applies to
the buyer (key or team): a dishonest seller cannot fill a buyer's or a team's window with one answer, and every
counted report is a request the buyer really made (a relayed run, or a direct use with a valid receipt; unverified
direct uses count no tokens). Reports from the buyer's own nodes count in full up to the per-request cap. The
answer still shows the node's report as sent. Usage never changes what a request costs in credits.

**Errors.** A cap that cannot cover the call: **402 `budget_exceeded`** (like `insufficient_credits`; the message
names the key or team cap, what was spent or reserved, and for periodic budgets the reset time, also sent as
`Retry-After` in seconds). A token limit: **429 `token_rate_limited`** with `Retry-After`. A team's request rate
limit: 429 `rate_limited`.

**Alerts.** Per owner: `thresholds` (percent, default 50/80/100), optional `webhookUrl` with `format` `json` or
`slack` (Slack incoming-webhook `{"text": …}`), `enabled`. Each threshold fires at most once per key or team and
budget window (claimed in the database, so restarts never repeat one). Checks run on a background worker after
every reservation (and budget refusal) and never block a request; a fired alert writes an audit entry
(`source: "budget-alert"`, method `ALERT`, never counted as usage), increments
`aigateway_budget_alerts_total{scope,threshold}`, and posts the webhook asynchronously (5 s timeout per attempt,
3 attempts with doubling back-off on transport errors, 429 and 5xx; at most 4 deliveries in flight). Webhook URLs
must be `https` and resolve only to public addresses (no loopback, private, link-local, CGNAT or reserved ranges,
no `localhost`/`.local`/`.internal`/single-label names, no credentials); the delivery client re-checks every
address at connect time (DNS rebinding) and never follows redirects. `alerts.allowPrivateWebhooks` (development
only) lifts these checks. The full URL (Slack webhook paths are secrets) is only stored: API answers show it as
`scheme://host/…`, delivery logs name the host and the underlying error only, and it never appears in audit
entries or metric labels.

| Method | Path | Notes |
|---|---|---|
| POST | `/v1/admin/keys`, `/v1/admin/owners/{id}/keys` | also take `maxBudget`, `budgetPeriod`, `tpmLimit`, `team` (a team of the key's owner) |
| GET, PUT | `/v1/admin/keys/{id}/limits` | `{"team"?, "maxBudget"?, "clearMaxBudget"?, "budgetPeriod"?, "tpmLimit"?}` (`team: 0` leaves the team) → `{"limits","budget","teamBudget","tokensLastMinute"}` |
| GET, POST | `/v1/admin/owners/{id}/teams` | list / create `{"name","maxBudget"?,"budgetPeriod"?,"ratePerMinute"?,"tpmLimit"?,"models"?}` → 201 (409 if the name is taken for this owner) |
| GET, PATCH, DELETE | `/v1/admin/owners/{id}/teams/{team}` | `PATCH` takes the create fields (+ `clearMaxBudget`); `DELETE` removes the team from its keys |
| PUT, DELETE | `/v1/admin/owners/{id}/teams/{team}/keys/{key}` | assign / remove a key of the same owner |
| GET | `/v1/admin/owners/{id}/budget?period=` | `{"keys":[…],"teams":[…]}`: per client key and team `{"scope","id","name","team","maxBudget","budgetPeriod","spent","remaining","percent","windowStart","resetAt"}` in its own window (or in the current `period` window) |
| GET, PUT | `/v1/admin/owners/{id}/alerts` | `{"thresholds"?, "webhookUrl"?, "format"?, "enabled"?}` (`webhookUrl: ""` removes it) |
| GET | `/v1/teams`, `/v1/budget?period=` | client keys: their own owner's teams and spend report (`?owner=` only for the admin key) |

Teams and keys are always looked up under the owner in the path: another owner's team or key answers 404 exactly
like a missing one, cannot be assigned, and never appears in another owner's lists or reports. The dashboard's
**Keys** page shows each key's owner, team, spend / cap (with the team's) and token limit.

| | LiteLLM proxy | This hub |
|---|---|---|
| Unit of spend | USD from per-token model prices | credits of priced requests; calls to cloud providers are not counted |
| Spend source | `spend` counters on keys/teams/users updated after each call | derived from the ledger's holds (captured + open reservations); no mutable counter |
| Over-spend under concurrency | possible (checked before the call, counted after) | not possible: worst case reserved atomically with the budget check |
| `max_budget` + `budget_duration` | keys, teams, users, end-users; reset by a scheduled job | keys and teams; UTC-aligned daily/weekly/monthly windows, no job |
| Teams | team budgets, model lists, rpm/tpm, members | per owner: budget, model allow-list (∩ key scopes), rpm, tpm; one team per key |
| rpm / tpm limits | per key / team / user | rpm per key and team, tpm per key and team (tokens reported by nodes) |
| Budget alerts | Slack / email / webhook alerting | per-owner thresholds, `json` or Slack webhook, once per window, audited, Prometheus counter |
| Per-token pricing | yes | no |
| Users / end-users / orgs | yes | owners play the role of orgs; no user or end-user budgets |

## Events and webhooks

The hub records what happens to accounts, devices, quotas and usage as **events**: small JSON documents with ids,
counts and timestamps. Every event goes to a durable outbox in the database first. From there the hub pushes it to
one signed **webhook** (when `events.webhook.url` is set), and the operator can read the same outbox with the
**pull feed** `GET /v1/admin/events` to reconcile, for example after the receiver was down for longer than the
retries last. Without a webhook, events are still recorded for the pull feed. Events are kept for
`events.retentionDays` (30) and then pruned, delivered or not; when a webhook is configured later, events still
in the outbox that were never sent are delivered then. How a service uses them: [OPERATOR-API.md](OPERATOR-API.md#events).

### Event types

| Type | When | `data` |
|---|---|---|
| `usage.daily` | once per owner and UTC day, 15 minutes after the day ends (late direct-use reports); owners without requests that day get none | `day`, `requests`, `errors`, `relayed` (requests through the hub: relayed runs and refused requests), `routes`, `tickets`, `direct`, `directErrors`, `bytesIn`, `bytesOut` (request and response bodies through the hub), `directBytesIn`, `directBytesOut` (as nodes report them), `nodes` (the owner's paired nodes) |
| `account.created` | a person registered an account | `account` (the account id), `invite` (the id of the invite that admitted it, never the code; absent without one) |
| `account.disabled`, `account.enabled` | the operator disabled or enabled it | `account`, `keys` (keys turned off or back on) |
| `account.deleted` | the operator deleted it | `account`, `keys` (keys revoked) |
| `node.paired` | a node key became usable: pairing without approval, an approved pending node, a device-flow pairing, a node key the admin created | `node` (the node's key id), `nodes` (the owner's paired nodes now) |
| `node.removed` | a paired node's key was revoked (by the admin, by its owner, or with its account) | `node`, `nodes` |
| `quota.reached` | a request was refused by a daily quota (`cap: "dailyQuota"`, `scope` `key` or `account`), a budget (`cap: "budget"`, `scope` `key` or `team`), the account's monthly relayed bytes (`cap: "monthlyBytes"`, once per month) or its requests in flight (`cap: "maxInFlight"`, once per hour); once per cap and window | `cap`, `scope`, `id` (the key, owner or team id), `limit` (requests, credits for a budget, bytes, requests in flight), `resetsAt` (not for `maxInFlight`) |
| `provision.requested`, `provision.closed`, `provision.optin`, `provision.withdrawn` | a provision request was created, closed (by its requester or the group's owner, or expired) or a device was opted in or withdrawn ([PROVISION.md](PROVISION.md); only with `groups.provision`) | `request`, `group`, `node` (opt-ins: the node's key id), `reason` (closed: `closed`, `expired` or `revoked`; withdrawn: `withdrawn`, `closed`, `expired`, `revoked`, `left-group` or `device-removed`) |

Every event has the same envelope; `owner` is the owner id (as in `/v1/admin/accounts` and `/v1/admin/owners`):

```json
{"id":"evt_5b1f0c9a2e7d4c3b8a6f1e0d9c8b7a65","type":"usage.daily","timestamp":"2026-11-21T00:15:04Z","owner":2,
 "data":{"day":"2026-11-20","requests":412,"errors":3,"relayed":380,"routes":12,"tickets":30,"direct":20,
         "directErrors":0,"bytesIn":5242880,"bytesOut":901120,"directBytesIn":409600,"directBytesOut":40960,"nodes":2}}
```

```json
{"id":"evt_0e4a…","type":"quota.reached","timestamp":"2026-11-21T17:02:11Z","owner":2,
 "data":{"cap":"dailyQuota","scope":"account","id":2,"limit":10000,"resetsAt":"2026-11-22T00:00:00Z"}}
```

**What events never carry:** request or response content, prompts, model inputs or outputs, IP addresses, e-mail
addresses, handles or display names, key or node names, URLs, secrets. Join the ids with the admin API
(`/v1/admin/accounts`, `/v1/admin/keys`) when a name is needed.

**Delivery guarantees.** At least once: an event can arrive more than once (a retry after a lost answer, a replay
after a restart). Its `id` never changes (the `Webhook-Id` header carries it), so receivers deduplicate by id.
`usage.daily` and `quota.reached` ids derive from their owner, day or window, so even a repeated computation
yields the same id. **Ordering is not guaranteed**: deliveries run in parallel and retries come later; order by
`timestamp` (or the feed's `seq`) when it matters. `usage.daily` holds the counts at the time it is computed;
`GET /v1/admin/usage` stays the reference.

### Webhook

```yaml
events:
  webhook:
    url: https://receiver.example.com/hub-events
    secretFile: /run/secrets/events_webhook   # e.g. echo "whsec_$(openssl rand -base64 32)" > events_webhook
  retentionDays: 30
```

Delivery follows the [Standard Webhooks](https://www.standardwebhooks.com/) scheme, so its libraries verify it:
a `POST` with the event as the body (`Content-Type: application/json`) and

| Header | Value |
|---|---|
| `Webhook-Id` | the event id (the same on every attempt) |
| `Webhook-Timestamp` | Unix seconds of this attempt |
| `Webhook-Signature` | `v1,<base64 HMAC-SHA256 over "<id>.<timestamp>.<body>">` (receivers should accept a space-separated list) |

The key is the secret file's content: `whsec_<base64>` as in Standard Webhooks (the decoded bytes are the key), or
plain text (the bytes as they are); 24 bytes at least. The URL must be `https` with a public address: it is checked
before every attempt and again at connect time (DNS rebinding), and redirects are not followed. `http` and
private or loopback hosts work only with `events.webhook.allowPrivate` (the operator's own receiver on an internal
network; it applies to this URL alone, never to account alert webhooks) or `alerts.allowPrivateWebhooks`
(development: alert webhooks too). Any `2xx` is success. No
answer, `408`, `429` or `5xx` is retried with back-off (30 s, doubling, at most 4 h between attempts, 12 attempts
in about 12 hours); other `4xx` answers are final. Retries are scheduled in the outbox, so a restart continues
them. At most 4 deliveries run at once. The signing secret is never logged; failures log the receiver's host, the
event id and the status.

**Receivers must** recompute the signature over the raw body, compare in constant time, reject a timestamp more
than **5 minutes** away from their clock (the replay window), and deduplicate by `Webhook-Id`. Bodies are small
(at most 16 KiB).

```go
// Verify checks one delivery (secret: the secret file's content).
func Verify(secret string, h http.Header, body []byte) error {
	key := []byte(secret)
	if s, ok := strings.CutPrefix(secret, "whsec_"); ok {
		k, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return err
		}
		key = k
	}
	id, ts := h.Get("Webhook-Id"), h.Get("Webhook-Timestamp")
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(t, 0)).Abs() > 5*time.Minute {
		return errors.New("timestamp outside the 5 minute window")
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(id + "." + ts + "."))
	m.Write(body)
	want := "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil))
	for _, sig := range strings.Fields(h.Get("Webhook-Signature")) {
		if hmac.Equal([]byte(sig), []byte(want)) {
			return nil // then skip it if id was seen before
		}
	}
	return errors.New("bad signature")
}
```

The same check in a shell (`ID`, `TS`, `SIG` from the headers, the body in `body.json`, the secret in `SECRET`):

```bash
now=$(date +%s); [ $((now - TS)) -le 300 ] && [ $((TS - now)) -le 300 ] || { echo "stale"; exit 1; }
key=$(printf %s "${SECRET#whsec_}" | base64 -d | xxd -p | tr -d '\n')   # plain-text secret: printf %s "$SECRET" | xxd -p | tr -d '\n'
want=$({ printf '%s.%s.' "$ID" "$TS"; cat body.json; } | openssl dgst -sha256 -mac HMAC -macopt "hexkey:$key" -binary | base64)
case " $SIG " in *" v1,$want "*) echo verified ;; *) echo "bad signature"; exit 1 ;; esac
```

Test vector (Standard Webhooks): secret `whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw`, id `msg_p5jXN8AQM9LWM0D4loKWxJek`,
timestamp `1614265330`, body `{"test": 2432232314}` → `v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=`.

### Pull feed

`GET /v1/admin/events?after=<cursor>&limit=<1..1000, default 100>&owner=<id>` (admin key, or an
[operator key](#operator-keys) with the scope `events:read`) returns events oldest first with their delivery state, and
`next`, the cursor for the following call (unchanged when nothing is new). Cursors never go back, also after pruning.

```bash
curl -H "Authorization: Bearer $ADMIN" "$HUB/v1/admin/events?after=0&limit=2"
# → {"events":[{"seq":1,"event":{"id":"evt_…","type":"node.paired","timestamp":"…","owner":2,"data":{"node":7,"nodes":1}},
#               "delivery":{"state":"delivered","attempts":1,"lastStatus":204}}, …],"next":"2","more":true}
```

`delivery.state` is `pending` (not yet delivered, or no webhook), `delivered` or `failed` (a final `4xx`, or the
attempts ran out; the event stays in the feed until pruned).

## Hosted mode

`hosted: true` (`AIGW_HOSTED=1`) is a privacy mode for a hub that serves accounts of people who do not run it.
The hub then never sees a payload: it authenticates, routes, counts and relays sealed envelopes
([E2E.md](E2E.md)). A request it could only serve by reading the body is refused, never relayed in clear.

| What | Hosted mode | Refusal |
|---|---|---|
| `POST /v1/models/{id}/run` with a plaintext body (images, text, chat) | off | 412 `sealing_required`, with a pointer to `GET /v1/sealing/keys` and the clients that seal |
| `POST /v1/models/{id}/run` with `Content-Type: application/aigw-sealed` | on (chat models too: a sealed OpenAI chat body, answered in one piece, [E2E.md](E2E.md) §6) | |
| `POST /v1/embed` (plaintext only) | off | 412 `sealing_required` |
| `/openai/v1/*` (chat, embeddings, responses, models) | off | 412 `sealing_required` (OpenAI error shape): apps use [`kinherd proxy`](PROXY.md) on their own computer |
| `/anthropic/v1/*` (messages, count_tokens, models) | off | 412 `sealing_required` (Anthropic error shape) |
| Upstream providers (`openai.providers`) | off for every key | 412; `allowAccounts: true` is refused at startup |
| `POST /v1/route` and direct tickets | on: the body goes from the client to the node, never through the hub; tickets only for the account's own devices (group-shared and other accounts' devices go through the relay, in every market mode) | the `relay` candidate carries `"sealedOnly": true` |
| Trusted groups (shared devices) | on, sealed only (same relay path) | 412 for plaintext |
| Any relayed body | `runOn`, which every relay passes, refuses plaintext again, so no route can bypass the check | 412 |
| LAN listener, `lan.urls`, mDNS | off | startup refuses `lan.listen` other than `off`, `lan.urls`, `lan.mdns`; the LAN handler answers 404 |
| Credits | optional, and only with one price table ([CREDITS.md](CREDITS.md)): sealed requests only, on this hub; plaintext never reaches another account's device | startup refuses `market.enabled` without `market.priceTable` |
| `audit.jsonl` | off | startup refuses `audit.jsonlPath` |
| Client IPs | stored as the /24 (IPv4) or /48 (IPv6) network in the audit log, account events, sessions, device requests, the waitlist and log lines | |
| LAN client detection | off: a request is never "client on the owner's LAN", whatever its address (a private address only means a path around the public front), so local-only keys are served on no path and the indicator never shows `hub-lan` | |
| Retention | audit 14 days, daily usage 396 days, account events 365 days (defaults; `audit.retentionDays` 1..90, the others not 0); ended sign-ins and codes 30 days, as on every hub ([ACCOUNTS.md](ACCOUNTS.md#sessions-and-csrf)) | startup refuses keep-forever |

The dashboard overview shows "Hosted mode" and this list. Hosted mode changes defaults only: settings in the file or
the environment still win, within the refusals above.

### Per-account caps

Set per account with `PUT /v1/admin/accounts/{id}/limits` or on the dashboard's *Accounts* page, on any hub
(hosted or not); 0 = no cap. Both count all of an account's client keys together.

| Cap | Counts | Refusal |
|---|---|---|
| `monthlyBytes` | request plus response bytes the hub relayed for the account in the UTC calendar month (the `bytesIn`/`bytesOut` of usage; direct calls do not count) | 429 `quota_exceeded`, `Retry-After` until the 1st 00:00 UTC; `quota.reached` once per month |
| `maxInFlight` | the account's requests running at once (streams count until they end) | 429 `busy`, `Retry-After: 1`; `quota.reached` once per hour |

Timing: the bytes cap is checked when a request is admitted, against the bytes of requests that have finished, so
requests already running finish and may overshoot the cap by their own size; after a restart the count is read
back from daily usage. The in-flight cap is exact (counted before the request runs, released when it ends).

**One connection per node key**: a node key has at most one live WebSocket. A second connection with the same key
replaces the first, which is closed with 4409 (`replaced`): the newest wins, so a device that comes back after a
network change is never locked out by its stale socket.

## Configuration reference

YAML file (`-config` or `AIGW_CONFIG`), then environment overrides. Unknown keys are rejected, and all problems
are reported at once. An `AIGW_` or `KINHERD_` variable that nothing uses gets a warning in the log. The annotated file with every option and its default is
[`server/config.example.yaml`](../server/config.example.yaml).

### Upgrade note: DEV key off

`trust.devKey` (`AIGW_TRUST_DEV_KEY`) is **off by default**, for every hub; early versions had it on. New installs
trust only the keys in `trust.publisherKeys` / `AIGW_PUBLISHER_KEYS`: your own publisher key, and the project's
release key `9f0a19140a5e6b4f` if you install official releases and recipes ([RELEASE-KEYS.md](RELEASE-KEYS.md)).
A self-hosted hub that relies on the DEV key `9f5f41fe560113f7` (DEV-signed packages, recipes or releases it
stores, nodes paired with only that keyId) and did not set the variable keeps working only with
**`AIGW_TRUST_DEV_KEY=true`** (or `trust.devKey: true`). Without it the hub refuses DEV-signed uploads, offers no
DEV keyId to new pairings, and leaves it out of the keys `GET /install.sh` templates. The dashboard labels the
DEV key wherever it lists trusted keys and shows a warning on the overview while it is trusted. To leave the DEV
key for good, follow [RECIPES.md](RECIPES.md), *Moving to a production publisher key*. The embedded seed recipes
are verified against the seed keys whatever this setting says.

### Options

| Key | Env | Default | Meaning |
|---|---|---|---|
| `name` | `AIGW_NAME` | `aigateway-hub` | `[A-Za-z0-9._-]{1,64}`; `via` / `servedBy`, `welcome.hub` |
| `listen` | `AIGW_LISTEN` | `:8080` | public listener |
| `tls.cert`, `tls.key` | `AIGW_TLS_CERT`, `AIGW_TLS_KEY` | none | HTTPS on `listen` (direct use without a proxy) |
| `lan.listen` | `AIGW_LAN_LISTEN` | auto (hosted: off) | auto: `:8443`, else the remembered/next free port, bound to the detected LAN addresses only; `off`; or a fixed `host:port` (bound as given, no fallback). TLS only; serves `/healthz`, `/livez`, `/readyz`, pairing and node-key paths (no dashboard or client API); refuses non-private peers. It also serves `/install.sh`, `/downloads` and `/updates` from the release store |
| `lan.cert`, `lan.key` | `AIGW_LAN_TLS_CERT`, `AIGW_LAN_TLS_KEY` | self-signed in `<dataDir>/lan-tls/` | the LAN listener's certificate |
| `lan.hostAddrs` | `AIGW_HOST_ADDRS` (comma/space list) | none | addresses or names (optional `:port`) to advertise first: for a bridge/overlay container that cannot see the host's interfaces (a Swarm deployment fills it from the host) |
| `lan.allInterfaces` | `AIGW_LAN_ALL_INTERFACES` | false | by default only the addresses of the interface with the default route are detected and advertised (`server -lan-addrs` prints them; `-lan-all` for every interface): a host in two VLANs is usually reachable from other subnets only on that one (asymmetric routing) |
| `lan.advertise` | `AIGW_LAN_ADVERTISE` (CIDR list) | none | allow list for the advertised LAN endpoints, e.g. `192.168.1.0/24`; endpoints given by host name are kept |
| `lan.hostName` | `AIGW_HOST_NAME` | none | the container host's name (Swarm: `{{.Node.Hostname}}`), resolved best effort when `hostAddrs` is empty |
| `lan.urls` | `AIGW_LAN_URLS` (comma list) | detected | replaces the detected list in welcomes (`lan`), at most 4; `wss://` only (`ws://`/`http://` are refused); path defaults to `/v1/nodes/connect` |
| `lan.mdns` | `AIGW_MDNS` (`on`/`off`) | on (hosted: off) | announce the hub on the LAN as `_aigw._tcp` (TXT: name, certificate SHA-256, public URL, ports, version; no secrets) |
| `lan.certSha256` | `AIGW_LAN_CERT_SHA256` | the LAN certificate's, else `tls.cert`'s | pin advertised with the URLs (set it when another TLS proxy serves them; empty with neither = nodes use system trust) |
| `dataDir` | `AIGW_DATA_DIR` | `./data` (`/data` in the image) | database and generated pepper |
| `dbPath` | `AIGW_DB_PATH` | `<dataDir>/hub.db` | |
| `adminKey` | `AIGW_ADMIN_KEY`, `AIGW_ADMIN_KEY_FILE` | none (admin disabled) | ≥ 32 characters. A `_FILE` that is missing, empty or cannot be read gives no key: the hub starts without the admin API and dashboard (or with the key of the config file), and a warning at the start names the file and the reason |
| `admin.allowFrom` | `AIGW_ADMIN_ALLOW_FROM` (comma list) | none (anywhere) | IPs/CIDRs the admin key, operator keys and the dashboard work from ([Keys](#keys)) |
| `operatorKeys[]` | `AIGW_OPERATOR_KEYS` (`<name>=<scope>[+<scope>…]@<keyfile>`, comma list) | none | `{name, keyFile, scopes}`: keys for part of the admin API ([Operator keys](#operator-keys)) |
| `keyPepper` | `AIGW_KEY_PEPPER`, `AIGW_KEY_PEPPER_FILE` | a new hub generates one into `<dataDir>/pepper` when neither is set | HMAC pepper for key hashes. A damaged `<dataDir>/pepper` stops the start, and so does a missing one when the database holds keys ([Backup and restore](#backup-and-restore)). A `_FILE` that cannot be read, or is empty, stops the start (before this check, an unreadable `_FILE` made the hub hash keys with the pepper from the config file or `<dataDir>/pepper`: if your hub has run like that, compare that pepper with the `_FILE` content before you fix the file, because a different pepper makes every key and node token stop matching) |
| `brandName` | `AIGW_BRAND_NAME` | `Kinherd` | product name in the account pages' header, heading and footer, and the admin header (a service built on the hub sets its own) |
| `publicBase` | `PUBLIC_BASE`, `AIGW_PUBLIC_BASE` | from the request | public URL shown in the dashboard (`https://hub.example.com`) |
| `metricsAddr` | `METRICS_ADDR`, `AIGW_METRICS_ADDR` | none | separate unauthenticated `/metrics` listener |
| `trustedProxies` | `AIGW_TRUSTED_PROXIES` (comma list) | none | IPs/CIDRs whose `X-Forwarded-*` are believed |
| `trustCFConnectingIP` | `AIGW_TRUST_CF_CONNECTING_IP` | `false` | see *Reverse proxy* |
| `cloudflarePrefixes` | `AIGW_CLOUDFLARE_PREFIXES` | Cloudflare's ranges | |
| `maxBodyMB` | `AIGW_MAX_BODY_MB` | 10 | 1–100; JSON bodies (base64 images) count too |
| `defaultRatePerMinute` | `AIGW_DEFAULT_RATE_PER_MINUTE` | 120 | for keys with `ratePerMinute: 0` that belong to no account; an account's key has the account's `ratePerMin` |
| `defaultEmbeddingModel` | `AIGW_DEFAULT_EMBEDDING_MODEL` | first image-embedding model | `/v1/embed` |
| `seedPath` | `AIGW_SEED_PATH` | embedded | registry seed |
| `timeouts.readHeaderSec` / `readSec` / `writeSec` / `idleSec` | | 10 / 60 / 95 / 120 | HTTP server; `writeSec` < 100 for Cloudflare (WebSockets and runs have their own limits: a run's time starts after the upload, and the hub still answers up to 2 minutes later when a large body is on its way to a node with a slow link) |
| `timeouts.requestSec` | `AIGW_REQUEST_TIMEOUT_SEC` | 60 | one inference incl. routing; must be < `writeSec` |
| `timeouts.shutdownSec` | | 25 | how long running requests may finish after SIGTERM; the hub then needs up to about 3 s more, so give its container at least 3 s more to stop |
| `nodes.maxInFlight` | `AIGW_NODE_MAX_INFLIGHT` | 2 | per node |
| `nodes.heartbeatSec` / `pingSec` / `offlineSec` | | 30 / 20 / 90 | |
| `nodes.maxNodes` | `AIGW_NODES_MAX` | 64 | nodes connected at once, all accounts together. At the cap the log says `node refused: the hub is at its cap of connected nodes` with the node's name; the node tries again, so the line repeats |
| `nodes.allowHTTPSNodes` | `AIGW_ALLOW_HTTPS_NODES` | true | accept `POST /v1/nodes/register` |
| `nodes.revalidateSec` | | 60 | re-check live node sessions' keys |
| `audit.jsonlPath` | `AIGW_AUDIT_JSONL` | none | also append audit entries as JSON lines |
| `audit.retentionDays` | `AIGW_AUDIT_RETENTION_DAYS` | 30 (hosted: 14) | 0 = keep; hosted: 1..90 |
| `audit.usageDays` | `AIGW_USAGE_RETENTION_DAYS` | 0 = keep (hosted: 396) | daily usage rows older than this are pruned |
| `audit.accountEventsDays` | `AIGW_ACCOUNT_EVENTS_RETENTION_DAYS` | 0 = keep (hosted: 365) | account events older than this are pruned |
| `hosted` | `AIGW_HOSTED` | false | [hosted mode](#hosted-mode): sealed relay only, no plaintext OpenAI/Anthropic APIs, no LAN listener or mDNS, truncated IPs, short retention |
| `log.level` | `AIGW_LOG_LEVEL` | `info` | JSON logs on stdout |
| `admin.cookieSecure` | `AIGW_COOKIE_SECURE` | true | false: no cookie is `Secure`, for plain http on another host than this machine |
| `admin.sessionHours` | | 12 | |
| `accounts.enabled` | `AIGW_ACCOUNTS` | true | self-service accounts at `/account` ([ACCOUNTS.md](ACCOUNTS.md)); passkeys need `publicBase` with a domain |
| `accounts.registration` | `AIGW_ACCOUNTS_REGISTRATION` | invite | `invite`, `open` or `closed`; the operator's choice in the dashboard wins |
| `accounts.maxAccounts` | `AIGW_ACCOUNTS_MAX` | 50 | account cap; the operator's choice (dashboard or `PUT /v1/admin/accounts/policy`) wins |
| `accounts.rpID` | `AIGW_ACCOUNTS_RP_ID` | host of `publicBase` | passkey relying party ID: the host of `publicBase` or a registrable parent of it (`example.com` for `https://ai.example.com`; a public suffix such as `co.uk` is refused at startup). Passkeys are bound to it, so set it before people register |
| `accounts.extraOrigins` | | | further https origins allowed for passkey ceremonies (they must be within `accounts.rpID`) |
| `accounts.signupURL` | `AIGW_ACCOUNTS_SIGNUP_URL` | | https page where someone without an invite gets one; the sign-in and register pages link to it (a hosted service sets its public sign-up page) |
| `accounts.footerLinks` | `AIGW_ACCOUNTS_FOOTER_LINKS` (`Label=https://…,Label=https://…`) | | at most 6 operator links (label 1-40 characters, https URL) in the footer of every account page, sign-in included: the service's home, privacy and terms pages |
| `accounts.defaults` | | 10 keys, 10 nodes, 60/min, 10000/day | limits of a new account |
| `public.origins` | `AIGW_PUBLIC_ORIGINS` (comma list) | none | CORS allow-list for `/public/v1` |
| `public.registryPerMinute` | `AIGW_PUBLIC_REGISTRY_PER_MINUTE` | 60 | per IP; for this limit, the waitlist, the estimate and release downloads an IPv6 /64 counts as one address |
| `public.waitlistPerHour` | `AIGW_WAITLIST_PER_HOUR` | 5 | per IP |
| `public.estimatePerMinute` | `AIGW_ESTIMATE_PER_MINUTE` | 10 | `POST /v1/estimate` per IP |
| `public.registryMinOwners` | `AIGW_REGISTRY_MIN_OWNERS` | 5 | k of the public benchmark registry: distinct registry-trusted owners per device class × model × backend (the operator counts once; others only when flagged on `/admin/registry`, ≥ 14 days old, with node keys active ≥ 7 days); exact figures from 2k; 2..1000 |
| `public.probeMinNodes`, `public.probeMinOwners`, `public.probeMaxAgeDays` | | 3, 2, 90 | k-anonymity of the probe aggregate: nodes and distinct owners per device class, and the age of the probes counted |
| `public.waitlistEnabled` | `AIGW_WAITLIST_ENABLED` | true | false closes the waitlist: `POST /public/v1/waitlist` answers `410 gone` "the waitlist is closed"; stored entries and the dashboard's views of them stay |
| `web.siteDir` | `AIGW_SITE_DIR` | empty (off) | read-only directory with the built product website (`website/dist`), served at `/` for every path no hub route claims ([Website on the hub](#website-on-the-hub)); missing, or without `index.html`: off |
| `web.siteOnlyHosts` | `AIGW_SITE_ONLY_HOSTS` (comma list) | none | host names (no port) that get only the website and the public endpoints a site may call (`/public/v1/waitlist`, `estimate`, `registry`, `market`, `/public/registry`, `/public/market`); the API, node connections, `/admin`, `/account`, downloads and health answer the site's 404 page there. Defence in depth next to a proxy rule; a site file never shadows a hub route on these hosts |
| `packages.dir` | `AIGW_PACKAGES_DIR` | `<dataDir>/packages` | model package store |
| `packages.maxUploadMB` | `AIGW_PACKAGES_MAX_UPLOAD_MB` | 4096 | per file |
| `groups.enabled` | `AIGW_GROUPS` | `true` | trusted groups ([GROUPS.md](GROUPS.md)): accounts share devices with family and friends |
| `groups.provision` | `AIGW_GROUPS_PROVISION` | `false` | provision requests: a group's owner asks members to run a signed recipe ([PROVISION.md](PROVISION.md)) |
| `releases.dir` | `AIGW_RELEASES_DIR` | `<dataDir>/releases` | release store behind `/install.sh`, `/downloads` and `/updates` ([UPDATES.md](UPDATES.md)) |
| `releases.maxFileMB` | `AIGW_RELEASES_MAX_FILE_MB` | `1024` | per file of a release upload (1–65536) |
| `releases.maxTotalMB` | `AIGW_RELEASES_MAX_TOTAL_MB` | `4096` | per release upload (1–262144) |
| `releases.downloadsPer10Min` | | `120` | per client IP: `/downloads` and `/install.sh` (1–1000000) |
| `releases.manifestPer10Min` | | `120` | per client IP: `/updates/manifest.json` (1–1000000) |
| `sealing.ratePerSec` | `AIGW_SEALING_RATE_PER_SEC` | `30` | sealed requests per key and second (1–100000); each fills a slot in the node's replay cache for 10 min ([E2E.md](E2E.md)) |
| `sealing.nodeRatePerSec` | `AIGW_SEALING_NODE_RATE_PER_SEC` | `80` | sealed requests per node and second, all keys together (1–100000) |
| `trust.publisherKeys` | `AIGW_PUBLISHER_KEYS` (comma list) | none | base64 Ed25519 keys accepted on recipes and manifests |
| `trust.devKey` | `AIGW_TRUST_DEV_KEY` | `false` | also trust the repository's DEV publisher key `9f5f41fe560113f7` (development only; the dashboard labels it and warns while it is on). Off by default: a hub that relies on DEV-signed content sets it to `true` explicitly ([upgrade note](#upgrade-note-dev-key-off)) |
| `requireNodeApproval` | `AIGW_REQUIRE_NODE_APPROVAL` | `true` | paired nodes start pending |
| `direct.enabled` | `AIGW_DIRECT_ENABLED` | `true` | `POST /v1/route` issues direct-connection tickets ([DIRECT.md](DIRECT.md)) |
| `direct.maxNodes` | `AIGW_DIRECT_MAX_NODES` | `3` | direct nodes per route answer (1–16) |
| `direct.allowCrossSite` | `AIGW_DIRECT_ALLOW_CROSS_SITE` | `false` | offer subnet matches to clients whose public IP differs from the node's |
| `direct.ticketUses` | `AIGW_DIRECT_TICKET_USES` | `100` | requests one ticket is good for within its 60 s (1–1000; lowered per ticket to the key's rate/quota headroom) |
| `market.enabled` | `AIGW_MARKETPLACE` (`on` \| `off`) | `false` (off) | the optional [credits](#credits) module: accounts use each other's devices. Off: relay, `/v1/route` (relay and direct candidates) and the OpenAI-compatible API only ever use the nodes of the calling key's owner and the ones shared with it in a group; `/public/v1/market`, `/v1/earnings` and the [credits routes](CREDITS.md) answer 403 `market_disabled`; own listings stay readable and editable (a paused model stays paused) but are not offered to others. On: keys with `reach: market` (per key, default `own`) may also use other owners' enabled market listings. The admin key is never limited. Credits and the ledger are kept either way |
| `market.feePercent` | `AIGW_MARKET_FEE_PERCENT` | `15` | platform fee on every sale; the admin can change it at runtime (`PUT /v1/admin/market`), which wins |
| `market.minPrice` / `market.maxPrice` | `AIGW_MARKET_MIN_PRICE` / `AIGW_MARKET_MAX_PRICE` | `0.0001` / `1` | platform price range per request, credits (a market listing must be ≥ min; every price ≤ max); in credits mode the range of the table and of what an owner may ask for a small request |
| `market.modelLimits` | | none | per model id `{min, max}` overrides; the same number twice fixes the model's price |
| `market.creditsPerSecond` | | `0.01` | suggested price of the mode without a price table: credits per second of device time at class factor 1 |
| `market.classFactors` | | `{npu: 0.6, gpu: 1.0, cpu: 1.5}` | device class cost factors |
| `market.watts` | | `{npu: 2, gpu: 5, cpu: 4}` | power draw while serving, for the energy part |
| `market.eurPerKWh` | `AIGW_MARKET_EUR_PER_KWH` | `0.25` | electricity price |
| `market.creditsPerEuro` | | `100` | converts the energy cost to credits (1 credit ≈ €0.01) |
| `market.priceTable`, `market.earnPendingHours`, `market.earnPendingYoungDays`, `market.youngAccountDays`, `market.maxEarnPerDay`, `market.pairSharePercent`, `market.nodeInFlight`, `market.requireSealAlias`, `market.perBuyerKeys`, `market.requirePerBuyerKeys`, `market.perBuyerCache`, `market.perBuyerTimeoutMs`, `market.requirePackageDigest` | `AIGW_MARKET_PRICE_TABLE`, `AIGW_MARKET_EARN_PENDING_HOURS`, … | off / `0` | credits mode: suggested prices from the pushed table, pending earnings, earn caps and the per-node in-flight cap; seller privacy: seal aliases and per-buyer keys (off by default; cache 1024, timeout 3000 ms); only devices that name their signed package (off) ([CREDITS.md](CREDITS.md), "Configuration", [E2E.md](E2E.md) §3); `market.priceTable` is required for the market in hosted mode |
| `market.holdGraceSeconds` | `AIGW_MARKET_HOLD_GRACE_SECONDS` | `120` | the unused rest of a direct-ticket hold is refunded this long after the ticket expires (30 s – 48 h; replaces `holdGraceHours`); later usage reports are charged afresh only if verified and covered |
| `tokens.maxPerRequest` | `AIGW_TOKENS_MAX_PER_REQUEST` | `32768` | most tokens one node usage report counts against token limits (1–100000000) |
| `alerts.allowPrivateWebhooks` | `AIGW_ALERTS_ALLOW_PRIVATE_WEBHOOKS` | `false` | development only: budget alert webhooks and the events webhook may use `http` and private/loopback hosts (SSRF risk in production: any account could aim its alerts at internal services) |
| `events.webhook.url` | `AIGW_EVENTS_WEBHOOK_URL` | none | receiver of signed events ([Events and webhooks](#events-and-webhooks)); `https`, no credentials in the URL; without it events are recorded for the pull feed only |
| `events.webhook.allowPrivate` | `AIGW_EVENTS_WEBHOOK_ALLOW_PRIVATE` | `false` | the events webhook alone may use `http` and a private/loopback host (the operator's receiver on an internal network); account alert webhooks keep the SSRF guard |
| `events.webhook.secretFile` | `AIGW_EVENTS_WEBHOOK_SECRET_FILE` | none | required with `url`: the signing secret, `whsec_<base64>` or plain text, 24 bytes at least |
| `events.retentionDays` | `AIGW_EVENTS_RETENTION_DAYS` | 30 | events older than this are pruned from the outbox and the pull feed (1–3650) |
| `pairing.attemptsPer10Min` | `AIGW_PAIRING_ATTEMPTS_PER_10MIN` | 10 | per IP address; an IPv6 network (/64) counts as one |
| `pairing.maxTTLMin` | | 1440 | |
| `pairing.hubCertSha256` | `AIGW_HUB_CERT_SHA256` | from `tls.cert` | certificate pin in the pairing payload |
| `openai.providers[]` | | none | `{name, baseURL, apiKeyEnv, timeoutSec (300), headers, allowAccounts (false: only the operator's keys)}` |
| `openai.maxTokens` | `AIGW_CHAT_MAX_TOKENS` | 4096 | cap on `max_tokens` / `max_completion_tokens` of a chat request on a node (set when absent). Not for a sealed chat, which the hub cannot read: there only the node's `maxTokens` counts ([LLM.md](LLM.md)) |
| `openai.chatTimeoutSec` | `AIGW_CHAT_TIMEOUT_SEC` | 300 | one chat completion on a node |
| `openai.minChatTokens` | | 16 | least an estimated chat request counts against token limits |
| `openai.models` | | none | alias → `{provider, model}` |

## Security notes

- Every endpoint needs a key except the probes, the login page and `/public/v1`. Keys are checked before the role:
  a node key connects its device, reads what a device needs (packages, recipes, trust and revocation lists, its
  owner's listings and wallet) and reports results ([Keys](#keys)). It cannot ask a model or open `/v1/admin`. Client
  keys cannot connect a node or report results.
- Proxy headers count only from `trustedProxies`; `CF-Connecting-IP` only behind a Cloudflare hop.
- When `publicBase` is https, every response to a request that arrived over https carries
  `Strict-Transport-Security: max-age=31536000`.
- The admin key works on every path; `admin.allowFrom` limits it (and operator keys) to the operator's networks, and
  [operator keys](#operator-keys) give a service only the admin requests it needs.
- Bodies are limited (`maxBodyMB`, 64 KB for registrations, 8 KB for the waitlist) and sniffed. Data-URL images
  are decoded and checked; remote URLs are never fetched (no SSRF). A chat completion or Responses
  request with more than 10,000 top-level fields is refused (400), and so is an embeddings request for a provider.
- The audit log never contains keys or bodies: time, key name, owner, ip, method, path (no query), model, node,
  status, ms, bytes in/out, request id.
- Events carry ids, counts and timestamps only (no content, IPs, e-mail, names or secrets). The events webhook is
  signed (Standard Webhooks, HMAC-SHA256), https to public addresses only, and its secret is read from a file and
  never logged; the pull feed needs the admin key or the scope `events:read`
  ([Events and webhooks](#events-and-webhooks)).
- The waitlist is on by default and stores e-mail addresses with the IP they came from; `AIGW_WAITLIST_ENABLED=false`
  closes it.
- The image runs as uid 65532 on distroless/static (no shell). Compose adds `read_only`, `cap_drop: ALL` and
  `no-new-privileges`.
- HTTPS-registered nodes are pinned (`certSha256`) and called with their per-start callback token.

## Operations

- **Logs:** one JSON line per request (`method,path,status,ms,ip,key,model,node,bytesIn,bytesOut,requestId`),
  plus node connect/disconnect, benchmark ingest and warnings. `X-Request-ID` is accepted (8–64 safe characters)
  or generated, and returned.
- **Backup:** nightly and before every deploy; see [Backup and restore](#backup-and-restore).
- **Shutdown:** after SIGTERM `/readyz` fails and the hub takes no new connections. It lets running requests finish for up
  to `timeouts.shutdownSec` (25 s), then disconnects the nodes (1001) and ends within about 3 s more.
- **Database:** only the hub may change `hub.db` while it runs. It keeps the `listings` table (paused models, prices) in
  memory, so it does not see a change another program makes there until it starts again. Reading is fine.
- **Upgrades:** `stop-first`: about 10 s of downtime; nodes reconnect on their own with backoff.

## Backup and restore

Which part applies to you: the script `server/ops/backup.sh` and the restore commands below are written for the **Docker
Swarm** install (service `ai-gateway_hub`, volume `ai-gateway_ai-gateway-data`). A **Compose** install
([`deploy/`](../deploy/README.md)) can use the same script with the variables listed next, and a **systemd** install
has no script: see [Compose and systemd installs](#backup-compose-systemd).

`server/ops/backup.sh` runs on the Docker host, by a systemd timer or cron, and before every update. It writes
`ai-gateway-{nightly,predeploy}-<UTC yyyymmdd-hhmmss>.tar.gz` (mode 0600). It keeps the newest 3 archives of either
tag (`AIGW_BACKUP_KEEP`), and fewer while the archives plus the package mirror use more than 8 GB
(`AIGW_BACKUP_MAX_GB`); the newest one always stays.

| What | Details |
|---|---|
| Contents | `hub.db` (a `VACUUM INTO` snapshot, `integrity_check` = ok), `audit.jsonl` (only if `AIGW_AUDIT_JSONL` is set), `packages.txt`, `packages-meta/<id>/<version>/{manifest.json,.index.json}`, `MANIFEST.txt` |
| Package blobs | a mirror next to the archives, checked against `.index.json`. Each immutable version is copied once and dropped when no kept archive lists it. With `AIGW_BACKUP_PACKAGES_INLINE=1` the blobs also go into every archive; leave it off when packages hold models (GB each, incompressible) |
| Space | before it writes anything, the run estimates its size (snapshot, new package versions, inline blobs). If less than `AIGW_BACKUP_FLOOR_GB` (default 10) would be left free, it keeps only the newest archive; if that is still not enough, it writes nothing and fails with exit 5. It never deletes the last archive to make room |
| Failures | the `.part` file and the staging directory are removed (also after a signal; leftovers of a killed run go at the next start). The reason goes to `<backups>/.last-failure` and to the journal at priority err, and `AIGW_BACKUP_ALERT_CMD` runs as `bash -c "$CMD" alert <message>` (for example a `curl` to a push service) |
| Growth alarm | an archive more than twice the size of the previous one (over 1 MB) fails the run (exit 6, alert) and prunes nothing, so the last good archive stays. If the growth is meant, re-run with `AIGW_BACKUP_ACCEPT_GROWTH=1` |
| Health | `<backups>/.last-success` holds the epoch of the last good run |
| Off-site | set `AIGW_BACKUP_OFFSITE_CMD`. It runs as `bash -c "$CMD" offsite <archive> <packages-dir>`, must encrypt first (age), and a failure fails the run |

How it works: a throwaway container (alpine, pinned by digest, plus sqlite and jq, built on first use) runs as the
hub's uid 65532 against the live volume and takes the snapshot with `VACUUM INTO`, which is safe while the hub runs.
The script checks `PRAGMA integrity_check` on the snapshot, builds the archive, then extracts `hub.db` from the
finished archive and checks it again. Any failure exits non-zero. The archive holds the credits ledger and the ticket
signing private key, so treat it as a secret.

**Not in the archive:** the admin key and the key **pepper** secrets. Without the pepper, every API key hash in
`hub.db` is useless (all clients and nodes would need new keys), and a swarm secret cannot be read back. Keep both
values in a password manager, created with the commands in [Secrets](#secrets). A pepper the hub made by itself is the
file `<dataDir>/pepper`; the script does not copy it either. Keep a copy of it apart from the archives: after a restore
without it, the hub does not start.

**The pepper file.** The hub makes `<dataDir>/pepper` only when there is none and its database holds no API key or node
token (revoked ones do not count). A file that is there but is empty, shorter than 32 characters, unreadable or not a file
stops the start with an error that names it, and the hub never writes to it. A file that is missing while the database
holds keys stops the start too: `hub.db` was restored without it, or you set the pepper yourself (`AIGW_KEY_PEPPER`,
`AIGW_KEY_PEPPER_FILE`) and it is not set any more. To come back: stop the hub, put your copy back (owned by the hub's
user, mode 600) or set the variable again, start it. When you restore `hub.db` into an empty data directory, put `pepper`
there before the start.

API keys, node tokens and open pairing codes depend on the pepper; passkeys, sessions and recovery codes do not. Without a
copy you have two ways on:

- **Keep this hub**, its accounts and settings: write a new pepper into the file yourself (same owner and mode):
  `openssl rand -hex 32 > <dataDir>/pepper`. The hub starts with it, and every API key and node token has to be made again.
- **Start a new hub**: an empty data directory. The hub makes a new database and a new pepper.

**Restore** (Swarm; on the Docker host; the service and volume names are examples):

```sh
A=ai-gateway-nightly-<stamp>.tar.gz
tar -xzOf "$A" MANIFEST.txt                                  # which image and date it came from
R=$(mktemp -d) && tar -C "$R" -xzf "$A"
docker service scale ai-gateway_hub=0                        # stop the single writer
# Replace the database. Remove the stale -wal/-shm so they cannot be replayed onto the snapshot. Keep the old db
# aside in the volume.
docker run --rm -v ai-gateway_ai-gateway-data:/data -v "$R:/r:ro" alpine:3.24 sh -euc '
  mkdir -p /data/pre-restore && mv /data/hub.db* /data/pre-restore/ 2>/dev/null || true
  cp /r/hub.db /data/hub.db && chown 65532:65532 /data/hub.db && chmod 644 /data/hub.db'
# Packages, only if the store was lost: copy each version in packages.txt back from the mirror.
docker run --rm -v ai-gateway_ai-gateway-data:/data -v "$BACKUPS/packages:/m:ro" -v "$R:/r:ro" alpine:3.24 sh -euc '
  while read -r d; do [ -d "/data/packages/$d" ] || { mkdir -p "/data/packages/$d"; cp -a "/m/$d/." "/data/packages/$d/"; rm -f "/data/packages/$d/.complete"; }; done < /r/packages.txt
  chown -R 65532:65532 /data/packages'
docker service scale ai-gateway_hub=1                        # same secrets, same pepper
curl -fsS http://<hub LAN address>:8080/healthz
```

On a new server, recreate the two secrets first, then deploy the image named in `MANIFEST.txt` (or a newer one)
and restore as above. Run a restore drill now and then into a scratch volume and check that `/admin` lists the keys.

<a id="backup-compose-systemd"></a>
**Compose and systemd installs.** The script reads these variables (from the environment, or from the file named by
`AIGW_BACKUP_CONF`, default `~/.config/ai-gateway/backup.env`): `AIGW_BACKUP_DIR` (default `~/ai-gateway/backups`),
`AIGW_BACKUP_VOLUME` (default `ai-gateway_ai-gateway-data`), `AIGW_BACKUP_SERVICE` (default `ai-gateway_hub`), plus
`AIGW_BACKUP_KEEP`, `AIGW_BACKUP_MAX_GB`, `AIGW_BACKUP_FLOOR_GB`, `AIGW_BACKUP_PACKAGES_INLINE`, `AIGW_BACKUP_ALERT_CMD`,
`AIGW_BACKUP_ACCEPT_GROWTH` and `AIGW_BACKUP_OFFSITE_CMD` described above.

- **Compose** (`deploy/`): the data volume is `aigw_hub-data` (project `aigw`, volume `hub-data`; check with
  `docker volume ls`). Run `AIGW_BACKUP_VOLUME=aigw_hub-data server/ops/backup.sh`. The script finds the hub image and
  `AIGW_AUDIT_JSONL` through `docker service inspect`, which a Compose install does not have: the archive then
  says the image is unknown and **leaves out `audit.jsonl`**, so copy that file yourself if you set it. To restore, stop
  the container (`docker compose stop hub`), replace `hub.db` in the volume as in the Swarm commands (same alpine
  container, volume `aigw_hub-data`, remove the old `-wal` and `-shm` files), and start it again.
- **systemd** (`deploy/systemd/`, no Docker): nothing in `server/ops` applies. The state is `/var/lib/kinherd-hub`
  (`hub.db`, `packages/`, `releases/`, and the audit file if configured). Take a snapshot while the hub runs, as root:
  `sqlite3 /var/lib/kinherd-hub/hub.db "VACUUM INTO '/backups/hub-$(date -u +%Y%m%d).db'"`, then check it with
  `sqlite3 <file> 'PRAGMA integrity_check'` and copy `packages/` and `releases/` with `rsync -a`. To restore, stop the
  service, move `hub.db`, `hub.db-wal` and `hub.db-shm` aside, put the snapshot in place as `hub.db` and start the
  service (systemd sets the owner of the state directory at start). The admin key and a pepper you set are not in the
  state directory: keep them as described in [Secrets](#secrets). If you set none, the hub made `pepper` in that
  directory: keep a copy of it too, and put it back with `hub.db`.

## Code layout

| Path | Role |
|---|---|
| `cmd/server` | the hub binary (`-config`, `-healthcheck`, `-version`) |
| `cmd/fakenode` | stub node for local testing |
| `cmd/kinherd` | operator CLI: keygen, sign, verify, package/recipe push, pair, device add; `proxy` ([PROXY.md](PROXY.md)) |
| `internal/signing` | canonical JSON, Ed25519 publisher keys |
| `internal/recipe` | recipe parsing, validation, matching |
| `internal/packages` | model package store |
| `internal/config` | YAML + env, validation |
| `internal/clientip` | client address behind trusted proxies / Cloudflare |
| `internal/store` | SQLite: keys, owners, listings, ledger and holds, audit + usage writer, registry, seed, waitlist |
| `internal/auth` | key auth, scopes, rate limits, daily quotas |
| `internal/credits` | the unit of the credits module (micro-credits, exact decimals) |
| `internal/market` | the suggested price of a listing (pure) |
| `internal/devclass` | what kind of hardware a model runs on, and the order in which devices are tried (pure) |
| `internal/jsonobj` | strict reading and ordered writing of JSON objects |
| `internal/webhook` | the outgoing side of webhooks (budget alerts, events): checks the address, never connects to a private one unless allowed |
| `internal/apiconv` | Anthropic Messages and OpenAI Responses to and from chat completions (pure) |
| `internal/apierr` | the error codes and their JSON |
| `internal/benchreg` | the public benchmark registry from registry results (pure) |
| `internal/envcompat` | `KINHERD_*` variables onto the `AIGW_*` names |
| `internal/export` | `aigw-export-v1`, the file that moves an account |
| `internal/lan` | LAN addresses, the LAN listener's port, mDNS |
| `internal/releases` | release store and signed update manifest |
| `internal/revocation`, `internal/trustupdate` | signed revocation lists and publisher key changes |
| `sealing`, `ticket` | end-to-end sealing and direct-connection tickets, also for other Go programs |
| `internal/probe` | device probe schema (probeVersion 1) and its sanitiser |
| `internal/compute` | a model's compute metadata (manifest / catalogue `compute`) |
| `internal/estimate` | "what can this device run": verdicts, latency per backend, confidence (pure) |
| `internal/protocol` | node WebSocket message types |
| `internal/nodes` | node manager: WebSocket sessions, HTTPS nodes, routing, failover, revocation |
| `internal/server` | HTTP: native API, OpenAI API, admin API, public API, dashboard, metrics |
| `internal/fakenode` | protocol client with stub models (tests, `cmd/fakenode`) |
| `seed/registry.json` | measured compatibility results and the model catalogue (memory, accelerators, compute) |
| `seed/recipes/*.yaml`, `seed/keys/*.pub` | seed recipes, signed with a seed key: the DEV publisher key (`keys/dev-publisher.pub`) or a release key added next to it (`scripts/sign-seeds.sh`) |
| `Dockerfile`, `docker-compose.yml`, `ops/backup.sh`, `scripts/e2e.sh` | packaging, backup and the end-to-end test |
