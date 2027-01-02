# Installs and updates from the hub

The hub distributes node installs and updates itself: it holds signed releases on its data volume and serves them to its
own nodes, on its public hostname and on its LAN listener. A new hub holds none until an admin pushes one (*Release
flow*, below). Nodes on the LAN download from the LAN listener, so no extra cache is needed.

```
GitHub (tag node-vX.Y.Z) ──node-release.yml──▶ release files + SHA256SUMS + UNSIGNED release.json
publisher's machine ──tools/release-to-hub.sh──▶ signs SHA256SUMS (SHA256SUMS.sig) and release.json, pushes to a hub
hub ──GET /install.sh, /downloads/…, /updates/manifest.json──▶ Linux nodes (self-update), Macs (a line to run), Android app ("Update available")
```

## What the hub serves

All three are public (no key), read-only, rate limited per client IP (`releases.downloadsPer10Min`,
`releases.manifestPer10Min`, default 120 each) and served on the public listener and the LAN listener.

| Endpoint | What | Caching |
| --- | --- | --- |
| `GET /install.sh[?channel=]` | the channel's latest `install.sh`, with this hub filled in as the default hub and download location (from the LAN listener also the LAN certificate pin), plus the hub's publisher keyIds and public keys (for `SHA256SUMS.sig`) | `no-cache` |
| `GET /downloads/<release>/<file>` | a file of a stored release: only files its signed manifest lists, plus `release.json` itself | `public, max-age=31536000, immutable`, `ETag` = sha256 |
| `GET /downloads/latest/<file>[?channel=stable]` | `302` to `/downloads/<release>/<file>` of the channel's latest release, when it lists that file (stable links for the website: APKs, `SHA256SUMS`, `SHA256SUMS.sig`); `latest` cannot be uploaded as a release name | `no-store` |
| `GET /updates/manifest.json[?channel=stable]` | the signed update manifest of the channel's latest release, byte for byte as signed | `public, max-age=300`, `ETag` |

Downloads support `Range` and `If-None-Match`; APKs are `application/vnd.android.package-archive`. There are no
directory listings: `/downloads/`, `/downloads/<release>/` and anything not in a manifest are 404. Paths are
matched against strict patterns (no `..`, no slashes in names, no hidden files) and opened with `lstat`: a
symlink in the store is refused, so nothing else on `/data` is reachable.

Releases live in `<dataDir>/releases` (`releases.dir`, `AIGW_RELEASES_DIR`): `<release>/release.json` + its files,
and `channels.json` (latest release per channel). Upload limits: `releases.maxFileMB` (1024) and
`releases.maxTotalMB` (4096).

`install.sh` is templated by replacing its `HUB_DEFAULT=''`, `HUB_CERT_DEFAULT=''`, `PUBLISHER_DEFAULT=''`,
`RELEASE_DEFAULT=''` and `RELEASE_URL_DEFAULT=''` lines with values from the hub's own configuration (`publicBase`,
else the request's host; on the LAN listener the advertised LAN endpoint the request came in on), and, when the
script has the line, `PUBLISHER_KEYS_DEFAULT=''` with the hub's trusted publisher keys (`keyId=base64 …`; each keyId
checked against its key). Every value is
checked against a strict pattern and single-quoted, so a Host header cannot inject shell. An installer from before
these placeholders (node-v0.1.0) gets `AIGW_HUB`, `AIGW_RELEASE_URL` and `AIGW_PUBLISHER` defaults prepended instead.
Trusting the templated publisher keyIds is no weaker than running the script: whoever can change the keyIds can
change the script too. An explicit `--hub` elsewhere drops the templated certificate pin.

```sh
curl -fsSL https://hub.example.com/install.sh | sh                              # public hostname
curl -fsSLk https://192.168.20.20:8443/install.sh | sh -s -- --cert-sha256 <LAN fingerprint>   # LAN listener
```

The same lines install the node on a Mac, when the hub's release holds a node for it. The releases up to 0.3.7 do not.
A Mac gets no TensorFlow Lite library, and the service is a launchd user agent instead of a systemd user unit.

Over the LAN listener (self-signed certificate) `-k` is needed for the first fetch; the script then checks the hub's
certificate against the pin with `openssl` before downloading (when openssl is installed), checks the signature of
`SHA256SUMS` (below), checks downloads against `SHA256SUMS`, and pairing pins the certificate.

**`curl -k` means the script itself is not authenticated.** Anyone on the LAN who can answer for the hub's address
(ARP or DHCP spoofing, a rogue access point) can hand out their own `install.sh`, and `--cert-sha256` on the
command line does not help, because that pin is only checked by the script you just downloaded. To avoid it, do one
of:
- fetch the script over the **public URL** (a CA-signed certificate): `curl -fsSL https://hub.example.com/install.sh | sh -s -- --hub https://192.168.20.20:8443 --cert-sha256 <LAN fingerprint>`;
- or let curl check the pin before running anything: `curl -fsSL --pinnedpubkey sha256//<base64 SPKI hash> -k https://192.168.20.20:8443/install.sh` (the dashboard's fingerprint is of the certificate, so compute the
  SPKI hash once from a trusted copy of the certificate: `openssl x509 -pubkey -noout | openssl pkey -pubin -outform DER | openssl dgst -sha256 -binary | base64`);
- or download the script, check it (below, *Checking install.sh before running it*) and run the local copy.

## The update manifest

