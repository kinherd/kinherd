#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Tests for backup.sh, in a throwaway Linux container (needs only a local Docker and the Alpine mirror for apk; no hub):
#   deploy/home/backup-test.sh
# A fake `docker` runs the in-container scripts locally against a fake volume (/data), and a fake `df` reports
# FAKE_TOTAL minus 1 GiB per archive, so the space rules can be tested with tiny files.
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
if [ "${1:-}" != --inside ]; then
  exec docker run --rm -v "$HERE:/src:ro" alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf \
    sh -c 'apk add --no-cache -q bash sqlite jq coreutils findutils util-linux tar gzip gawk >/dev/null 2>&1 || exit 9
           exec bash /src/backup-test.sh --inside'
fi

T=/t; mkdir -p $T/bin
cat > $T/bin/docker <<'EOF'
#!/bin/bash
# fake docker: inspect calls succeed; run executes the script with /data, /mirror and /work set up locally.
case "$1 $2" in
  "volume inspect"|"image inspect") exit 0 ;;
  "service inspect") case "$*" in *Image*) echo test-hub:1 ;; esac; exit 0 ;;
  "build "*) exit 0 ;;
esac
[ "$1" = run ] || exit 1; shift
envs=(); script=""
while [ $# -gt 0 ]; do
  case "$1" in
    -v) case "$2" in *:/mirror) rm -rf /mirror; ln -s "${2%:/mirror}" /mirror ;; esac; shift ;;
    -e) envs+=("$2"); shift ;;
    --user|--tmpfs|--network) shift ;;
    -*) ;;
    sh) shift; break ;;
    *) ;;
  esac
  shift
