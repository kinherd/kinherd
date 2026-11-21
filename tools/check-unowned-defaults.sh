#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Fails when code, scripts, workflows or build files fetch from (or default to) a Kinherd namespace that is not yet
# confirmed in use for releases: subdomains of kinherd.dev (the apex serves the site and is allowed), kinherd.com,
# the GitHub organisation github.com/kinherd, ghcr.io/kinherd
# and raw.githubusercontent.com/kinherd. Until the maintainer confirms they are owned, a default pointing there could
# download someone else's files (and tools/release-to-hub.sh would sign them with the release key).
#
#   tools/check-unowned-defaults.sh [ROOT]      exit 1 and "path:line: text" for every hit
#
# Allowed: prose (Markdown, MDX, docs/, the website's docs content), comment lines (#, //, /*, *, <!--), Go import
# and module paths (kinherd.dev/hub/... is a module path, not a download), and the export templates (they run only
# in the exported repository, which lives in that organisation). The migration release removes this check in the
# same commit that switches the defaults (docs/private/KINHERD-MIGRATION.md).
set -euo pipefail
root=${1:-$(git rev-parse --show-toplevel)}
cd "$root"
# shellcheck disable=SC2016 # the Perl program is single-quoted on purpose
hits=$(git ls-files -z -- . \
  ':!*.md' ':!*.mdx' ':!docs/**' ':!website/src/content/**' ':!tools/oss-export/templates/**' \
  ':!tools/check-unowned-defaults.sh' ':!tools/brand/**' ':!**/testdata/**' \
  | xargs -0 perl -e '
      # The apex https://kinherd.dev is owned and serves the project site (registered and verified on the GitHub
      # organisation, 2026-11-21), so it is allowed. Its subdomains, kinherd.com and the GitHub/GHCR namespaces stay
      # blocked until the migration release publishes releases there.
      my $re = qr{(?:https?://(?:[\w-]+\.)+kinherd\.dev\b|https?://(?:[\w-]+\.)*kinherd\.com\b|\b(?:[\w-]+\.)*kinherd\.com\b|\bgithub\.com/kinherd\b|\bghcr\.io/kinherd\b|\bgithubusercontent\.com/kinherd\b)}i;
      for my $f (@ARGV) {
        next if -l $f || !-f $f || -B $f;
        open(my $fh, "<", $f) or next;
        while (my $l = <$fh>) {
          next unless $l =~ $re;
          next if $l =~ m{^\s*(?:#|//|/\*|\*|<!--)};
          chomp $l; $l =~ s/^\s+//;
          print "$f:$.: $l\n";
        }
        close $fh;
      }')
if [ -n "$hits" ]; then
  printf '%s\n' "$hits"
  echo "check-unowned-defaults: executable references to an unowned Kinherd namespace (above); keep the value required or configurable until the migration release" >&2
  exit 1
fi
echo "check-unowned-defaults: clean"
