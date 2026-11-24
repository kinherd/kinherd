# Security policy

## Reporting a vulnerability

Please report security problems privately. Do not open a public issue, pull request or discussion for them.

- **GitHub private vulnerability reporting** (preferred, planned for the public repository): open the repository's
  *Security* tab and choose *Report a vulnerability*. Only the maintainers see the report.
- **The project website**: the contact form named in `/.well-known/security.txt` on the project site
  (https://kinherd.dev/.well-known/security.txt, RFC 9116). The site's security page explains the form: start the message
  with "Security", describe the issue briefly and leave an e-mail address for the reply. There is no public
  security e-mail address.

Include what you can: the affected component and version (or commit), the steps or a proof of concept, the impact
you expect, and whether the problem is already public. Do not include anyone else's data, keys or tokens, and do
not test against hubs or devices you do not own.

## Scope

In scope: the code in this repository.

| Component | Path |
|---|---|
| Hub (server, dashboard, APIs, registry, release distribution) | `server/` |
| Linux and macOS node, its installer and updater | `node-linux/` |
| MQTT bridge | `mqtt-bridge/` |
| Android app (node and client UI) | `app/` |
| Android client library | `client/`, `bc-ed25519/` |
| SDKs, including end-to-end sealing | `sdk/js/`, `sdk/python/` |
| Protocol and format specs (node protocol, sealing, model packages) | `docs/` |
| Deploy examples | `deploy/` |

Examples of what we want to hear about: authentication or key-scope bypass, a node or client reaching data or
models it should not, a way to make a hub, node or installer accept an unsigned or tampered release, recipe,
trust update or model package, breaking end-to-end sealing, pairing without the code or approval, injection or
cross-site issues in the dashboard, and secrets showing up in logs.

Out of scope: problems that need an already compromised hub host, node or phone; denial of service by sheer
traffic volume; third-party models, runtimes and dependencies themselves (report those upstream, but tell us if
our use of them is the problem); missing hardening headers without a concrete attack; deployments that do not
follow the documented setup (for example a hub exposed without TLS).

## Supported versions

Only the latest release of each component gets security fixes (hub, node and app releases are separate). There
are no long-term support branches; the fix ships in a new release, and the hub can push node updates itself.

## What to expect

This project is run by a single maintainer, so the promises are modest:

- an acknowledgement within **7 days**;
- an assessment (accepted or not, and how severe) after that, as soon as it is understood;
- updates while a fix is in progress, and credit in the release notes if you want it.

There is no service-level agreement beyond the acknowledgement.

## Coordinated disclosure

Please give us a reasonable time to ship a fix before you publish: we aim for 90 days from the report, sooner for
a fix that is ready, and we will agree on a date with you. When the fix is released we publish an advisory (GitHub
security advisory, and a CVE where it applies) and credit the reporter unless they prefer not to be named. If a
problem is already being exploited, we may publish earlier, with mitigations.

## Signed releases and the trust root

Releases, seed recipes, trust updates and model packages are signed with Ed25519 publisher keys; nothing that a
hub, node or installer runs or installs is trusted on the strength of TLS or the download location alone.

- Every node release ships `SHA256SUMS` and a detached `SHA256SUMS.sig`, and a signed release manifest. The hub
  checks the signatures on upload; `install.sh` checks `SHA256SUMS.sig` again on the device and refuses downgrades,
  and nodes verify the signed manifest before they update.
- To check a download by hand: `kinherd release verify-sums -pub publisher.pub DIR`, or with OpenSSL 3 as described
  in [docs/UPDATES.md](docs/UPDATES.md) ("Signed SHA256SUMS"); then `sha256sum -c SHA256SUMS`.
- The project's publisher public key (`kinherd-release`, keyId `9f0a19140a5e6b4f`) and the Android signing
  certificate are listed in [docs/RELEASE-KEYS.md](docs/RELEASE-KEYS.md), with how to verify a release. Trust in a
  new key is added and old keys are retired only by signed trust updates, so a device that already trusts the
  project key keeps verifying across a key change.
- `server/seed/keys/dev-publisher.pub` (keyId `9f5f41fe560113f7`) and the test fixtures are development keys for
  tests and local setups; hubs and `install.sh` do not trust the DEV key by default. Do not trust it in production.
- Android APKs are signed with the project's app signing key: compare `apksigner verify --print-certs` with the
  certificate SHA-256 in [docs/RELEASE-KEYS.md](docs/RELEASE-KEYS.md).

A report that the signing or trust chain can be bypassed is always in scope and treated as high severity.

## Bug bounty

There is no bug bounty and no payment for reports. We are grateful for them all the same.