done
rm -rf /work; mkdir -p /work
case "$1" in -euc) script=$2 ;; *) script=$(cat) ;; esac
[ -n "${FAIL_RUN:-}" ] && case "$script" in *"$FAIL_RUN"*) exit 7 ;; esac
[ "$1" = -euc ] && exec env "${envs[@]}" sh -euc "$script"     # stdin stays the caller's (the archive)
exec env "${envs[@]}" sh -eu -c "$script"
EOF
cat > $T/bin/df <<'EOF'
#!/bin/bash
n=$(find "$BDIR" -maxdepth 1 -name 'ai-gateway-*-*.tar.gz' | wc -l)
echo Avail; echo $(( FAKE_TOTAL - n * 1073741824 ))
EOF
cat > $T/bin/logger <<'EOF'
#!/bin/bash
echo "$*" >> /t/logger.log
EOF
chmod +x $T/bin/*
export PATH=$T/bin:$PATH AIGW_BACKUP_CONF=/nonexistent
export BDIR=$T/backups AIGW_BACKUP_DIR=$T/backups AIGW_BACKUP_ALERT_CMD='echo "$1" >> /t/alerts.log'
GiB=1073741824

# fake hub volume: hub.db and two package versions with a valid .index.json
mkdir -p /data/packages/a/1 /data/packages/b/2
sqlite3 /data/hub.db "CREATE TABLE t(x); INSERT INTO t VALUES (1);"
for d in a/1 b/2; do
  head -c 4096 /dev/urandom > /data/packages/$d/blob.bin; echo '{}' > /data/packages/$d/manifest.json
  printf '{"files":[{"name":"blob.bin","sha256":"%s"}]}' "$(sha256sum /data/packages/$d/blob.bin | cut -d' ' -f1)" \
    > /data/packages/$d/.index.json
done

pass=0; fail=0
ok() { if eval "$2"; then pass=$((pass + 1)); echo "ok   $1"; else fail=$((fail + 1)); echo "FAIL $1"; fi; }
reset() { rm -rf "$BDIR" /t/alerts.log /t/logger.log; mkdir -p "$BDIR"; }
old() { # tag stamp: a valid old archive that lists the same packages
  local s=/t/old; rm -rf $s; mkdir -p $s; printf 'a/1\nb/2\n' > $s/packages.txt; echo x > $s/hub.db
  tar -czf "$BDIR/ai-gateway-$1-$2.tar.gz" -C $s packages.txt hub.db
}
# shellcheck disable=SC2034  # rc is read by ok()
run() { set +e; bash /src/backup.sh "$@" > /t/out.log 2>&1; rc=$?; set -e; }
count() { find "$BDIR" -maxdepth 1 -name 'ai-gateway-*-*.tar.gz' | wc -l; }

# 1. a normal run: small archive (blobs only in the mirror), success stamp, no leftovers
reset; export FAKE_TOTAL=$((100 * GiB)); run
ok "normal run exits 0" '[ $rc = 0 ]'
ok "one archive" '[ "$(count)" = 1 ]'
ok "blobs are not inline by default" '! tar -tzf "$BDIR"/ai-gateway-nightly-*.tar.gz | grep -q blob.bin'
ok "mirror holds both versions" '[ -f "$BDIR/packages/a/1/.complete" ] && [ -f "$BDIR/packages/b/2/.complete" ]'
ok "success stamp, no failure file" '[ -f "$BDIR/.last-success" ] && [ ! -f "$BDIR/.last-failure" ]'
ok "no .part or staging left" '! compgen -G "$BDIR/*.part" >/dev/null && ! compgen -G "$BDIR/.stage-*" >/dev/null'

# 2. retention across both tags: 5 old archives (nightly and predeploy) -> the newest 3 overall
reset; old nightly 20261101-010000; old predeploy 20261102-010000; old nightly 20261103-010000
old predeploy 20261104-010000; old nightly 20261105-010000; run --tag predeploy
ok "retention run exits 0" '[ $rc = 0 ]'
ok "keeps 3 archives in all" '[ "$(count)" = 3 ]'
ok "keeps the newest two old ones of either tag" '[ -f "$BDIR/ai-gateway-nightly-20261105-010000.tar.gz" ] && [ -f "$BDIR/ai-gateway-predeploy-20261104-010000.tar.gz" ]'

# 3. size cap: MAX_GB=0 -> only the newest archive stays
reset; old nightly 20261101-010000; old nightly 20261102-010000; AIGW_BACKUP_MAX_GB=0 run --force
ok "size cap keeps only the new archive" '[ $rc = 0 ] && [ "$(count)" = 1 ] && [ ! -f "$BDIR/ai-gateway-nightly-20261102-010000.tar.gz" ]'
ok "size cap still keeps the mirror the archive needs" '[ -d "$BDIR/packages/a/1" ]'

# 4. tight but enough after pruning to 1: 5 archives -> 8 GiB free of 13, floor 10
reset; for i in 1 2 3 4 5; do old nightly 2026110$i-010000; done
FAKE_TOTAL=$((13 * GiB)) run
ok "tight run succeeds after pruning" '[ $rc = 0 ] && grep -q "space is tight" /t/out.log'
ok "tight run ends with one archive" '[ "$(count)" = 1 ] && [ ! -f "$BDIR/ai-gateway-nightly-20261105-010000.tar.gz" ]'

# 5. not enough even with one archive: refuses, keeps the last archive, alerts
reset; old nightly 20261101-010000; old nightly 20261102-010000
FAKE_TOTAL=$((5 * GiB)) run
ok "refuses below the floor with exit 5" '[ $rc = 5 ]'
ok "keeps the newest old archive, writes nothing" '[ "$(count)" = 1 ] && [ -f "$BDIR/ai-gateway-nightly-20261102-010000.tar.gz" ]'
ok "failure file, journal line and alert" 'grep -q "not enough space" "$BDIR/.last-failure" && grep -q "user.err" /t/logger.log && grep -q FAILED /t/alerts.log'
ok "no success stamp" '[ ! -f "$BDIR/.last-success" ]'

# 6. a failure while writing the archive removes the .part
reset; mkdir -p $T/bin2; REAL_TAR=$(command -v tar); cat > $T/bin2/tar <<EOF
#!/bin/bash
for a; do case "\$a" in -czf) for b; do case "\$b" in *.part) echo partial > "\$b"; exit 2 ;; esac; done ;; esac; done
exec $REAL_TAR "\$@"
EOF
chmod +x $T/bin2/tar; PATH=$T/bin2:$PATH run
ok "write failure exits non-zero" '[ $rc != 0 ]'
ok "write failure leaves no .part and no archive" '! compgen -G "$BDIR/*.part" >/dev/null && [ "$(count)" = 0 ]'
ok "write failure alerts" 'grep -q "writing ai-gateway-nightly" /t/alerts.log'

# 7. leftovers of a killed run are removed at the start; a failed verification keeps .bad and alerts
reset; echo junk > "$BDIR/ai-gateway-nightly-20261101-010000.tar.gz.part"; mkdir "$BDIR/.stage-x"
FAIL_RUN='archive hub.db' run
ok "leftover .part and staging removed" '[ ! -e "$BDIR/ai-gateway-nightly-20261101-010000.tar.gz.part" ] && [ ! -e "$BDIR/.stage-x" ]'
ok "failed verification: .bad kept, alert sent" '[ $rc != 0 ] && compgen -G "$BDIR/*.bad" >/dev/null && grep -q "verification failed" /t/alerts.log'

# 8. inline mode still puts the blobs in the archive, and its estimate counts them
reset; AIGW_BACKUP_PACKAGES_INLINE=1 run
ok "inline archive holds the blobs" '[ $rc = 0 ] && tar -tzf "$BDIR"/ai-gateway-nightly-*.tar.gz | grep -q "packages/a/1/blob.bin"'

# 9. today's nightly exists -> nothing to do
run
ok "second nightly the same day is a no-op" '[ $rc = 0 ] && grep -q "nothing to do" /t/out.log && [ "$(count)" = 1 ]'

# 10. growth alarm: a new archive over 2x the previous (> 1 MB) one fails with exit 6 and prunes nothing
reset; s=/t/big; rm -rf $s; mkdir -p $s; printf 'a/1\nb/2\n' > $s/packages.txt; head -c 1100000 /dev/urandom > $s/hub.db
tar -czf "$BDIR/ai-gateway-nightly-20261101-010000.tar.gz" -C $s packages.txt hub.db
head -c 3000000 /dev/urandom > /data/packages/a/1/blob.bin   # the new archive inlines a 3 MB blob
printf '{"files":[{"name":"blob.bin","sha256":"%s"}]}' "$(sha256sum /data/packages/a/1/blob.bin | cut -d' ' -f1)" > /data/packages/a/1/.index.json
AIGW_BACKUP_PACKAGES_INLINE=1 AIGW_BACKUP_KEEP=1 run
ok "growth over 2x fails with exit 6" '[ $rc = 6 ] && grep -q "more than 2x" /t/alerts.log'
ok "growth alarm keeps the previous and the new archive" '[ "$(count)" = 2 ] && [ ! -f "$BDIR/.last-success" ]'
AIGW_BACKUP_PACKAGES_INLINE=1 AIGW_BACKUP_KEEP=1 AIGW_BACKUP_ACCEPT_GROWTH=1 run --force
ok "accepted growth prunes as usual" '[ $rc = 0 ] && [ "$(count)" = 1 ]'

# 11. a generated key pepper is named, never copied
reset; run
ok "no pepper file, no warning" '[ $rc = 0 ] && ! grep -q "/data/pepper" /t/out.log'
echo generated-pepper-0123456789abcdef > /data/pepper; run --force
# shellcheck disable=SC2034  # read by ok()
manifest=$(tar -xzOf "$(find "$BDIR" -name 'ai-gateway-nightly-*.tar.gz' | sort | tail -1)" MANIFEST.txt)
ok "a generated pepper gives a warning" '[ $rc = 0 ] && grep -q "WARNING: /data/pepper" /t/out.log'
ok "the manifest names it as not included" 'sed -n "/^NOT included:/,/^restore:/p" <<<"$manifest" | grep -q "/data/pepper"'
ok "the pepper is not in the archive" '! find "$BDIR" -name "*.tar.gz" -exec tar -xzOf {} \; | grep -q generated-pepper'
ok "and is not taken for a package" '[ "$(cat "$BDIR/.store-list")" = "$(printf "a/1\nb/2")" ]'
rm /data/pepper

echo "backup.sh: $pass passed, $fail failed"
[ "$fail" = 0 ] || { echo "--- last output"; cat /t/out.log; exit 1; }