`release.json`, canonical JSON (RFC 8785) signed with Ed25519 exactly like recipes and package manifests
(`"signature": {"keyId", "sig"}` over the document without `signature`):

```json
{
  "type": "update",
  "schema": 1,
  "channel": "stable",
  "release": "node-v0.2.0",
  "version": "0.2.0",
  "publishedAt": "2026-11-19T12:00:00Z",
  "notes": "Linux node, TFLite 2.18.0 runtime, kinherd CLI and Android APKs (node-v0.2.0).",
  "artifacts": [
    {"name": "kinherd-node-linux-amd64", "platform": "linux-amd64", "kind": "node",
     "url": "/downloads/node-v0.2.0/kinherd-node-linux-amd64", "sha256": "…", "size": 9437184, "minVersion": "0.1.0"},
    {"name": "libtensorflowlite_c-linux-amd64.so", "platform": "linux-amd64", "kind": "tflite", "url": "…", "sha256": "…", "size": 4718592},
    {"name": "app-litert2-release.apk", "platform": "android-litert2", "kind": "apk", "buildType": "release",
     "versionCode": 2000, "url": "…", "sha256": "…", "size": 52428800},
    {"name": "install.sh", "kind": "installer", "url": "…", "sha256": "…", "size": 12000},
    {"name": "kinherd-darwin-arm64", "platform": "darwin-arm64", "kind": "cli", "url": "…", "sha256": "…", "size": 9000000},
    {"name": "SHA256SUMS", "kind": "checksums", "url": "…", "sha256": "…", "size": 1200},
    {"name": "SHA256SUMS.sig", "kind": "signature", "url": "…", "sha256": "…", "size": 149}
  ],
  "signature": {"keyId": "5fc1404cb1ab66a5", "sig": "…"}
}
```

- Every file of the release is an artifact, so the signature covers all of them; `url` must be
  `/downloads/<release>/<name>` (relative to whichever hub address the node uses).
- `kind`: `node`, `tflite`, `apk`, `installer`, `cli`, `checksums`, `signature` (only `SHA256SUMS.sig`; nodes and
  the app ignore kinds they do not install, so older ones accept releases that list it). `platform`: `linux-amd64`, `linux-arm64`,
  `android-litert2`, `android-nnapi`, `linux|darwin-<arch>` for the CLI and for the node (up to 0.3.7 `linux`
  only). Hubs, nodes and apps of version 0.3.7 accept a release with a node for the Mac: they look only for the platforms they know.
- `minVersion` (optional, node artifacts): an older node must reinstall instead of updating in place.
- `versionCode` / `buildType` (APKs): the app offers an APK of its own flavor and build type whose versionCode is
  higher than its own. node-release.yml sets the APKs' versionName from the tag and versionCode =
  `MAJOR*1000000 + MINOR*1000 + PATCH`.
- Unknown fields are refused by the hub (`server/internal/releases`).

