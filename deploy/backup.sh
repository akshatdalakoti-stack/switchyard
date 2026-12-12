#!/usr/bin/env bash
# Backs up the GoPayCore database to ./backups (custom format, compressed)
# and deletes backups older than RETAIN_DAYS (default 14).
#
#   deploy/backup.sh
#
# Run it from cron on the server, for example nightly at 02:30:
#   30 2 * * * cd /opt/gopaycore && deploy/backup.sh >> backups/backup.log 2>&1
#
# pg_dump takes a consistent snapshot while the API keeps serving. Copy the
# files off the server too: a backup on the same disk is not a backup.
set -euo pipefail
cd "$(dirname "$0")/.."

RETAIN_DAYS="${RETAIN_DAYS:-14}"
mkdir -p backups
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
out="backups/gopaycore-${stamp}.dump"

# The credentials stay inside the container; nothing is passed on the
# command line, where other users could read it.
docker compose exec -T postgres sh -c 'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' > "${out}.partial"
mv "${out}.partial" "$out"

# A dump that pg_restore cannot list is not a backup.
docker compose exec -T postgres pg_restore --list < "$out" > /dev/null

find backups -name 'gopaycore-*.dump' -mtime +"$RETAIN_DAYS" -delete
echo "backup written: $out ($(du -h "$out" | cut -f1))"
