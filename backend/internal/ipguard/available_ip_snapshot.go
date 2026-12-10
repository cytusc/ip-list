package ipguard

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
)

// The available-IP list is read on every page load and polled every 10 s. Its
// candidate set used to be rebuilt from the whole connectivity table on each
// request (three times per request: DNS pre-filter, count/facets and the page),
// which costs hundreds of milliseconds once node_ip_pool holds millions of scan
// results. The worker now projects the same selection into a small snapshot
// table and the list endpoints only read that table.
const availableIPSnapshotInterval = 60 * time.Second

// The source view is authoritative. Publish its delta atomically; rows which
// did not change keep both their tuple and refreshed_at, even on a safety pass.
const availableIPSnapshotSQL = `WITH wanted AS MATERIALIZED (
 SELECT ip,asn,provider,country,protocols,checks,last_checked_at FROM available_ip_snapshot_source
), changed AS (
 INSERT INTO available_ip_snapshot(ip,asn,provider,country,protocols,checks,last_checked_at)
 SELECT w.ip,w.asn,w.provider,w.country,w.protocols,w.checks,w.last_checked_at
 FROM wanted w LEFT JOIN available_ip_snapshot old ON old.ip=w.ip
 WHERE old.ip IS NULL OR (old.asn,old.provider,old.country,old.protocols,old.checks,old.last_checked_at)
   IS DISTINCT FROM (w.asn,w.provider,w.country,w.protocols,w.checks,w.last_checked_at)
 ON CONFLICT(ip) DO UPDATE SET asn=excluded.asn,provider=excluded.provider,country=excluded.country,
   protocols=excluded.protocols,checks=excluded.checks,last_checked_at=excluded.last_checked_at,refreshed_at=now()
 RETURNING 1
), removed AS (
 DELETE FROM available_ip_snapshot s WHERE NOT EXISTS(SELECT 1 FROM wanted w WHERE w.ip=s.ip)
 RETURNING 1
)
SELECT (SELECT count(*) FROM changed)+(SELECT count(*) FROM removed)`

// Hash only the available IPv4 gRPC subset, not all scan results or whole
// registries. Address identity, per-IP measurements, enabled node configs,
// blacklist membership and effective country matter even if counts and max
// timestamps stay unchanged. The three ownership tables can be large: use
// their own DML counters and filenodes (including TRUNCATE/rewrite). PG stats
// can lag, be disabled or reset; fingerprints can collide. Always reconcile
// from the actual source on the first successful poll after five minutes.
const availableIPSnapshotMaxAge = 5 * availableIPSnapshotInterval
const availableIPSnapshotSignatureSQL = `WITH pool AS (
 SELECT p.ip,p.config_hash,p.delay_ms,p.checked_at,COALESCE(o.country,l.country,'') AS country
 FROM node_ip_pool p
 LEFT JOIN ip_location_overrides o ON o.ip=p.ip
 LEFT JOIN dns_ip_locations l ON l.ip=p.ip AND l.policy_version=3
 WHERE p.protocol='grpc' AND p.available AND family(p.ip)=4
   AND p.certificate->>'status' IN ('passed','not_required')
   AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=p.ip)
), registry(rel) AS (
 VALUES ('networks'::regclass),('asns'::regclass),('asn_prefixes'::regclass)
)
SELECT concat_ws('|',count(*),COALESCE(bit_xor(hash_record_extended(
 ROW(ip,config_hash,delay_ms,checked_at,country),0)),0),
 COALESCE((SELECT md5(string_agg(h,',' ORDER BY h)) FROM (
   SELECT DISTINCT md5(share_uri) AS h FROM nodes WHERE enabled AND share_uri<>''
 ) n),''),
 (SELECT array_agg(ARRAY[rel::oid::bigint,pg_relation_filenode(rel)::bigint,
    pg_stat_get_tuples_inserted(rel),pg_stat_get_tuples_updated(rel),pg_stat_get_tuples_deleted(rel)] ORDER BY rel)
  FROM registry),
 extract(epoch FROM pg_postmaster_start_time()),current_setting('track_counts'))
FROM pool`

type availableIPSnapshotState struct {
	signature    string
	reconciledAt time.Time
}

