# Kinherd

Kinherd is free, open-source software that runs AI models on the phones, TVs and computers you already own, through
one small hub you run yourself. Your devices connect to the hub as nodes and run the models; your apps call the hub
with an OpenAI-compatible API and their own key.

**New here? [docs/QUICKSTART.md](docs/QUICKSTART.md)** starts a hub, connects this computer and ends with an answer from
a chat model.

- **https://kinherd.dev** is the site of this project: documentation, compatibility registry, downloads.
- **https://kinherd.com** is Kinherd Cloud, a hosted service (private beta). With Kinherd you run the hub yourself;
  Kinherd Cloud runs it for you.

## The parts

| Folder | What it is | Read |
|---|---|---|
| `server/` | The hub: one Go program, usually in Docker. It checks each app's key and limits, picks the device, logs the request and has a dashboard. It runs no models itself. | [docs/SERVER.md](docs/SERVER.md), [deploy/](deploy/README.md) |
| `node-linux/` | `kinherd-node` for Linux and macOS: chat models through llama.cpp, on Linux also image models. | [node-linux/README.md](node-linux/README.md), [docs/LLM.md](docs/LLM.md) |
| `app/` | The Android app that makes a phone, a TV or a set-top box a node: image models on the GPU or NPU, chat models on phones. | [app/README.md](app/README.md) |
| `client/` | Android library for apps that use a model: same device first, then a device nearby, then the hub. | [client/README.md](client/README.md) |
| `sdk/` | Small helpers for JavaScript and Python. | [sdk/js](sdk/js/README.md), [sdk/python](sdk/python/README.md) |
| `mqtt-bridge/` | Runs a model on an MQTT message or a Frigate event, for Home Assistant and similar tools. | [docs/HOME-ASSISTANT.md](docs/HOME-ASSISTANT.md), [docs/MQTT-BRIDGE.md](docs/MQTT-BRIDGE.md) |
| `website/` | kinherd.dev. | [website/README.md](website/README.md) |

The hub speaks the OpenAI API (`/openai/v1`), Anthropic Messages and a native API for raw image bytes. People can have
accounts with passkeys ([docs/ACCOUNTS.md](docs/ACCOUNTS.md)) and share devices in groups, for free
([docs/GROUPS.md](docs/GROUPS.md)). Credits are an optional module, off by default. A self-hosted hub does not need
them; the older mode where sellers set prices is paused ([docs/CREDITS.md](docs/CREDITS.md)).

**Where a request goes.** By default from your app to your hub to a node on your network, and no further. Two
things can change that, and both are off until the operator sets them up: a cloud provider fallback for chat
(`openai.providers`), and a public URL in front of the hub for nodes or clients away from home. Every answer says
which way it went (`X-AIGW-Path: local|cloud`), and a key marked `"local": true` is refused anything but a local
path ([docs/SERVER.md](docs/SERVER.md#local-only-and-the-path-indicator)). A client can also seal a request for the
node that runs it, so the hub relays only ciphertext ([docs/E2E.md](docs/E2E.md)). `kinherd proxy` does that for apps that
speak the OpenAI API ([docs/PROXY.md](docs/PROXY.md)).

**For a service on top of it.** What a program that manages accounts on a hub may rely on from version to version, with an
OpenAPI file: [docs/OPERATOR-API.md](docs/OPERATOR-API.md).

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

## Status

Versions are 0.x: settings and APIs can still change between releases. The changelog is on
https://kinherd.dev/changelog/. Releases on GitHub hold the node and the command-line tool; they are not signed yet, and
what the signatures will be checked against is in [docs/RELEASE-KEYS.md](docs/RELEASE-KEYS.md). The hub and the Android
app are built from this repository.

Kinherd was called IoT AI Gateway before the rename; some identifiers keep the old `aigw` prefix
([docs/UPDATES.md](docs/UPDATES.md#names-before-the-rename)).

## Development

Each part builds and tests by itself, from its own folder unless the command says otherwise:

| Part | Tests |
|---|---|
| `server/` | `go test ./...`; with the race detector `scripts/race-shard.sh all` from the top folder |
| `node-linux/`, `mqtt-bridge/` | `go test ./...` |
| hub and node together | `scripts/joint-test.sh` from the top folder, without Docker or a model |
| `app/`, `client/` | `./gradlew test` from the top folder |
| `website/` | `pnpm install`, then `pnpm run verify` |

The same checks run on GitHub for every pull request that touches a part; the head of each file in `.github/workflows/`
says what it does. How to contribute: [CONTRIBUTING.md](CONTRIBUTING.md). Security problems: [SECURITY.md](SECURITY.md).

## Licence

Code and specifications: Apache License 2.0 ([LICENSE](LICENSE)). Other texts in `docs/`: CC-BY-4.0
([docs/LICENSE](docs/LICENSE)). The table per folder is in [CONTRIBUTING.md](CONTRIBUTING.md).
