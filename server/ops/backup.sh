#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Back up the hub's data volume on the Docker host (run there, as a docker-group user):
#   ~/ai-gateway/ops/backup.sh [--tag nightly|predeploy] [--force]
# Steps:
#  0. Space check. Estimate what this run writes: the hub.db snapshot twice (staging and archive), the package
#     versions not mirrored yet, and the blobs again with AIGW_BACKUP_PACKAGES_INLINE=1. If the free space after
#     that would drop below the floor (AIGW_BACKUP_FLOOR_GB, default 10), the run is "tight". It first prunes the
#     archives down to the newest one and the mirror to what that one needs. If it is still below the floor, it
#     refuses to start (exit 5), with an alert. It never deletes the last archive to make room.
#  1. Take a consistent SQLite snapshot of /data/hub.db (VACUUM INTO, safe while the hub runs) in a throwaway
#     sqlite3 container that runs as the hub's uid. Run PRAGMA integrity_check on it, and fail unless it says "ok".
#  2. Mirror the package store into $BACKUP_DIR/packages/<id>/<version>/. Versions never change in place, so each
#     one is copied once and checked against its .index.json sha256 list. With AIGW_BACKUP_PACKAGES_INLINE=1 the
#     blobs also go into every archive. That is off by default: model packages are GB-sized and incompressible, so
#     every archive would carry all of them again (two 2.9 GB model versions make each archive about 6 GB).
#  3. Write $BACKUP_DIR/ai-gateway-<tag>-<UTC date>.tar.gz: hub.db, the audit JSONL (if AIGW_AUDIT_JSONL is set on
#     the service), packages.txt (the id/version list it needs from the mirror), the package manifests, and
#     MANIFEST.txt. It is written as .part and renamed when complete. Then re-extract hub.db from the finished
#     archive and check its integrity again.
#  4. Retention, across both tags: keep the newest $KEEP archives (default 3), then drop the oldest while the
#     archives plus the mirror use more than AIGW_BACKUP_MAX_GB (default 8). In a tight run keep 1. The newest
#     archive is always kept. Then drop mirrored packages that no kept archive needs. Other files in $BACKUP_DIR
#     (for example the manual hub-*.db copies) are left alone.
#     Growth alarm first: when the new archive is more than twice the size of the previous one (and that one is
#     over 1 MB), nothing is pruned and the run fails (exit 6) with an alert; the new archive stays. Check what
#     got in, then re-run with AIGW_BACKUP_ACCEPT_GROWTH=1 (e.g. --force) if the growth is meant.
#  5. Run the OFF-SITE HOOK (AIGW_BACKUP_OFFSITE_CMD), if set.
# On any failure (also a stop by signal) the .part file and the staging directory are removed, the reason goes to
# $BACKUP_DIR/.last-failure and to the journal at priority err, and AIGW_BACKUP_ALERT_CMD runs, if set:
#   bash -c "$AIGW_BACKUP_ALERT_CMD" alert <message>       e.g. curl -fsS -d "$1" https://ntfy.example/topic
# Leftover .part files and staging directories from an earlier killed run are removed at the start.
# A nightly run exits 0 without doing anything when today's nightly archive already exists (unless --force). That
# lets the systemd timer and the cron fallback both be scheduled. It exits non-zero on any failure. Output goes to
# stdout/stderr, which reaches the journal under systemd (or systemd-cat from cron).
# The archive holds the credits ledger and the ticket signing private key, so it is written 0600.
# The admin key and the key pepper are NOT in it (see docs/SERVER.md "Backup and restore"). In a Swarm install both are
# Docker secrets; a hub that was started without a pepper keeps its own in /data/pepper, and then the run warns.
# Settings: environment, or ~/.config/ai-gateway/backup.env (KEY=value lines).
set -euo pipefail
umask 077

CONF=${AIGW_BACKUP_CONF:-$HOME/.config/ai-gateway/backup.env}
# shellcheck disable=SC1090
[ -f "$CONF" ] && . "$CONF"