Nodes verify it with the publisher keys they already trust, including keys added or removed by the signed
trust-update chain (`server/internal/trustupdate`, `node-linux/internal/trust`, the app's `trust/TrustUpdate`).
The DEV key (keyId `9f5f41fe560113f7`, `server/seed/keys/dev-publisher.pub`) signed the early releases and is
legacy; the project's release key `9f0a19140a5e6b4f` replaces it ([RELEASE-KEYS.md](RELEASE-KEYS.md)).
*Publisher key rotation* below moves releases to a production key without breaking any client.

## Signed SHA256SUMS

The signed manifest covers every file, but checking it needs canonical JSON (RFC 8785), which a shell script cannot
do. So `SHA256SUMS` gets a detached signature too, for `install.sh` and for anyone checking a download by hand.

`SHA256SUMS` is `sha256sum` output over every file of the release except itself, `SHA256SUMS.sig` and
`release.json` (node-release.yml writes it). `SHA256SUMS.sig` is plain text:

```
aigw-sha256sums-v1
release node-v0.2.0
sig 9f5f41fe560113f7 <base64 Ed25519 signature, 88 characters>
sig <another keyId> <…>
```

- Each `sig` line is Ed25519, by the key with that keyId (the first 16 hex characters of SHA-256 of the raw public
  key, as for every signed document here), over the two header lines (each ending in `\n`) followed by the bytes
  of `SHA256SUMS`. The header binds the signature to its purpose (a signed JSON payload always starts with `{`, this
  one with `aigw-`, so neither can pass for the other) and to the release: an old release's `SHA256SUMS` cannot be
  served as a newer one's. 1 to 8 lines, one per keyId.
- Verifying: signatures by keys the verifier does not know are ignored (a key being introduced or retired); at
  least one must be by a trusted key, and **every** signature by a trusted key must verify, else the file is refused
  as tampered. Implementations: `server/internal/signing/sums.go` (signs and verifies),
  `node-linux/internal/trust/sums.go` (`kinherd-node verify-sums`), `install.sh` (OpenSSL 3, or the
  Security framework of macOS). A shared vector
  (`node-linux/internal/trust/testdata/sums-vector.json`, written by the server's tests) keeps them in step.
- Made by `kinherd release sign-sums -key K.key DIR` on the publisher's machine (`tools/release-to-hub.sh` runs it):
  it checks `SHA256SUMS` against the files and the manifest, writes `SHA256SUMS.sig` (`-append` keeps other keys'
  lines: dual signing), and lists it in `release.json`, which is then signed. CI never sees a publisher key.
- The hub, on upload, refuses a release whose `SHA256SUMS.sig` is not signed by a key it trusts, is for another
  release, or whose `SHA256SUMS` disagrees with the signed manifest (a file missing, extra, or another sha256). A
  release without `SHA256SUMS.sig` is still accepted (older releases); `install.sh` decides what to do with it.
- `kinherd release verify-sums [-pub K.pub]… [-dev] [-release TAG] DIR` checks it by hand, or with OpenSSL 3:

  ```sh
  printf '%s\n%s\n%s\n' '-----BEGIN PUBLIC KEY-----' "MCowBQYDK2VwAyEA$(cat dev-publisher.pub)" '-----END PUBLIC KEY-----' > k.pem
  { sed -n 1,2p SHA256SUMS.sig; cat SHA256SUMS; } > msg
  sed -n 's/^sig 9f5f41fe560113f7 //p' SHA256SUMS.sig | openssl base64 -d -A > sig.bin
  openssl pkeyutl -verify -pubin -inkey k.pem -rawin -in msg -sigfile sig.bin && sha256sum -c SHA256SUMS
  ```

### What install.sh checks, and the trust chain

1. **Trusted keys.** `--publisher-key KEYID=BASE64` (repeatable, env `AIGW_PUBLISHER_KEYS`), plus the hub's keys
   templated into the script (`PUBLISHER_KEYS_DEFAULT`), or, when the script was not served by a hub (a copy from
   GitHub, an older hub), its built-in keys (`BUILTIN_PUBLISHER_KEYS`: the project's release key `9f0a19140a5e6b4f`,
   [RELEASE-KEYS.md](RELEASE-KEYS.md); the DEV key is no longer built in, as the hub no longer trusts it by default). With `--publisher KEYID` (or
   the hub's templated keyIds) only the hub's or built-in keys with those keyIds count; keys given with
   `--publisher-key` always count (you named them). The script recomputes each keyId from its key. Note that
   `--publisher` is also the list of keys the node trusts after pairing: to pair with your own publisher key but
   install a release signed by the project's key, pass both `--publisher <your keyId>` and
   `--publisher-key 9f0a19140a5e6b4f=<kinherd-release.pub>` (or `--publisher` both keyIds); a DEV-signed release
   needs `--publisher-key 9f5f41fe560113f7=<dev-publisher.pub>`.
2. **Signature first**, before any binary is downloaded: `SHA256SUMS` and `SHA256SUMS.sig` from the release
   location; the release `SHA256SUMS.sig` names must be the one the script expects: `--version`, or the release the
   hub templated in. A release location given by hand (`--base-url`, `AIGW_RELEASE_URL`, `file://`) **requires**
   `--version`, so an older signed release cannot be slipped in there. From GitHub's "latest" (no version known)
   the signed name is accepted and printed.
3. **No downgrade**: a signed release older than the `kinherd-node` already installed is refused unless
   `--allow-downgrade` (env `AIGW_ALLOW_DOWNGRADE=1`); the same version (a reinstall) and newer ones are fine.
   Versions compare by SemVer 2.0 precedence (numeric identifiers numerically, `0.3.0-rc.10` after `0.3.0-rc.9`, a
   release after its pre-releases); a version that does not parse is refused the same way (fail closed). This
   closes the remaining replay of an old signed release on machines that have a node; a first install from
   GitHub's "latest" without `--version` still trusts the release location to be current.
4. **Verifier**, in this order:
   - `openssl` (`AIGW_OPENSSL` picks another binary), only after it passes a self-test against RFC 8032's test
     vector 2 (accepts the good signature, rejects a wrong message). OpenSSL 3.0 or newer (`pkeyutl -rawin`) passes;
     LibreSSL and OpenSSL 1.1 do not. Ubuntu 22.04, Debian 12 and Raspberry Pi OS 12 ship OpenSSL 3, usually installed.
   - else, on a Mac, the Security framework of macOS, called with `/usr/bin/osascript`, after the same self-test
     (*The signature check on a Mac*, below). Nothing has to be installed for it.
   - else an **already installed** `~/.local/bin/kinherd-node` that has `verify-sums` (a reinstall or upgrade). It was
     verified when it was installed (by this check, from this release on). install.sh runs it with
     `--own-keys=false` and the same keys as the openssl path, so `--publisher` applies and the node's own paired
     keys and trust updates do not widen the set (`kinherd-node verify-sums` by hand uses them by default).
   - else the script stops and says what is missing: OpenSSL 3, or on a Mac macOS 14 or OpenSSL 3. Only
     `--allow-unsigned` goes on then. Any other outcome of the check stops the script too; nothing falls through to "installed".
   - **Never the binary being installed.** Checking it against `SHA256SUMS` and then letting it verify
     `SHA256SUMS.sig` is circular: whoever can replace the files can replace the binary and the sums together, and
     the replacement would answer "valid". That fallback was considered and rejected.
5. **Files**: every downloaded file against `SHA256SUMS` (as before).
6. **No `SHA256SUMS.sig`** (a release pushed before this existed): the script stops unless `--allow-unsigned`
   (env `AIGW_ALLOW_UNSIGNED=1`), which falls back to sha256 checks only, with a warning. `--allow-unsigned` never
   accepts a signature that is present and wrong. Because an environment variable can be set and forgotten (a
   profile, a CI runner), `AIGW_ALLOW_UNSIGNED=1` from the environment prints a loud warning on stderr first.

What this protects: the binaries and libraries between the publisher's machine and the installing machine: the
hub's `/data` volume, a cache or mirror, the GitHub release (CI cannot sign, so a compromised workflow cannot make
install.sh accept binaries of its own), and the LAN download after `-k`. What it does **not** protect is
`install.sh` itself. The keys it trusts arrive in the same response as the code that checks them, so a party that
can change the script can change the keys; that is no weaker than running any script, and the same as the
templated keyIds. So:

- the documented GitHub line takes `install.sh` from the latest release (`RELEASE_KEY` is the project's
  [release key](RELEASE-KEYS.md) as `keyId=publicKey`; the line with it filled in is on
  [kinherd.dev](https://kinherd.dev/docs/getting-started/nodes/#from-github)):
  `curl -fsSL https://github.com/kinherd/kinherd/releases/latest/download/install.sh | sh -s -- --publisher YOUR_KEY_ID --publisher-key RELEASE_KEY`.
  That file is in the signed `SHA256SUMS`, so a copy somebody replaced after the
  signing is noticed by whoever checks it. Piped to `sh` it runs **unchecked**, on the word of GitHub and of the CI that
  uploaded it. To be sure of the script too, check it first (next section). In a fork that publishes its own releases,
  protect `node-v*` tags with a repository ruleset;
- the hub serves `/install.sh` only after checking it against the signed manifest (sha256 and size, with the
  manifest's signature checked again from disk), so a script changed on `/data` is never served;
- and anyone can check a copy before running it (next section).

Pairing then pins the hub's publisher keyIds (PAIRING.md), and from there on updates are verified against the
node's own keys, not the script's.

### The signature check on a Mac

Every Mac has `/usr/bin/openssl`, but it is LibreSSL, which cannot check an Ed25519 signature. So `install.sh` asks Apple's
Security framework (`SecKeyVerifySignature`) through `osascript`, which is part of macOS. It needs no Homebrew and no
developer tools. A Mac with OpenSSL 3 on its `PATH` uses that first.

- **Which versions.** It was run on macOS 26 only. Apple's published source says that the functions are there from macOS
  14; 14 and 15 were not tried. The installer itself asks for macOS 13 or newer, what Go needs. A first install on macOS
  13 stops at the signature, unless OpenSSL 3 is installed.
- **Not a public interface.** The names of the key type and of the algorithm are not in Apple's public headers, so a later
  macOS may drop them. Each run therefore first checks a known good and a known bad signature. When that does not come out
  right, the script does not use this way and stops as above. It goes on with the sha256 alone only with
  `--allow-unsigned`, as on Linux.
- **Apple's own signature.** The node is not signed with an Apple developer certificate and not notarized. The
  program for Apple silicon has the ad-hoc signature that the processor asks for, made by the Go linker. macOS asks no
  question when it starts, because `curl` does not mark the file as downloaded. A browser does: a file saved with one is
  stopped by Gatekeeper. Use the line.

### Checking install.sh before running it

The release's `install.sh` is listed in the signed `SHA256SUMS`. A hub's `/install.sh` is templated (its defaults
filled in), so its bytes differ; check the untemplated copy of the same release instead and pass the hub yourself:

```sh
mkdir aigw-check && cd aigw-check
B=https://hub.example.com/downloads/node-v0.2.0            # or the GitHub release / a local directory
for f in install.sh SHA256SUMS SHA256SUMS.sig; do curl -fsSLO "$B/$f"; done
# the signature, with the publisher key you trust (here the DEV key; the dashboard shows the hub's keyIds)
printf '%s\n%s\n%s\n' '-----BEGIN PUBLIC KEY-----' 'MCowBQYDK2VwAyEAw2K7P2iEDPRSk15vmvGaP4vsqtpaXJ/7cWLUjeb/hNI=' '-----END PUBLIC KEY-----' > k.pem
{ sed -n 1,2p SHA256SUMS.sig; cat SHA256SUMS; } > msg
sed -n 's/^sig 9f5f41fe560113f7 //p' SHA256SUMS.sig | openssl base64 -d -A > sig.bin
openssl pkeyutl -verify -pubin -inkey k.pem -rawin -in msg -sigfile sig.bin       # "Signature Verified Successfully"
sed -n 2p SHA256SUMS.sig                                                          # release node-v0.2.0, the one you want
sha256sum --ignore-missing -c SHA256SUMS                                          # install.sh: OK
sh install.sh --hub https://hub.example.com --version node-v0.2.0
```

With the repository checked out, `kinherd release verify-sums -dev -release node-v0.2.0 .` does the first three
checks (and `-pub K.pub` for another key).

Nodes and the app do not need `SHA256SUMS.sig`: they verify the signed manifest, which lists every file with its
sha256, with keys they already trust (Linux self-update and the Android `AppUpdater`, below), and they ignore
`kind: signature`.

## Publisher key rotation

Every verifier holds a **set** of trusted keys, each identified by its keyId, and accepts a document signed by any
of them: the hub (`trust.publisherKeys` / `AIGW_PUBLISHER_KEYS` plus `trust.devKey`), nodes and the app (their keys
from pairing plus trust updates; the hub follows the same trust updates, RECIPES.md *The hub's trusted keys*), `install.sh` (templated or built-in keys) and `kinherd verify` / `verify-sums`
(`-pub`, repeatable). `release.json` carries one signature; `SHA256SUMS.sig` can carry several. Tests:
`server/internal/signing/sums_test.go` (`TestKeyRotation*`: a client trusting {dev, prod} accepts either and both,
refuses unknown keys; old and new clients accept a dual-signed release), the hub's upload test, the node's vector
test and `node-linux/test/install-verify.sh`.

To move releases from the DEV key to a production key (do it together with RECIPES.md, *Moving to a production
publisher key*, which moves recipes and packages and owns the trust-update steps; rehearse with throwaway keys on a
test hub first):

1. **Production key**, offline: `kinherd keygen -out ~/secure/aigw -name publisher` (never in the repo or CI).
2. **Hub trusts both**: deploy with `AIGW_PUBLISHER_KEYS=<publisher.pub>`, `AIGW_TRUST_DEV_KEY=true`. From now on
   `GET /install.sh` templates both keys.
3. **Nodes and app trust both**: trust update 1 (adds the production key, signed by DEV; RECIPES.md). Wait until
   every node and phone you care about shows serial 1 (`kinherd-node status`, the dashboard).
4. **Dual-signing period**, a few releases:
   `tools/release-to-hub.sh --key ~/secure/aigw/publisher.key --cosign-key tools/secrets/dev-publisher.key [--upload-github] node-vX`.
   `release.json` is signed by the production key (every client trusts it after step 3), `SHA256SUMS.sig` by both,
   so copies of `install.sh` that only know the DEV key (GitHub, pinned `--publisher`) and new ones both verify. In
   the same period add the production key to `BUILTIN_PUBLISHER_KEYS` in `install.sh` (`9f5f… dev` and the new one,
   space separated) so new GitHub copies know it. Nodes that missed trust update 1 cannot verify a production-signed
   `release.json`: they keep their version until they reconnect and apply the chain (or are paired again).
5. **Retire DEV**: deploy `AIGW_TRUST_DEV_KEY=false` (the default since the DEV key went off by default, when
   `install.sh` also dropped it from `BUILTIN_PUBLISHER_KEYS`); trust update 2 removes `9f5f41fe560113f7` (signed by the
   production key); stop passing `--cosign-key`. A release signed only by
   DEV is now refused by the hub (403) and by every client. Model packages and recipes still signed by DEV are
   quarantined on the nodes and no longer offered by the hub (RECIPES.md, *When a key is removed*). The same holds
   for releases: the hub serves a stored release (manifest, files, the latest pointer, `install.sh`) only while its
   `release.json` signer and a signer of its `SHA256SUMS.sig` are trusted, checked again after every trust change,
   so re-sign releases before this step. Keep the production key in `AIGW_PUBLISHER_KEYS`: the hub replays the
   trust chain from its configured keys (RECIPES.md, *The hub's trusted keys*), and a key removed from the
   configuration (`AIGW_TRUST_DEV_KEY=false` for DEV) is untrusted for good: the chain cannot bring it back. A trust update can be stored at most 7 days before its `notBefore`. After upgrading a hub that already
   stores trust updates, it shows `chainError` and trusts only its configured keys until one call to
   `POST /v1/admin/trust/repair {"resetConfiguredRecord": true}` (RECIPES.md, *Upgrading*).

Rollback: before step 5 nothing is lost, keep signing with DEV. A compromised DEV key before step 5 can still sign
releases that clients accept, which is the reason to finish the rotation instead of staying dual-signed.

## Release flow

For whoever publishes releases: the project's own, or those of a fork with its own publisher key. To put an existing
release of the project on your hub, start at step 2.

1. Tag: `git tag node-vX.Y.Z && git push origin node-vX.Y.Z`. `.github/workflows/node-release.yml` builds the node
   for Linux and the Mac, the TFLite libraries and the CLI (and the APKs only when the repository holds a release keystore; the
   project's does not, its APKs are built and signed outside CI and added in step 2), writes `SHA256SUMS` and the
   **unsigned** `release.json` (`kinherd release manifest`), and publishes a GitHub release. The publisher key never
   enters CI.
2. Update the hub first when it is to be updated too, and wait until its `/healthz` shows the new `version` or
   `commit`. Then, on the machine with the publisher key, from a checkout of the repository:

   ```sh
   AIGW_ADMIN_KEY_FILE=~/path/to/hub-admin-key tools/release-to-hub.sh node-vX.Y.Z
   # the hub: --hub URL or AIGW_HUB (required, no default)
   # https:// only (the admin key travels with it); plain http:// is refused except for localhost
   # a large release, when a CDN is in front of the hub: see below
   # default key: tools/secrets/dev-publisher.key; --key for another
   ```

   It downloads the release (`gh release download`), checks `SHA256SUMS`, builds `kinherd` from the checkout, signs
   `SHA256SUMS` (`kinherd release sign-sums`; `--cosign-key K` adds signatures during a key rotation), signs
   `release.json` (`kinherd sign` refuses when a file does not match it), and uploads it (`kinherd release push`).
   `--upload-github` also puts the signed set on the GitHub release, so that installs straight from GitHub verify too:
   `SHA256SUMS`, the signed `release.json`, the release APKs and, last, `SHA256SUMS.sig`. Then it downloads the release
   again and checks it. Without this option a GitHub release has no `SHA256SUMS.sig`, and installs from it stop unless
   `--allow-unsigned` (installs from the hub are not affected). The hub
   verifies the signature against its own trusted keys and every file's sha256 and size, stores the release
   atomically and moves the channel's latest pointer when the version is newer.

   Cloudflare caps a request body at 100 MB and a release with four APKs is larger. Push such a release past the CDN,
   through an SSH tunnel to the hub's own port:

   ```sh
   ssh -L 8080:localhost:8080 <hub host>      # leave it open
   AIGW_ADMIN_KEY_FILE=~/path/to/hub-admin-key tools/release-to-hub.sh node-vX.Y.Z --hub http://localhost:8080
   ```

   or to the `https://` address of a reverse proxy on the LAN that has a valid certificate. The LAN listener (port
   8443) does not take it: it serves nodes only, with a self-signed certificate.
3. Nodes pick it up within their check interval (6 h ± jitter, and at start); `kinherd-node update` on a node, or
   reopening the app, checks now. Do not restart the hub while nodes take the release: a trial that cannot reach it
   fails, and a node on 0.3.7 or older does not try that version again (*Linux node self-update*, step 5). The
   dashboard's Nodes page shows the version each node runs.
4. The project's website gets its changelog entry after the tag, and is deployed with it once the signed release is on
   GitHub ([website/README.md](../website/README.md#changelog)).

By hand: `kinherd release manifest -release node-vX -version-code N DIR`, `kinherd release sign-sums -key K.key DIR`,
`kinherd sign -key K.key DIR/release.json`, `kinherd release verify-sums -pub K.pub DIR`,
`kinherd verify -pub K.pub DIR/release.json`, `kinherd release push [-replace] [-latest] DIR`, `kinherd release list`.

Admin API (admin key): `GET /v1/admin/releases` (releases and channels), `POST /v1/admin/releases/<release>` (tar,
tar.gz or multipart; `?replace=1` overwrites, `?latest=1` makes it the channel's latest even if older),
`DELETE /v1/admin/releases/<release>` (the channel falls back to its newest remaining release),
`POST /v1/admin/releases/<release>/latest` (point the channel at it: roll a channel back). The hub refuses an upload
when:

- `release.json` is not signed, or not by a key the hub trusts (403);
- `release.json` is missing, has a field the hub does not know, or names another release than the URL (400);
- a file is missing, is not listed in `release.json`, or does not match its sha256 or size (400);
- `SHA256SUMS.sig` is present but no trusted key signed it for this release, or `SHA256SUMS` disagrees with
  `release.json` (400);
- the release is stored already and `?replace=1` is not given (409).

## Linux node self-update

`config.json`: `"autoUpdate": true` (default), `"updateChannel": "stable"`, `"updateCheckHours": 6`.

1. **Check** at start (after a minute) and every `updateCheckHours` with up to 10 % jitter, or now on
   `kinherd-node update` (SIGUSR1 to the running node). It asks the hub's LAN endpoints first (pinned certificate),
   then the public URL, for `/updates/manifest.json`, verifies the signature with its trusted keys, and takes a
   version strictly newer than its own (never a downgrade), not marked bad, for its platform.
2. **Download** the binary, and the TFLite library when its sha256 differs from the installed one (only the
   installer's `~/.local/lib/aigw-node/libtensorflowlite_c.so`; a library configured elsewhere is left alone),
   into the state directory; size and sha256 must match the manifest. `<new> version` must print the manifest's
   version (catches a wrong architecture or a binary that does not start).
3. **Trial**: the node stops serving and runs `<new> run --update-trial 3m` with its own credentials (and the new
   library); the trial must connect to the hub, and load a model and the runtime when the running node had them.
   From version 0.3.8, when the running node had its sealing keys open, it sets `AIGW_UPDATE_TRIAL_KEYS=1` for the
   trial, which then fails at once (marked bad, not retried) if it cannot open them. An environment variable, not a
   flag, so an older version that does not know it runs its trial as before instead of stopping on an unknown flag. Keys
   that cannot be opened because of the machine (lock held by another process, full or read-only disk, no permission)
   prove nothing: the trial then passes on its other checks. Opening the keys rewrites `sealing.json` with a fresh job
   key, also in a trial that fails (the device key is kept; any restart does the same).
4. **Swap**: the current binary (and library) become `<path>.prev`, the new ones are renamed into place (atomic,
   same directory), and the node re-execs itself (same PID under systemd).
5. **Rollback**: a failed download check, version check or trial leaves everything as it was and marks the version
   bad in `~/.local/state/aigw-node/update.json`; it is never retried (a newer release is). One exception, when the
   running node has version 0.3.8 or newer: a trial
   that never got past the network to the hub (DNS, refused, unreachable, a TCP connect that never completed, a
   proxy's 502/503/504 or a CDN's origin-down 520-524/530: a hub or network outage, exit code 4; on a LAN endpoint
   only a pinned TLS answer counts as reaching the hub) is tried again after 1 h and then 4 h; the third such failure
   marks the version bad. TLS, pin, handshake or protocol failures, a missing model or runtime and any other exit
   code mark it bad at once. `kinherd-node status` shows when the next try is. The version that is running decides
   this, and 0.3.7 and older do not have this exception: there one failed trial, also one that could not reach the
   hub, blocks the version until a newer release or a reinstall with the hub's `install.sh`. A swapped-in version that
   starts three times without reaching the hub puts `.prev` back.

`kinherd-node update --check` shows what the hub offers; `kinherd-node update` installs it (or asks the running node to);
`kinherd-node status` shows `Updates: channel stable, automatic on, last check …` and the last result. A binary in a
directory the user cannot write (installed by a package manager) does not update itself.

**Going back by hand** (from version 0.3.8): `kinherd-node update --rollback` goes back to the version before the last
update and restarts the service. The newer one is not installed again until `kinherd-node update --unblock`, which also
allows again what failed here before, and then updates. It works once after each update: only the version before the last
one is kept.

The trial loads a TensorFlow Lite package when the running node had one. It does not start chat models: whether
llama-server still runs under the new version shows only after the swap.

Known limit: the crash-loop guard runs in the new binary, so a release that passes the trial but crashes before its
own start-up bookkeeping would keep crashing; the trial makes that unlikely (it runs the same binary, credentials
and models). If the new version cannot even run `update --rollback`,
`cp ~/.local/bin/kinherd-node.prev ~/.local/bin/kinherd-node` restores the previous one.

## A node on a Mac

A Mac does not update itself: `autoUpdate` does nothing there. It looks for a newer version at the
same times as on Linux (a minute after the start, then every `updateCheckHours`) and only tells you:

- `kinherd-node status` and `kinherd-node update` say that the version is there and show the line that installs it, from the
  hub the Mac is paired with.
- On a hub with accounts, the page *Devices* shows the same at each Mac that has an older version.

Run that line on the Mac. It is the line that installed the node: it checks the signature, replaces the program, restarts
the service and keeps the pairing and the settings. On a paired Mac without the launchd agent (installed with
`--no-service`, or the node is started by hand) it adds none: stop the running node and start it again with
the options it had, such as `kinherd-node run --always`. `kinherd-node install` adds the agent when you want it.

The line refuses a version older than the installed one (*What install.sh checks*, 3). To go back, run it with
`--allow-downgrade` and `--version`. `kinherd-node update --rollback` does not help there: it goes back only after an
update that the node made itself.

A node built from source calls itself 0.1.0, unless it was built with a version. It is told about every release, and the
line replaces it.

## Android

The app checks the linked hub's manifest at start and then at most once a day (on returning to the app), LAN
endpoints first, then the public URL, with the node link's TLS rules and no token. A newer APK for its flavor
(`android-litert2` / `android-nnapi`) and build type shows an **Update available** card (version, notes, size,
signer). *Download and install* downloads the APK from the hub, checks size and sha256 against the signed manifest
(and again right before installing), and opens a `PackageInstaller` session with `USER_ACTION_REQUIRED`: the system
install screen appears and the user taps Install. Nothing is ever installed silently. Without the *Install unknown
apps* permission (`REQUEST_INSTALL_PACKAGES`) the card opens that setting first.

An update installs only over an APK signed with the same key: release APKs are signed with the release key (see
"Release signing key" below), so a device running a locally built or debug APK must be reinstalled once from a release
APK (node-v0.2.1 or later) before in-app updates work there.

## Release signing key (Android)

Every release APK is signed with **one** key, the release key. Android only installs an update over an app signed with
the same key, so **this key must never change once people have installed the app**; losing it means every user has to
uninstall (losing the app's data and pairing) and install again.

| What | Where |
|---|---|
| Keystore | PKCS12, alias `kinherd-release`; certificate SHA-256 `36a0428ab4eed259aaaa50af1c42f7e7032efd48488246b43eccb9960a07c1c2` (see [RELEASE-KEYS.md](RELEASE-KEYS.md)). Builds before the move to Kinherd used `aigw-release` (`a9e6754206af53a18b41537980dbef1140cc385f6fd2a15c56a6bb40e74ceb03`) |
| CI copy | none: the public CI does not get the keystore, and `node-release.yml` then builds the release without APKs |
| Offline copy | kept offline by the project's publisher, who builds and signs the release APKs |

- In a repository that holds the keystore as secrets, `node-release.yml` writes it to the runner's temp directory,
  builds with `-PaigwRequireReleaseKey=true` (the build fails instead of falling back to a throwaway debug key), prints
  the signer's SHA-256 and deletes the file.
- `app/build.gradle.kts` reads `AIGW_ANDROID_KEYSTORE`, `AIGW_ANDROID_STORE_PASSWORD`, `AIGW_ANDROID_KEY_ALIAS` and
  `AIGW_ANDROID_KEY_PASSWORD`; without them local release builds are debug-signed and must never be distributed.
- Check a downloaded APK: `apksigner verify --print-certs app-litert2-release.apk` must show the SHA-256 above.
- A release holds no debug APKs. The in-app updater only offers an APK of the installed build type, so installed release
  builds always update to release builds.
- Never commit the keystore or passwords, and never print them in logs or messages.

## Names before the rename

The project was called IoT AI Gateway before it became **Kinherd**. Some of the old names stay for good; for the others
the new name is the one to use and the old one is still accepted, except where noted.

### Permanent

These are written into signatures, stored keys, paired devices or other people's dashboards. Renaming one would break
them, so they do not change. New formats are called `kinherd-…-v1`.

| What | Name |
|---|---|
| key prefix | `sk-aigw-` |
| sealing | `aigw-sealed-v1`, `aigw-req-v1`, `aigw-resp-v1`, `aigw-jobkey-v1` (a node's job key) and `aigw-jobkey-v2` (a job key per buyer), the proofs a node signs for them `aigw-device-pop-v2` and `aigw-buyer-pop-v1`, content type `application/aigw-sealed` |
| Android app | the key store entries `aigw-sealing-device` and `aigw-sealing-buyers`, the files `gateway.conf` and `gateway.p12` |
| reference model named in probe results | `aigw-ref-cnn-v1` |
| file formats | `aigw-sha256sums-v1`, the account export `aigw-export-v1` |
| response headers | `X-AIGW-Path`, `X-AIGW-Path-Detail`, `X-AIGW-Path-Missing`, `X-AIGW-Release` |
| metrics | `aigateway_*` |
| cookies | `aigw_*` |
| mDNS service types | the hub `_aigw._tcp`; a phone on its own `_aigateway._tcp`, its nodes `_aigateway-node._tcp` |
| node directories | `~/.config/aigw-node`, `~/.local/{share,state,lib}/aigw-node` |
| default hub name | `aigateway-hub` (set your own with `name` / `AIGW_NAME`) |

### New name, old one still accepted

| What | Before | Now | The old name |
|---|---|---|---|
| Linux/macOS node binary | `aigw-node` | `kinherd-node` | `~/.local/bin/aigw-node` stays as a link (deprecation note when used) |
| node release asset | `aigw-node-linux-ARCH` | `kinherd-node-linux-ARCH` | install.sh and the release tooling accept both |
| systemd user unit | `aigw-node.service` | `kinherd-node.service` | `kinherd-node install` removes the old unit |
| macOS launch agent | `dev.<name>.aigw-node` | `dev.kinherd.node` | `kinherd-node install` removes any `*.aigw-node` agent |
| hub admin CLI | `aigw` (asset `aigw-OS-ARCH`) | `kinherd` (asset `kinherd-OS-ARCH`) | install a link `aigw` → `kinherd` if scripts call it; deprecation note |
| Python package | `aigateway` | `kinherd` | `import aigateway` keeps working |
| environment variables | `AIGW_*` | `KINHERD_*` | both work; a set `KINHERD_X` wins over `AIGW_X` (hub, CLI, node, install.sh) |
| Android app (applicationId, package) | `dev.<name>.aigateway` | `dev.kinherd.app` | none: a new app; install it, pair again, uninstall the old app |
| Android client library | `dev.<name>.aigateway.client` | `dev.kinherd.client` | none: apps rebuild against the new library |
| same-device permission / bind action | `….aigateway.permission.USE_GATEWAY` / `….BIND` | `dev.kinherd.app.permission.USE_GATEWAY` / `dev.kinherd.app.BIND` | none (follows the app) |
| Go modules | `dev.<name>/aigateway/{server,node-linux}` | `kinherd.dev/hub/{server,node-linux}` | none |

With Docker Compose, a few variables work only under their old name, because Compose itself reads them:
`AIGW_ADMIN_KEY` and `AIGW_KEY_PEPPER` (required), in `deploy/` also `AIGW_TRUSTED_PROXIES` (required), `AIGW_IMAGE`,
`AIGW_HTTP_PUBLISH`, `AIGW_SUBNET` and `AIGW_GATEWAY`.

## Tests

- `server/internal/releases`: manifest validation, signature, staging and atomic commit, tampered / unsigned /
  untrusted / extra / missing files, size limits, channel pointer, symlinks, installer templating (keys too);
  `sums_test.go`: signed SHA256SUMS upload, untrusted / other release / tampered / disagreeing sums, {dev, prod} hub.
- `server/internal/signing/sums_test.go`: the SHA256SUMS.sig format, key rotation, tampering, the node vector.
- `server/internal/server/releases_test.go`: the endpoints (admin only uploads, verbatim signed manifest, Range,
  ETag, content types, no listings or traversal, rate limits, the LAN listener).
- `server/cmd/kinherd/release_test.go`: manifest → sign → verify → push → download; sign-sums (dev, then prod with
  `-append`) → verify-sums with each key set → sign → push → download `SHA256SUMS.sig`.
- `node-linux/internal/trust/sums_test.go`, `node-linux/cmd/kinherd-node/verifysums_test.go`: the node's verifier
  against the server-made vector.
- `node-linux/test/install-verify.sh`: `install.sh`'s verification on this machine (no Docker), throwaway keys:
  openssl and installed-kinherd-node verifiers (`--own-keys=false`), rotation, tampering, no verifier, the
  `--publisher` filter, version comparison and the downgrade refusal; whole installs on
  a Mac with a stand-in for `launchctl`, and, when it runs on a Mac, the check with the Security framework.
- `node-linux/internal/update`: fake hub; up to date, downgrade, untrusted signer, tampered manifest, wrong channel,
  platform, minVersion, tampered artifact, version mismatch, failed trial, swap, start-count rollback.
- `app` `update/AppUpdateTest`: flavor and build-type selection, untrusted / tampered / unsigned manifests,
  download checks, a manifest signed by the hub's Go code.
- `node-linux/test/install-e2e.sh TFLITE_DIR`: install in Docker from a signed release (openssl first, then the
  installed kinherd-node, which may not add its own paired keys), refusals of a tampered binary, tampered SHA256SUMS,
  unsigned release, no verifier, untrusted key, a release URL without `--version`.
- `node-linux/test/update-e2e.sh TFLITE_DIR`: the whole flow in Docker (see the script's header);
  `GH_RELEASE=node-v0.1.0` also pushes and installs a real CI release.
