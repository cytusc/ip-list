#!/usr/bin/env bash
# Run as postgres; the systemd timer invokes this once a day.
set -euo pipefail
umask 077
export PGDATABASE="${PGDATABASE:-ipguard}"
export PGCONNECT_TIMEOUT=10
export PGOPTIONS='-c lock_timeout=2s -c statement_timeout=120s'
psql_cmd=(psql -X -v ON_ERROR_STOP=1)
here=$(dirname "$(realpath -e -- "$0")")
guard="$here/capacity_guard.py"
[[ -f "$guard" ]] || guard="$here/ip-list-capacity-guard"
shared_lock=$(python3 -I "$guard" lock-dir)
exec 8<"$shared_lock"; flock -xn 8 || { echo "Release/maintenance lock busy" >&2; exit 1; }
python3 -I "$guard" database retention

"${psql_cmd[@]}" <<'SQL'
BEGIN;
DELETE FROM node_scan_rounds WHERE started_at < now()-interval '24 hours'
 AND (status NOT IN ('running','waiting') OR updated_at < now()-interval '2 minutes');
DELETE FROM dns_sync_runs WHERE id NOT IN (SELECT id FROM dns_sync_runs ORDER BY id DESC LIMIT 20);
-- Recent samples remain available to DNS decisions and history compaction.
DELETE FROM latency_probe_results WHERE checked_at < date_bin('15 minutes',now()-interval '24 hours','2000-01-01'::timestamptz);
DELETE FROM latency_probe_rollups WHERE bucket_start < date_bin('15 minutes',now()-interval '24 hours','2000-01-01'::timestamptz);
COMMIT;
-- A busy table can wait for autovacuum without aborting maintenance of the rest.
VACUUM (ANALYZE, SKIP_LOCKED) node_scan_rounds, dns_sync_runs, latency_probe_results, latency_probe_rollups,
 node_ip_pool, cf_ip_pool, cf_results;
CREATE EXTENSION IF NOT EXISTS pgstattuple;
SQL

# Rewrite only large, mostly empty tables; normal daily maintenance stays online.
tables=$("${psql_cmd[@]}" -qAt <<'SQL'
SELECT c.relname FROM pg_class c
CROSS JOIN LATERAL pgstattuple_approx(c.oid::regclass) s
WHERE c.oid IN ('node_ip_pool'::regclass,'cf_ip_pool'::regclass,'cf_results'::regclass)
 AND pg_relation_size(c.oid)>=64*1024*1024 AND s.approx_free_percent>=50
ORDER BY pg_total_relation_size(c.oid) DESC, c.relname;
SQL
)
if [[ -n "$tables" ]]; then
  while IFS= read -r table; do
    case "$table" in
      node_ip_pool|cf_ip_pool|cf_results)
        python3 -I "$guard" database full --table "$table"
        echo "Reclaiming disk space: $table"
        "${psql_cmd[@]}" -c "VACUUM (FULL, ANALYZE) $table;" ;;
      *) echo "Unexpected table: $table" >&2; exit 1 ;;
    esac
  done <<< "$tables"
fi
"${psql_cmd[@]}" -c 'SELECT pg_size_pretty(pg_database_size(current_database())) AS database_size;'
echo 'Daily database maintenance completed'