// The snapshot stores the per-protocol checks as one JSON document per address;
// the list keeps rendering them as the same ordered check array.
type snapshotCheck struct {
	Protocol  string    `json:"protocol"`
	Delay     int       `json:"delay_ms"`
	CheckedAt time.Time `json:"checked_at"`
}

func decodeSnapshotChecks(raw string) []ipCheck {
	checks := []ipCheck{}
	var rows []snapshotCheck
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return checks
	}
	for _, row := range rows {
		checks = append(checks, ipCheck{
			Protocol:  row.Protocol,
			Delay:     row.Delay,
			NodeName:  "协议共用 IP 池",
			CheckedAt: row.CheckedAt,
		})
	}
	return checks
}

// Only competing snapshot writers use this advisory lock; it never locks a
// source table. A failed/cancelled transaction does not advance the guard.
func (a *app) syncAvailableIPSnapshot(ctx context.Context, state *availableIPSnapshotState, now time.Time) (int64, error) {
	tx, err := a.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var locked bool
	if err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(736429103,'available_ip_snapshot'::regclass::oid::int)`).Scan(&locked); err != nil || !locked {
		return 0, err
	}
	var signature string
	if err = tx.QueryRow(ctx, availableIPSnapshotSignatureSQL).Scan(&signature); err != nil {
		return 0, err
	}
	if state.signature == signature && now.Sub(state.reconciledAt) < availableIPSnapshotMaxAge {
		return 0, nil
	}
	var changes int64
	if err = tx.QueryRow(ctx, availableIPSnapshotSQL).Scan(&changes); err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	state.signature, state.reconciledAt = signature, now
	return changes, nil
}

func (a *app) refreshAvailableIPSnapshot(ctx context.Context) (int64, error) {
	return a.syncAvailableIPSnapshot(ctx, &availableIPSnapshotState{}, time.Now())
}

// The invalid-certificate count is an index-only scan over every stored
// failure, and the certificate pass keeps rewriting those heap pages, so the
// visibility map never stays clean long enough for it to be cheap. Recomputing
// it on the refresh cadence keeps the list endpoints on a single-row read.
const listCounterSQL = `INSERT INTO list_counters(name,value,updated_at)
SELECT 'certificate_issues',count(*),now() FROM node_ip_pool WHERE certificate->>'status'='invalid'
ON CONFLICT(name) DO UPDATE SET value=EXCLUDED.value,updated_at=EXCLUDED.updated_at`

// The probe target pool is the union of three pools, and the list endpoints size
// their sampling window from its cardinality. Counting it inline costs a full
// pass over the 400k-row node_ip_pool view on every request, so the count is
// refreshed here instead.
const probeTargetCounterSQL = `INSERT INTO list_counters(name,value,updated_at)
SELECT 'probe_targets',count(*),now() FROM (` + probeTargetPoolSQL + `) p
ON CONFLICT(name) DO UPDATE SET value=EXCLUDED.value,updated_at=EXCLUDED.updated_at`

func (a *app) refreshListCounters(ctx context.Context) error {
	if _, err := a.db.Exec(ctx, listCounterSQL); err != nil {
		return err
	}
	_, err := a.db.Exec(ctx, probeTargetCounterSQL)
	return err
}

// Start with an authoritative reconciliation, then poll cheap change hints.
func (a *app) maintainAvailableIPSnapshot(ctx context.Context) {
	var state availableIPSnapshotState
	refresh := func() {
		refreshCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		started := time.Now()
		changed, err := a.syncAvailableIPSnapshot(refreshCtx, &state, started)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("refresh available IP snapshot: %v", err)
			}
			return
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			log.Printf("refresh available IP snapshot: elapsed=%s changed=%d", elapsed.Round(time.Millisecond), changed)
		}
	}
	refresh()
	refreshCounters := func() {
		counterCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := a.refreshListCounters(counterCtx); err != nil && ctx.Err() == nil {
			log.Printf("刷新列表计数失败: %v", err)
		}
	}
	refreshCounters()
	ticker := time.NewTicker(availableIPSnapshotInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refresh()
			refreshCounters()
		}
	}
}
