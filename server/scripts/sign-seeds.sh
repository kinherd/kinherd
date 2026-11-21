#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Signs seed/recipes/*.yaml with the DEV publisher key (DEV ONLY; see docs/RECIPES.md, "Keys").
#
# The private key is kept outside git, in tools/secrets/dev-publisher.key (override with AIGW_DEV_KEY). If it does
# not exist yet it is generated, and seed/keys/dev-publisher.pub is replaced by its public half, so a fresh clone
# can produce its own DEV key. Real recipes are signed with a publisher key that never touches this repository.
set -eu
cd "$(dirname "$0")/.."
KEY="${AIGW_DEV_KEY:-../tools/secrets/dev-publisher.key}"
if [ ! -f "$KEY" ]; then
  go run ./cmd/kinherd keygen -out "$(dirname "$KEY")" -name "$(basename "$KEY" .key)"
fi
cp "${KEY%.key}.pub" seed/keys/dev-publisher.pub
go run ./cmd/kinherd sign -key "$KEY" seed/recipes/*.yaml
go run ./cmd/kinherd verify -pub seed/keys/dev-publisher.pub seed/recipes/*.yaml