BACKUP_DIR=${AIGW_BACKUP_DIR:-$HOME/ai-gateway/backups}
VOLUME=${AIGW_BACKUP_VOLUME:-ai-gateway_ai-gateway-data}
SERVICE=${AIGW_BACKUP_SERVICE:-ai-gateway_hub}
KEEP=${AIGW_BACKUP_KEEP:-3}
MAX_GB=${AIGW_BACKUP_MAX_GB:-8}
FLOOR_GB=${AIGW_BACKUP_FLOOR_GB:-10}
PACKAGES_INLINE=${AIGW_BACKUP_PACKAGES_INLINE:-0}
ALERT_CMD=${AIGW_BACKUP_ALERT_CMD:-}
ACCEPT_GROWTH=${AIGW_BACKUP_ACCEPT_GROWTH:-0}
HUB_UID=65532                                   # the hub image's nonroot user; owns every file in the volume
# ---- OFF-SITE HOOK (target not decided yet: NAS, R2 or B2) ------------------------------------------------------
# A shell command run as: bash -c "$AIGW_BACKUP_OFFSITE_CMD" offsite <archive> <packages-mirror-dir>
# It must encrypt before the data leaves the box, e.g. in backup.env:
#   AIGW_BACKUP_OFFSITE_CMD='age -r age1... -o "$1.age" "$1" && rclone copy "$1.age" b2:aigw/ && rm "$1.age" &&
#                            rclone sync "$2" b2:aigw/packages'
# Empty = no off-site copy (the default today). A failing hook makes the run fail; the local archive stays.
OFFSITE_CMD=${AIGW_BACKUP_OFFSITE_CMD:-}
# ------------------------------------------------------------------------------------------------------------------
TOOLS_BASE=alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
TOOLS_DOCKERFILE="FROM $TOOLS_BASE
RUN apk add --no-cache sqlite jq"
TOOLS_IMAGE="aigw-backup-tools:$(printf '%s' "$TOOLS_DOCKERFILE" | sha256sum | cut -c1-12)"
DOCKER=${AIGW_BACKUP_DOCKER:-docker}            # the docker CLI

TAG=nightly; FORCE=0
while [ $# -gt 0 ]; do
  case "$1" in
    --tag) TAG=${2:?--tag needs a value}; shift ;;
    --force) FORCE=1 ;;
    -h|--help) sed -n '3,36p' "$0"; exit 0 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
  shift
done
case "$TAG" in nightly|predeploy) ;; *) echo "--tag must be nightly or predeploy" >&2; exit 2 ;; esac
case "$KEEP$MAX_GB$FLOOR_GB" in *[!0-9]*|"") echo "AIGW_BACKUP_KEEP, _MAX_GB and _FLOOR_GB must be whole numbers" >&2; exit 2 ;; esac
[ "$KEEP" -ge 1 ] || { echo "AIGW_BACKUP_KEEP must be at least 1" >&2; exit 2; }

log() { echo "ai-gateway-backup[$TAG]: $*"; }
FAIL_MSG=""
die() { FAIL_MSG="$*"; echo "ai-gateway-backup[$TAG]: FAILED: $*" >&2; exit 1; }
die5() { FAIL_MSG="$*"; echo "ai-gateway-backup[$TAG]: FAILED: $*" >&2; exit 5; }
die6() { FAIL_MSG="$*"; echo "ai-gateway-backup[$TAG]: FAILED: $*" >&2; exit 6; }

STAGE=""; OUT=""
on_exit() {
  local rc=$?
  trap - EXIT
  [ -n "$STAGE" ] && rm -rf "$STAGE"
  [ -n "$OUT" ] && rm -f "$OUT.part"
  if [ "$rc" != 0 ]; then
    local msg
    msg="ai-gateway backup ($TAG) on $(hostname) FAILED (exit $rc): ${FAIL_MSG:-see the journal}"
    { date -u +%Y-%m-%dT%H:%M:%SZ; echo "$msg"; } > "$BACKUP_DIR/.last-failure" 2>/dev/null || true
    logger -p user.err -t ai-gateway-backup "$msg" 2>/dev/null || true
    if [ -n "$ALERT_CMD" ]; then bash -c "$ALERT_CMD" alert "$msg" || echo "alert hook failed" >&2; fi
  fi
  exit "$rc"
}
trap on_exit EXIT
trap 'FAIL_MSG=${FAIL_MSG:-stopped by a signal}; exit 143' TERM INT HUP

