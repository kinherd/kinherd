#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Signs seed/recipes/*.yaml with a publisher key (default: the DEV key; see docs/RECIPES.md, "Keys").
#
# The private key is kept outside git, by default in tools/secrets/dev-publisher.key (override with AIGW_DEV_KEY, or
# KINHERD_SEED_KEY for another key such as the project's release key). Its public half is copied to
# seed/keys/dev-publisher.pub for the DEV key, or seed/keys/<name>.pub for KINHERD_SEED_KEY (<name>: the key file's
# name without .key), so the hub seeds recipes signed by it (seed.SeedKeys). If the DEV
# key does not exist yet it is generated, so a fresh clone can produce its own DEV key. Another key must exist: it
# is never generated here. Real release keys are kept offline and never touch this repository.
set -eu
cd "$(dirname "$0")/.."
KEY="${KINHERD_SEED_KEY:-${AIGW_DEV_KEY:-../tools/secrets/dev-publisher.key}}"
if [ ! -f "$KEY" ]; then
  [ -z "${KINHERD_SEED_KEY:-}" ] || { echo "sign-seeds: $KEY not found" >&2; exit 1; }
  go run ./cmd/kinherd keygen -out "$(dirname "$KEY")" -name "$(basename "$KEY" .key)"
fi
PUB=seed/keys/dev-publisher.pub
[ -z "${KINHERD_SEED_KEY:-}" ] || PUB=seed/keys/$(basename "$KEY" .key).pub
cp "${KEY%.key}.pub" "$PUB"
go run ./cmd/kinherd sign -key "$KEY" seed/recipes/*.yaml
go run ./cmd/kinherd verify -pub "$PUB" seed/recipes/*.yaml
