# Deploy examples

Generic ways to run the hub on your own server. Pick one. Both keep all state in one place (back it up, see
[docs/SERVER.md](../docs/SERVER.md) "Backup and restore") and expect a TLS-terminating reverse proxy in front of
the API ([docs/SERVER.md](../docs/SERVER.md) "Reverse proxy"). Every setting is described in the "Configuration
reference" there.

| File | What it is |
|---|---|
| [`docker-compose.yml`](docker-compose.yml) | the hub in one container: named volume for `/data`, configuration from `.env`, health check, read-only root, no capabilities, API on `127.0.0.1:8080` only, no LAN listener |
| [`docker-compose.host.yml`](docker-compose.host.yml) | override: host networking, LAN listener and mDNS (recommended for LAN-first node links, Linux) |
| [`docker-compose.lan.yml`](docker-compose.lan.yml) | override: LAN listener on the bridge network, published on the host's LAN address only |
| [`.env.example`](.env.example) | the settings the compose files read; copy to `.env` |
| [`systemd/kinherd-hub.service`](systemd/kinherd-hub.service) | the hub binary as a systemd service, as an unprivileged dynamic user with the usual sandboxing |
| [`systemd/kinherd-hub.env.example`](systemd/kinherd-hub.env.example) | its environment file, `/etc/kinherd-hub/hub.env` |

## Docker Compose

```sh
cd deploy
cp .env.example .env && chmod 600 .env
# set AIGW_ADMIN_KEY and AIGW_KEY_PEPPER (openssl rand -hex 32 each), PUBLIC_BASE and AIGW_TRUSTED_PROXIES
docker compose up -d --build
curl -s localhost:8080/healthz
```

- The image is built from `server/` in this checkout. To run a published image, set `AIGW_IMAGE` (pinned by
  digest) and use `docker compose up -d --no-build`.
- The API (plain http) is published on `127.0.0.1:8080` only, for a reverse proxy on the same machine. A proxy on
  another machine: publish it on the one interface that proxy reaches (`AIGW_HTTP_PUBLISH=<that address>:8080`)
  and firewall it to the proxy. A proxy in a container: put both on a shared Docker network, remove the `ports:`
  entry and point the proxy at `hub:8080`. Metrics stay inside the container (`:9102`).
- Nodes connect over `PUBLIC_BASE`. For LAN-first node links (nodes on your LAN talk to the hub directly, TLS
  pinned) add an override: `-f docker-compose.yml -f docker-compose.host.yml` (recommended) or
  `-f docker-compose.yml -f docker-compose.lan.yml` (needs `AIGW_LAN_PUBLISH=<host LAN IP>:8443` and
  `AIGW_HOST_ADDRS`; there is no all-interfaces default).
- Every line of `.env` is passed to the hub (`env_file:`), so any setting from the configuration reference, such
  as `AIGW_ADMIN_ALLOW_FROM`, can go there. The fixed values in the compose file's `environment:` win over `.env`.
  `COMPOSE_FILE`, `AIGW_IMAGE`, `AIGW_HTTP_PUBLISH`, `AIGW_SUBNET`, `AIGW_GATEWAY` and `AIGW_LAN_PUBLISH` are
  read by Compose itself, not by the hub.
- **Upgrade note:** lines in an existing `.env` that used to be ignored now apply, for example
  `AIGW_ADMIN_ALLOW_FROM`, `AIGW_LISTEN`, `AIGW_DATA_DIR` or `AIGW_LOG_LEVEL`. Check yours before you update, and
  remove what you do not want.
- With an override, put `COMPOSE_FILE=docker-compose.yml:docker-compose.host.yml` (or `...:docker-compose.lan.yml`)
  in `.env`; then the plain `docker compose` commands below keep it. The `:` separator is for Linux and macOS; on
  Windows use `;`, or set `COMPOSE_PATH_SEPARATOR`.
- Updates, after a backup, with the same files you started with:
  `docker compose -f docker-compose.yml -f docker-compose.host.yml build --pull` and
  `docker compose -f docker-compose.yml -f docker-compose.host.yml up -d` (host networking; drop the second `-f`
  without an override, or leave both out when `COMPOSE_FILE` is in `.env`). Check which one runs:
  `docker inspect -f '{{.HostConfig.NetworkMode}}' aigw-hub-1` prints `host` with the host override. Starting the
  host-mode setup without its override puts the hub back on the bridge network, where `AIGW_TRUSTED_PROXIES=127.0.0.1`
  no longer matches the proxy (see below; the hub then logs a warning).

## Client addresses and local-only

The hub decides several things from the client's IP address, after the trusted-proxy rules (`X-Forwarded-For` is
believed only when the TCP peer is in `AIGW_TRUSTED_PROXIES`):

- **Local only.** A request counts as *local* (`X-AIGW-Path: local`) when the client's address is private
  (RFC 1918, IPv6 ULA, link-local, loopback), it did not pass through Cloudflare, and the node is linked over the
  LAN. A key created with `"local": true` is served only on such a path; everything else gets `409 not_local`.
  See [docs/SERVER.md](../docs/SERVER.md) "Local only and the path indicator".