mkdir -p "$BACKUP_DIR/packages"
chmod 700 "$BACKUP_DIR"
exec 9>"$BACKUP_DIR/.lock"
flock -n 9 || die "another backup is running"

# Holding the lock: nothing else writes here, so .part files and staging dirs left by a killed run are stale.
for f in "$BACKUP_DIR"/ai-gateway-*.tar.gz.part "$BACKUP_DIR"/.stage-*; do
  [ -e "$f" ] || continue
  log "removing leftover $(basename "$f") from an earlier run"; rm -rf "$f"
done

STAMP=$(date -u +%Y%m%d-%H%M%S)
if [ "$TAG" = nightly ] && [ "$FORCE" = 0 ] && compgen -G "$BACKUP_DIR/ai-gateway-nightly-${STAMP%%-*}-*.tar.gz" >/dev/null; then
  log "today's nightly archive already exists; nothing to do"
  exit 0
fi

GiB=$((1024 * 1024 * 1024))
avail() { df -B1 --output=avail "$BACKUP_DIR" | tail -1 | tr -d ' '; }
archives() {   # full paths, newest first, both tags (the name ends in <UTC date>-<time>.tar.gz)
  find "$BACKUP_DIR" -maxdepth 1 -name 'ai-gateway-*-*.tar.gz' -printf '%f\n' |
    awk -F- -v d="$BACKUP_DIR" '{print $(NF-1) "-" $NF " " d "/" $0}' | sort -r | cut -d' ' -f2-
}
used() { du -sbc "$BACKUP_DIR"/packages "$BACKUP_DIR"/ai-gateway-*-*.tar.gz 2>/dev/null | tail -1 | cut -f1; }
# Keep the newest $1 archives, then drop the oldest while archives + mirror exceed MAX_GB; never the newest one.
retain() {
  local keep=$1 n=0 a
  local -a all
  mapfile -t all < <(archives)
  for a in "${all[@]}"; do
    n=$((n + 1)); [ "$n" -le "$keep" ] && continue
    log "pruning $(basename "$a") (keeping $keep)"; rm -f "$a"
  done
  mapfile -t all < <(archives)
  while [ "${#all[@]}" -gt 1 ] && [ "$(used)" -gt $((MAX_GB * GiB)) ]; do
    log "pruning $(basename "${all[-1]}") (backups use more than ${MAX_GB} GB)"; rm -f "${all[-1]}"
    unset 'all[-1]'
  done
  [ "$(used)" -gt $((MAX_GB * GiB)) ] && log "WARNING: the package mirror alone is above ${MAX_GB} GB ($(du -sh "$BACKUP_DIR/packages" | cut -f1)); retire old package versions in the hub"
  local needed rel d
  needed=$(for a in "$BACKUP_DIR"/ai-gateway-*-*.tar.gz; do [ -f "$a" ] && tar -xzOf "$a" packages.txt; done; cat "${STORE_LIST:-/dev/null}" 2>/dev/null) || true
  needed=$(sort -u <<<"$needed")
  for d in "$BACKUP_DIR"/packages/*/*/; do
    [ -d "$d" ] || continue
    rel=${d#"$BACKUP_DIR/packages/"}; rel=${rel%/}
    if ! grep -qxF "$rel" <<<"$needed"; then log "pruning mirrored package $rel"; rm -rf "$d"; fi
  done
  find "$BACKUP_DIR/packages" -mindepth 1 -maxdepth 1 -type d -empty -delete
}

$DOCKER volume inspect "$VOLUME" >/dev/null 2>&1 || die "docker volume $VOLUME not found"
if ! $DOCKER image inspect "$TOOLS_IMAGE" >/dev/null 2>&1; then
  log "building $TOOLS_IMAGE from $TOOLS_BASE"
  printf '%s\n' "$TOOLS_DOCKERFILE" | $DOCKER build -q -t "$TOOLS_IMAGE" - >/dev/null || die "cannot build $TOOLS_IMAGE"
fi

HUB_IMAGE=$($DOCKER service inspect "$SERVICE" --format '{{.Spec.TaskTemplate.ContainerSpec.Image}}' 2>/dev/null || echo "unknown (service $SERVICE not found)")
AUDIT=$($DOCKER service inspect "$SERVICE" --format '{{range .Spec.TaskTemplate.ContainerSpec.Env}}{{println .}}{{end}}' 2>/dev/null \
  | sed -n 's/^AIGW_AUDIT_JSONL=//p' | head -1 || true)
case "$AUDIT" in
  "") ;;
  /data/*) ;;
  *) log "WARNING: AIGW_AUDIT_JSONL=$AUDIT is outside the volume; it is not backed up"; AUDIT="" ;;
esac

# 0. Space check. "<bytes> db" for hub.db (+wal) and the audit file, "<bytes> <id>/<version>" per version, and
#    "0 pepper" when the volume holds a generated key pepper.
SIZES=$($DOCKER run --rm -i --network none -v "$VOLUME:/data:ro" -e AUDIT="$AUDIT" "$TOOLS_IMAGE" sh -eus <<'SH'
  s=0; for f in /data/hub.db /data/hub.db-wal "$AUDIT"; do [ -n "$f" ] && [ -f "$f" ] && s=$((s + $(stat -c %s "$f"))); done
  echo "$s db"
  if [ -f /data/pepper ]; then echo "0 pepper"; fi
  cd /data/packages 2>/dev/null || exit 0
  for d in */*/; do d=${d%/}; [ -f "$d/.index.json" ] && echo "$(du -sb "$d" | cut -f1) $d"; done
  exit 0
