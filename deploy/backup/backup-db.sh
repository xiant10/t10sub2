#!/bin/bash
# Nightly logical backup of the t10sub2 PostgreSQL database.
# Config via env (defaults suit macminihost1):
#   CONTAINER  postgres container name      (t10sub2-postgres-dev)
#   PGUSER_    db user / name               (t10sub2)
#   BACKUP_DIR local dump directory         (~/backups/t10sub2)
#   KEEP_DAYS  local retention in days      (14)
#   REMOTE     optional rsync target, e.g. felix@macminihost3:backups/t10sub2/
set -euo pipefail
export PATH="$PATH:/opt/homebrew/bin:/usr/local/bin"

CONTAINER="${CONTAINER:-t10sub2-postgres-dev}"
DB="${PGUSER_:-t10sub2}"
BACKUP_DIR="${BACKUP_DIR:-$HOME/backups/t10sub2}"
KEEP_DAYS="${KEEP_DAYS:-14}"
REMOTE="${REMOTE:-}"

mkdir -p "$BACKUP_DIR"
ts=$(date +%Y%m%d-%H%M%S)
out="$BACKUP_DIR/t10sub2-$ts.dump"
tmp="$out.partial"
trap 'rm -f "$tmp"' EXIT

docker exec "$CONTAINER" pg_dump -U "$DB" -d "$DB" -Fc >"$tmp"

# Verify: non-empty and readable by pg_restore.
[ -s "$tmp" ] || { echo "empty dump" >&2; exit 1; }
docker exec -i "$CONTAINER" pg_restore -l <"$tmp" >/dev/null

mv "$tmp" "$out"
chmod 600 "$out"
echo "$(date -u +%FT%TZ) ok $out ($(du -h "$out" | cut -f1))"

find "$BACKUP_DIR" -name 't10sub2-*.dump' -mtime +"$KEEP_DAYS" -delete

if [ -n "$REMOTE" ]; then
  rsync -a --delete-after "$BACKUP_DIR/" "$REMOTE"
fi
