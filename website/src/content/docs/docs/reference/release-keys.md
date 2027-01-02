---
title: "Release keys"
description: "The keys that sign releases, packages and recipes, their rotation and how to check them."
---

<!-- Imported from docs/RELEASE-KEYS.md by pnpm sync:docs. Edit the source. -->

The public keys that sign Kinherd releases, recipes and packages, and how to check a download with them. Only
public halves are listed here; private keys never enter the repository or CI ([UPDATES.md](https://github.com/kinherd/kinherd/blob/main/docs/UPDATES.md)).

## Publisher key (releases, recipes, packages)

| | |
|---|---|
| Name | `kinherd-release` |
| keyId | `9f0a19140a5e6b4f` |
| Public key (base64, raw Ed25519) | `pyLCPF8B4oOgjjC862jG9FvT3i1i/zNeVjBX8SnMIck=` |
| In the repository | [`server/seed/keys/kinherd-release.pub`](https://github.com/kinherd/kinherd/blob/main/server/seed/keys/kinherd-release.pub) |

The keyId is the first 16 hex characters of SHA-256 of the raw 32-byte public key, so you can recompute it:

```sh
base64 -d <<<'pyLCPF8B4oOgjjC862jG9FvT3i1i/zNeVjBX8SnMIck=' | sha256sum | cut -c1-16    # 9f0a19140a5e6b4f
```

It signs `release.json` and `SHA256SUMS.sig` of node releases, the seed recipes in `server/seed/recipes/`, and
the project's recipes and model packages. `install.sh` has it built in (`BUILTIN_PUBLISHER_KEYS`). A hub accepts
content signed with it once it is listed in `AIGW_PUBLISHER_KEYS` (`trust.publisherKeys`, [SERVER.md](/docs/getting-started/hub/)).

## Android app signing certificate

| | |
|---|---|
| Keystore alias | `kinherd-release` |
| Certificate SHA-256 | `36a0428ab4eed259aaaa50af1c42f7e7032efd48488246b43eccb9960a07c1c2` |

Android installs an update only over an app signed with the same certificate, so this value stays the same for
every release APK.

## Verifying a release

**Node release** (a directory with the release files, `release.json`, `SHA256SUMS` and `SHA256SUMS.sig`), with the
`kinherd` CLI built from `server/` (`go build -o kinherd ./cmd/kinherd`):

```sh
kinherd verify -pub server/seed/keys/kinherd-release.pub node-vX.Y.Z/release.json
# ok        …/release.json (keyId 9f0a19140a5e6b4f, release node-vX.Y.Z …, N files sha256 ok)
kinherd release verify-sums -pub server/seed/keys/kinherd-release.pub -release node-vX.Y.Z node-vX.Y.Z/
```

`kinherd verify` checks the manifest's signature and every file's SHA-256 against it; `release verify-sums` checks
`SHA256SUMS.sig` and the files against `SHA256SUMS`. On a node, `kinherd-node verify-sums` does the same, and
`install.sh` checks `SHA256SUMS.sig` before it downloads a binary: with OpenSSL 3, or on a Mac with the Security
framework of macOS. To check by hand with OpenSSL only, see [UPDATES.md](https://github.com/kinherd/kinherd/blob/main/docs/UPDATES.md#signed-sha256sums), using keyId `9f0a19140a5e6b4f` and the key above.

**Android APK**, with `apksigner` from the Android SDK build tools:

```sh
apksigner verify --print-certs app-litert2-release.apk
# Signer #1 certificate SHA-256 digest: 36a0428ab4eed259aaaa50af1c42f7e7032efd48488246b43eccb9960a07c1c2
```

Any other digest means the APK was not signed by the project: do not install it.

## Legacy: the DEV publisher key

| | |
|---|---|
| Name | DEV publisher key |
| keyId | `9f5f41fe560113f7` |
| Public key | [`server/seed/keys/dev-publisher.pub`](https://github.com/kinherd/kinherd/blob/main/server/seed/keys/dev-publisher.pub) |

The DEV key signed early releases, recipes and packages and is for development only. Hubs no longer trust it by
default (`AIGW_TRUST_DEV_KEY`, off; [SERVER.md](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#upgrade-note-dev-key-off)), and `install.sh` no longer
has it built in. To check content signed with it, pass it explicitly: `kinherd verify -dev …`, `install.sh
--publisher-key 9f5f41fe560113f7=<dev-publisher.pub>`, or `AIGW_TRUST_DEV_KEY=true` on a hub that still relies on
it. Moving off it: [RECIPES.md](/docs/reference/recipes/), *Moving to a production publisher key*, and
[UPDATES.md](https://github.com/kinherd/kinherd/blob/main/docs/UPDATES.md#publisher-key-rotation).
