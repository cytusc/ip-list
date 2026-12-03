package ipguard

import (
	"context"
	"encoding/json"
	"log"
	"time"
)

// The available-IP list is read on every page load and polled every 10 s. Its
// candidate set used to be rebuilt from the whole connectivity table on each
// request (three times per request: DNS pre-filter, count/facets and the page),
// which costs hundreds of milliseconds once node_ip_pool holds millions of scan
// results. The worker now projects the same selection into a small snapshot
// table and the list endpoints only read that table.
const availableIPSnapshotInterval = 60 * time.Second

// The projection itself lives in schema.sql (available_ip_snapshot_source) so
// the migration can seed it with exactly the rows the worker writes later.
const availableIPSnapshotSQL = `INSERT INTO available_ip_snapshot(ip,asn,provider,country,protocols,checks,last_checked_at)
SELECT ip,asn,provider,country,protocols,checks,last_checked_at FROM available_ip_snapshot_source`

// One signature read on the small available subset decides whether the
// snapshot has to be rebuilt at all. ASN/provider/country are copied from
// tables the operator edits by hand, so their shape is part of the signature:
// otherwise a corrected ASN stays invisible until the next scan lands.
const availableIPSnapshotSignatureSQL = `SELECT concat_ws('|',
 (SELECT count(*)::text FROM node_ip_pool WHERE protocol='grpc' AND available),
 (SELECT COALESCE(max(checked_at),to_timestamp(0))::text FROM node_ip_pool WHERE protocol='grpc' AND available),
 (SELECT count(*)::text FROM networks WHERE enabled),
 (SELECT COALESCE(max(updated_at),to_timestamp(0))::text FROM networks),
 (SELECT count(*)::text FROM asn_prefixes),
 (SELECT count(*)::text FROM ip_blacklist))`

func (a *app) availableIPSnapshotSignature(ctx context.Context) (string, error) {
	var signature string
	err := a.db.QueryRow(ctx, availableIPSnapshotSignatureSQL).Scan(&signature)
	return signature, err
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

func (a *app) refreshAvailableIPSnapshot(ctx context.Context) (int64, error) {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	// DELETE rather than TRUNCATE: TRUNCATE takes ACCESS EXCLUSIVE and would
	// stall the list endpoints for the whole rebuild, while row-level deletes
	// leave readers on the previous snapshot until the commit.
	if _, err = tx.Exec(ctx, "DELETE FROM available_ip_snapshot"); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, availableIPSnapshotSQL)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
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

// The loop refreshes immediately on start so a fresh release never serves an
// empty list, then only when the available subset actually changed.
func (a *app) maintainAvailableIPSnapshot(ctx context.Context) {
	var lastSignature string
	refresh := func() {
		refreshCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		signature, err := a.availableIPSnapshotSignature(refreshCtx)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("读取可用 IP 快照签名失败: %v", err)
			}
			return
		}
		if signature == lastSignature {
			return
		}
		started := time.Now()
		rows, err := a.refreshAvailableIPSnapshot(refreshCtx)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("刷新可用 IP 快照失败: %v", err)
			}
			return
		}
		lastSignature = signature
		if elapsed := time.Since(started); elapsed > time.Second {
			log.Printf("可用 IP 快照刷新耗时 %s rows=%d", elapsed.Round(time.Millisecond), rows)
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