- **LAN listener** (`:8443`): it accepts only private TCP peers, and a node linked through it counts as on the LAN.
- **Audit log, dashboard login lock-out, pairing and public rate limits**: recorded or counted per client address.

Docker's port forwarding can replace the client's address with the gateway of the container network (here
`172.31.250.1`): always for connections from the host itself (a reverse proxy on the same machine), and for all
connections with Docker Desktop, rootless Docker or the userland proxy. The gateway is a private address. So:

- **Behind a reverse proxy, set `AIGW_TRUSTED_PROXIES` to the address its connections arrive from, as the hub sees
  it.** With the default setup (proxy on the host, API on `127.0.0.1:8080`) that is the gateway, `AIGW_GATEWAY`;
  with a proxy container on a shared network, that container's fixed address; with host networking `127.0.0.1`.
  The compose file refuses to start without it (`.env.example` leaves it empty on purpose). Check it: the request
  log's `"ip"` must show the real client, not the proxy or the gateway.
- **The hub warns when the setting looks wrong** (it still starts): a WARN log line, at most once an hour, and a
  box on the dashboard overview, when a request carries `X-Forwarded-For` from a private or loopback TCP peer
  that is not in `AIGW_TRUSTED_PROXIES` (a reverse proxy is in front but not trusted; the line names that peer).
  Add your reverse proxy's own address, as the hub sees it. Public peers (clients behind a forward proxy or VPN)
  and a hub that terminates TLS itself are not checked; the box clears a day after the last such request. At
  startup it also warns when `PUBLIC_BASE` is https, the hub serves plain http and `AIGW_TRUSTED_PROXIES` is
  empty. It cannot tell a trusted address that no longer matches any proxy; the request log check above covers
  that.
- **Trusting the gateway is right only while the API port is bound to loopback** (or the proxy is the only thing
  that can reach it). Anything that reaches the published port through Docker's forwarding then shares the
  gateway's address: if the port is reachable by others and the gateway is trusted, they can set their own
  `X-Forwarded-For`; if it is not trusted, every client, from the internet too, looks like a private address.
- **If the proxy setting is wrong, local-only is wrong.** With `AIGW_TRUSTED_PROXIES` empty or not matching, every
  proxied request carries the proxy's or the gateway's private address: internet clients are classified as LAN
  clients, a `"local": true` key is served to them, and all clients share one login lock-out and one pairing
  limit. With the proxy trusted, a request that came from the internet shows its public address and is never local.
- **LAN listener behind port forwarding** (`docker-compose.lan.yml`): if Docker replaces the peer address, every
  connection looks private, so "private peers only" and the node's LAN classification hold only because the port
  is published on the LAN address alone. Keep `8443` closed on the router and the host firewall. Host networking
  (`docker-compose.host.yml`) shows the hub the real peer addresses and is the recommended way to run the LAN
  listener.

## systemd (no Docker)

The commands are in the header of [`systemd/kinherd-hub.service`](systemd/kinherd-hub.service): build the binary from
`server/` (`go build -trimpath -o kinherd-hub ./cmd/server`), install it to `/usr/local/bin/kinherd-hub`, put the
environment in `/etc/kinherd-hub/hub.env`, the admin key and the pepper in `/etc/kinherd-hub/admin-key` and
`/etc/kinherd-hub/key-pepper` (mode 600), then `systemctl enable --now kinherd-hub`.

- Runs as a dynamic unprivileged user (`DynamicUser=yes`), no capabilities, `ProtectSystem=strict`,
  `NoNewPrivileges=yes`, system call filter; only `/var/lib/kinherd-hub` (the data directory) is writable.
- The secrets are systemd credentials (`LoadCredential=`), read through `AIGW_ADMIN_KEY_FILE` and
  `AIGW_KEY_PEPPER_FILE`; they never appear in the environment of the process. Needs systemd 250 or newer.
- It listens on `127.0.0.1:8080` (`AIGW_LISTEN` in `hub.env`) for a reverse proxy on the same machine, which
  connects from `127.0.0.1` (`AIGW_TRUSTED_PROXIES=127.0.0.1`). No port forwarding is involved, so the hub sees
  real peer addresses, and the LAN listener binds to the detected LAN addresses (`AIGW_LAN_LISTEN`, default auto).
- Check the sandbox with `systemd-analyze security kinherd-hub` and the unit with
  `systemd-analyze verify /etc/systemd/system/kinherd-hub.service`.

## Nodes

Nodes need no deploy file here. On Linux and macOS, `kinherd-node install` writes and starts its own service (a
systemd user unit, or a launchd agent on macOS) without root; see [docs/QUICKSTART.md](../docs/QUICKSTART.md) and
[node-linux/README.md](../node-linux/README.md). Android nodes are the app.

## Security

Keep `.env`, `hub.env` and the key files out of version control. Never change the pepper on a running hub: every
virtual key's hash depends on it. Leave `AIGW_TRUST_DEV_KEY=false` on a hub you rely on, and list your own
publisher keys in `AIGW_PUBLISHER_KEYS`. Reporting problems: [SECURITY.md](../SECURITY.md).
