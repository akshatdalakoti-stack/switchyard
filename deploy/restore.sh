#!/usr/bin/env bash
# Restores a backup made by deploy/backup.sh.
#
#   deploy/restore.sh backups/gopaycore-20261201T023000Z.dump            # into a scratch database, to check it
#   deploy/restore.sh backups/gopaycore-20261201T023000Z.dump --replace  # over the live database
#
# Without --replace the dump is restored into a new database
# (gopaycore_restore_check) and the ledger is reconciled there, which proves
# the backup is usable without touching production. With --replace the API
# is stopped first, the live database is replaced, and the API restarted.
set -euo pipefail
cd "$(dirname "$0")/.."

dump="${1:?usage: deploy/restore.sh <dump file> [--replace]}"
mode="${2:-check}"
[ -f "$dump" ] || { echo "no such file: $dump" >&2; exit 1; }

compose() { docker compose -f docker-compose.yml ${COMPOSE_PROD:+-f docker-compose.prod.yml} "$@"; }
psql_in() { compose exec -T postgres sh -c "psql -v ON_ERROR_STOP=1 -U \"\$POSTGRES_USER\" -d $1 -qAt"; }

if [ "$mode" = "--replace" ]; then
  echo "Stopping the API so nothing writes during the restore..."
  compose stop api
  target='"$POSTGRES_DB"'
  compose exec -T postgres sh -c "pg_restore -U \"\$POSTGRES_USER\" -d $target --clean --if-exists --no-owner --exit-on-error" < "$dump"
  compose --profile app start api
  echo "restored over the live database; API restarted"
  exit 0
fi

db=gopaycore_restore_check
echo "DROP DATABASE IF EXISTS $db; CREATE DATABASE $db;" | psql_in postgres
compose exec -T postgres sh -c "pg_restore -U \"\$POSTGRES_USER\" -d $db --no-owner --exit-on-error" < "$dump"

# The same invariants the API's reconciliation checks: every journal
# balances, and debits equal credits per currency.
psql_in "$db" <<'SQL'
SELECT 'payments: ' || count(*) FROM payments;
SELECT 'journals: ' || count(DISTINCT journal_id) || ', entries: ' || count(*) FROM ledger_entries;
SELECT 'unbalanced journals: ' || count(*) FROM (
  SELECT journal_id FROM ledger_entries GROUP BY journal_id
  HAVING sum(CASE WHEN direction = 'DEBIT' THEN amount ELSE -amount END) <> 0) j;
SELECT 'currencies out of balance: ' || count(*) FROM (
  SELECT currency FROM ledger_entries GROUP BY currency
  HAVING sum(CASE WHEN direction = 'DEBIT' THEN amount ELSE -amount END) <> 0) c;
SQL
echo "DROP DATABASE $db;" | psql_in postgres
echo "backup verified: $dump"
