# Contributing

Thank you for helping. Every contribution needs one thing: a DCO sign-off on each commit. There is no CLA.

## Licences in this repository

| Part | Licence |
|---|---|
| All code: hub `server/`, deploy examples `deploy/`, node `node-linux/`, MQTT bridge `mqtt-bridge/`, Android app `app/`, client library `client/`, `bc-ed25519/`, SDKs `sdk/js/` and `sdk/python/`, `tools/`, `website/` | Apache-2.0 (root `LICENSE`) |
| Specs in `docs/` (`NODE_PROTOCOL.md`, `E2E.md`, `MODEL_PACKAGE.md`, `docs/examples/`) | Apache-2.0 |
| Other prose docs in `docs/` | CC-BY-4.0 (`docs/LICENSE`) |

Every source file names its licence in a one-line `SPDX-License-Identifier` header; new files need one too
(`tools/spdx/apply.sh` adds it, CI checks it with `tools/spdx/check.sh`). Files that cannot carry a header are
annotated in `REUSE.toml`. Third-party notices are in `NOTICE`.

## Inbound = outbound

Your contribution is licensed under the licence of the part it lands in, the same licence everyone receives it
under: Apache-2.0 for code (section 5 of the licence, "Submission of Contributions"), CC-BY-4.0 for prose docs. You
keep your copyright; nothing is assigned, and the project gets no other rights than every other user has.

## Sign off every commit (DCO)

Every commit needs a `Signed-off-by:` line with your name and e-mail, which certifies the Developer Certificate
of Origin 1.1 (https://developercertificate.org/): you wrote the change, or have the right to submit it under the
project's licence.

```sh
git commit -s -m "hub: fix the quota reset at midnight"
```

To add a missing sign-off to the last commit: `git commit --amend -s`. For several commits:
`git rebase --signoff main`. The sign-off must match the commit author. The `dco` check
(`scripts/check-dco.sh`) runs on every pull request.

## Pull requests

- One topic per pull request, with tests for behaviour changes.
- Run the tests of the parts you changed (`go test ./...` in each Go module, `./gradlew test`, `pnpm test` in
  `website/`).
- For a change in the hub, also run its tests with the race detector: `scripts/race-shard.sh all`, as CI does (it
  leaves out SQLite's translated C code, which makes it several times faster than `go test -race ./...`).
- For a change in what hub and node say to each other, run `scripts/joint-test.sh`: the real hub and the real node
  on your computer, without Docker or a model.
- Keep personal data, hostnames and keys out of code, tests and commit messages. `scripts/check-public.sh`
  runs in CI.
- Security problems: do not open a public issue; see [SECURITY.md](SECURITY.md) (private reporting, what to expect,
  how to verify signed releases).