SH
) || die "cannot measure the volume"
STORE_LIST="$BACKUP_DIR/.store-list"
awk '$2 ~ /\// {print $2}' <<<"$SIZES" > "$STORE_LIST"
PEPPER_NOTE=""
if grep -qx "0 pepper" <<<"$SIZES"; then
  PEPPER_NOTE="
                This hub's volume holds a generated pepper, /data/pepper: copy it there too."
  log "WARNING: /data/pepper (the key pepper this hub generated) is not in the archive; keep a copy in the password manager"
fi
estimate=$(awk -v inline="$PACKAGES_INLINE" -v dir="$BACKUP_DIR/packages" '
  $2 == "db" { e += 2 * $1; next }
  $2 !~ /\// { next }
  { if (inline == 1) e += $1
    if ((getline line < (dir "/" $2 "/.complete")) < 0) e += $1; close(dir "/" $2 "/.complete") }
  END { printf "%d", e + 64 * 1024 * 1024 }' <<<"$SIZES")
floor=$((FLOOR_GB * GiB))
TIGHT=0
if [ $(( $(avail) - estimate )) -lt "$floor" ]; then
  TIGHT=1
  log "space is tight: $(( $(avail) / 1024 / 1024 )) MB free, this run needs about $((estimate / 1024 / 1024)) MB, floor ${FLOOR_GB} GB; keeping only the newest archive"
  retain 1
  left=$(( $(avail) - estimate ))
  [ "$left" -ge "$floor" ] || die5 "not enough space on $BACKUP_DIR: $(( $(avail) / 1024 / 1024 )) MB free, needs about $((estimate / 1024 / 1024)) MB plus the ${FLOOR_GB} GB floor; nothing written"
fi
log "space ok: $(( $(avail) / 1024 / 1024 )) MB free, this run needs about $((estimate / 1024 / 1024)) MB"

STAGE=$(mktemp -d "$BACKUP_DIR/.stage-$STAMP-XXXX")

# 1. SQLite snapshot. The volume is mounted read-write because a WAL reader must be able to use hub.db-shm. The
#    container runs as the hub's uid, so any -wal/-shm file sqlite creates keeps the hub's ownership. The source
#    database is never written. The container reads its script from stdin and streams the snapshot out as a tar.
log "snapshot of hub.db from $VOLUME (hub image: $HUB_IMAGE)"
$DOCKER run --rm -i --network none --user "$HUB_UID:$HUB_UID" --tmpfs "/work:rw,size=2g,uid=$HUB_UID,mode=0700" \
  -v "$VOLUME:/data" -e AUDIT="$AUDIT" "$TOOLS_IMAGE" sh -eus <<'SH' | tar -C "$STAGE" -xf - || die "snapshot or integrity_check failed"
sqlite3 -bail /data/hub.db "VACUUM INTO '/work/hub.db'" >&2
r=$(sqlite3 /work/hub.db "PRAGMA integrity_check")
[ "$r" = ok ] || { echo "integrity_check on snapshot: $r" >&2; exit 3; }
sqlite3 /work/hub.db "SELECT 'sqlite ' || sqlite_version() || ', ' || count(*) || ' tables' FROM sqlite_master WHERE type='table'" > /work/sqlite.txt
set -- hub.db sqlite.txt
if [ -n "$AUDIT" ] && [ -f "$AUDIT" ]; then cp "$AUDIT" /work/audit.jsonl; set -- "$@" audit.jsonl; fi
tar -C /work -cf - "$@"
SH
[ -s "$STAGE/hub.db" ] || die "empty snapshot"
log "snapshot integrity_check ok ($(cat "$STAGE/sqlite.txt"))"

# 2. Package mirror. Root is needed to read the 0750 store and to hand the copies to this user; the volume is
#    read-only for this step.
log "syncing package mirror $BACKUP_DIR/packages"
$DOCKER run --rm -i --network none -v "$VOLUME:/data:ro" -v "$BACKUP_DIR/packages:/mirror" \
  -e OWNER="$(id -u):$(id -g)" "$TOOLS_IMAGE" sh -eus <<'SH' > "$STAGE/packages.txt" || die "package mirror failed"
trap 'rm -rf /mirror/.incoming; chown -R "$OWNER" /mirror' EXIT
cd /data/packages
for d in */*/; do
  d=${d%/}
  [ -d "$d" ] || continue
  [ -f "$d/.index.json" ] || { echo "skipping $d: no .index.json (upload in progress?)" >&2; continue; }
  echo "$d"
  [ -f "/mirror/$d/.complete" ] && continue
  tmp="/mirror/.incoming/$d"; rm -rf "$tmp"; mkdir -p "$tmp"; cp -a "$d/." "$tmp/"
  ( cd "$tmp" && jq -r '.files[] | "\(.sha256)  \(.name)"' .index.json | sha256sum -c >/dev/null ) \
    || { echo "sha256 mismatch while mirroring $d" >&2; exit 4; }
  mkdir -p "/mirror/${d%/*}"; rm -rf "/mirror/$d"; mv "$tmp" "/mirror/$d"; touch "/mirror/$d/.complete"
  echo "mirrored $d" >&2
done
SH
while read -r d; do
  mkdir -p "$STAGE/packages-meta/$d"
  cp "$BACKUP_DIR/packages/$d/manifest.json" "$BACKUP_DIR/packages/$d/.index.json" "$STAGE/packages-meta/$d/"
done < "$STAGE/packages.txt"
log "packages: $(wc -l < "$STAGE/packages.txt") versions ($(du -sh "$BACKUP_DIR/packages" | cut -f1) mirrored)"

# 3. Archive.
cat > "$STAGE/MANIFEST.txt" <<EOF
ai-gateway hub backup
created:        $(date -u +%Y-%m-%dT%H:%M:%SZ) on $(hostname)
tag:            $TAG
hub image:      $HUB_IMAGE
volume:         $VOLUME
hub.db:         $(stat -c %s "$STAGE/hub.db") bytes, integrity_check ok, $(cat "$STAGE/sqlite.txt")
audit.jsonl:    ${AUDIT:-not configured (the audit table is inside hub.db)}
packages:       $(if [ "$PACKAGES_INLINE" = 1 ]; then echo "inline under packages/"; else echo "listed in packages.txt; blobs in the mirror $BACKUP_DIR/packages"; fi)
NOT included:   the admin key and the key pepper (Swarm: the Docker secrets ai_gateway_admin_key and
                ai_gateway_key_pepper). Without the pepper, every API key in hub.db is useless. Keep both in
                the password manager.$PEPPER_NOTE
restore:        docs/SERVER.md "Backup and restore"
EOF
rm -f "$STAGE/sqlite.txt"
NAME="ai-gateway-$TAG-$STAMP.tar.gz"
OUT="$BACKUP_DIR/$NAME"
members=(MANIFEST.txt hub.db packages.txt packages-meta)
[ -f "$STAGE/audit.jsonl" ] && members+=(audit.jsonl)
if [ "$PACKAGES_INLINE" = 1 ]; then          # hard links: same filesystem, no extra space
  while read -r d; do
    mkdir -p "$STAGE/packages/${d%/*}"; cp -al "$BACKUP_DIR/packages/$d" "$STAGE/packages/$d"
  done < "$STAGE/packages.txt"
  members+=(packages)
fi
tar -czf "$OUT.part" --exclude .complete -C "$STAGE" "${members[@]}" || die "writing $NAME failed"
mv "$OUT.part" "$OUT"
chmod 600 "$OUT"

# Re-verify the finished archive, not the staging copy.
$DOCKER run --rm -i --network none --tmpfs /work:rw,size=2g "$TOOLS_IMAGE" sh -euc '
  tar -C /work -xzf - hub.db
  r=$(sqlite3 /work/hub.db "PRAGMA integrity_check"); [ "$r" = ok ] || { echo "archive hub.db: $r" >&2; exit 3; }
' < "$OUT" || { mv "$OUT" "$OUT.bad"; die "archive verification failed (kept as $OUT.bad)"; }
log "wrote $OUT ($(du -h "$OUT" | cut -f1)), verified"

# 4. Growth alarm (the 30 Nov jump from 0.58 to 5.75 GB), then retention across both tags (1 in a tight run), the
#    size cap, and mirrored versions nothing needs.
PREV=$(archives | grep -vxF "$OUT" | head -1 || true)
if [ -n "$PREV" ] && [ "$ACCEPT_GROWTH" != 1 ]; then
  new=$(stat -c %s "$OUT"); old=$(stat -c %s "$PREV")
  if [ "$old" -gt $((1024 * 1024)) ] && [ "$new" -gt $((2 * old)) ]; then
    die6 "archive grew from $((old / 1024 / 1024)) MB ($(basename "$PREV")) to $((new / 1024 / 1024)) MB, more than 2x; nothing pruned. Check what got in (MANIFEST.txt, packages.txt), then re-run with AIGW_BACKUP_ACCEPT_GROWTH=1 if it is meant"
  fi
fi
if [ "$TIGHT" = 1 ]; then retain 1; else retain "$KEEP"; fi
log "backups now use $(( $(used) / 1024 / 1024 )) MB; $(( $(avail) / 1024 / 1024 )) MB free"

# 5. Off-site hook.
if [ -n "$OFFSITE_CMD" ]; then
  log "running off-site hook"
  bash -c "$OFFSITE_CMD" offsite "$OUT" "$BACKUP_DIR/packages" || die "off-site hook failed (local archive kept)"
else
  log "no off-site copy: AIGW_BACKUP_OFFSITE_CMD is not set"
fi

date -u +%s > "$BACKUP_DIR/.last-success"
rm -f "$BACKUP_DIR/.last-failure"
log "done"
