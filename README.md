# Kinherd

Kinherd is free, open-source software that runs AI models on the phones, TVs and computers you already own, through
one small hub you run yourself. Your devices connect to the hub as nodes and run the models; your apps call the hub
with an OpenAI-compatible API and their own key.

- **https://kinherd.dev** is the site of this project: documentation, compatibility registry, downloads.
- **https://kinherd.com** is Kinherd Cloud, a hosted service (private beta). With Kinherd you run the hub yourself;
  Kinherd Cloud runs it for you.

**New here? [docs/QUICKSTART.md](docs/QUICKSTART.md)** starts a hub, connects this computer and ends with an answer from
a chat model.

- **Hub:** one Go program, usually in Docker. It checks each app's key and limits, picks the device, logs the request
  and has a dashboard. It runs no models itself.
- **Nodes:** the Android app for phones, TVs and set-top boxes (LiteRT on the GPU or NPU; an NNAPI build for TVs and
  32-bit devices; chat models on phones), and `kinherd-node` for Linux and macOS (chat models through llama.cpp,
  [docs/LLM.md](docs/LLM.md); on Linux also image models).
- **APIs:** OpenAI-compatible (`/openai/v1`), Anthropic Messages, a native API for raw image bytes, and same-device
  IPC on Android.

**Where a request goes.** By default from your app to your hub to a node on your network, and no further. Two
things can change that, and both are off until the operator sets them up: a cloud provider fallback for chat
(`openai.providers`), and a public URL in front of the hub for nodes or clients away from home. Every answer says
which way it went (`X-AIGW-Path: local|cloud`), and a key marked `"local": true` is refused anything but a local
path ([docs/SERVER.md](docs/SERVER.md#local-only-and-the-path-indicator)). A client can also seal a request for the
node that runs it, so the hub relays only ciphertext ([docs/E2E.md](docs/E2E.md)).

## Our promise

- Kinherd is free. The code is under the Apache License 2.0, and what has been released stays that way.
- There are no paid features and no licence key, and nothing that is free becomes paid.
- Kinherd works without Kinherd Cloud. No part of the hub, the nodes or the apps needs it.
- Kinherd Cloud runs the same public hub code, unmodified. What it needs in the hub is built here first, for
  everybody.
- The code has no analytics, and nothing in it reports your usage to the project.
- You can download your account's data at any time, free, and import it into your own hub.

The services around the hosted hub (sign-up, placing accounts on hubs, billing and backups) are not open source; none
of them is needed to run Kinherd. More on https://kinherd.dev/open-source/.

## What else is here

Accounts with passkeys ([docs/ACCOUNTS.md](docs/ACCOUNTS.md)), groups that share devices for free
([docs/GROUPS.md](docs/GROUPS.md)), direct connections at home ([docs/DIRECT.md](docs/DIRECT.md)), and small helpers
for JavaScript and Python ([sdk/](sdk/)). MQTT-driven tools such as Home Assistant connect through the MQTT bridge
([docs/MQTT-BRIDGE.md](docs/MQTT-BRIDGE.md), how-to in [docs/HOME-ASSISTANT.md](docs/HOME-ASSISTANT.md)). A hub can
also let accounts use each other's devices for credits; this is off by default ([docs/CREDITS.md](docs/CREDITS.md)).
The model package format is in [docs/MODEL_PACKAGE.md](docs/MODEL_PACKAGE.md).

The reference model is **CLIP ViT-L/14-336** (image encoder, 16-bit weights, 582 MB) on the GPU through LiteRT 2:
about 1.5 s per photo on a Pixel 7 Pro, 1.65 s round trip from a laptop on the same network.

Kinherd was called IoT AI Gateway before the rename; some identifiers keep the old `aigw` prefix (see
[docs/UPDATES.md](docs/UPDATES.md), "Names before the rename").

## CI

GitHub Actions workflows live in `.github/workflows/`. They start running once the repository has a GitHub remote;
until then they are only configuration. Each workflow runs on pushes to `main` and on pull requests that touch its
area (plus its own workflow file):

| Workflow | Area | What runs |
|---|---|---|
| `hub` | `server/` | `go vet`, `go test -race ./...`, govulncheck (also weekly) |
| `node-linux` | `node-linux/` | `make vet`, `go test -race ./...`, `make amd64 arm64` (binaries kept as an artifact), govulncheck (also weekly) |
| `mqtt-bridge` | `mqtt-bridge/` | gofmt, `go vet`, `go test -race ./...` (in-process MQTT broker), linux amd64/arm64 builds, govulncheck (also weekly) |
| `android` | `app/`, `client/`, `bc-ed25519/`, Gradle files | wrapper validation, `:client:test`, unit tests and debug APKs for both flavors (APKs kept as an artifact) |
| `website` | `website/` | `pnpm install --frozen-lockfile`, `pnpm run verify` (astro check, vitest, build, link check, Playwright) |
| `node-linux-e2e` | — | `node-linux/test/e2e.sh` (hub + node containers); nightly and on demand, skipped while `models/` is not in the repository |

Go versions come from each `go.mod`. Actions are pinned by commit SHA. `renovate.json` configures Renovate (weekly,
grouped minor/patch PRs per ecosystem, digest pinning, no automerge) for when the Renovate app is enabled on the remote.
