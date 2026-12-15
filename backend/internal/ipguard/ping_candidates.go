package ipguard

import (
	"context"
	"errors"
	"log"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const asnPingBatchConcurrency = 60

type asnPingBatch struct {
	asnID string
	cidr  string
	at    time.Time
}

func (a *app) maintainASNPingCandidates(ctx context.Context) {
	for ctx.Err() == nil {
		batches, err := a.claimASNPingBatches(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("领取 ASN Ping 批次失败: %v", err)
		}
		var workers sync.WaitGroup
		for _, batch := range batches {
			workers.Go(func() {
				batchCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				defer cancel()
				if err := a.runASNPingBatch(batchCtx, batch); err != nil && ctx.Err() == nil {
					log.Printf("ASN Ping 批次失败 cidr=%s: %v", batch.cidr, err)
				}
			})
		}
		workers.Wait()
		if len(batches) > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(asnRegionSchedulerTick):
		}
	}
}

func (a *app) claimASNPingBatches(ctx context.Context) ([]asnPingBatch, error) {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('asn_ping_batches'))`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `UPDATE asn_region_scan_chunks c SET ping_started_at=clock_timestamp()
 WHERE (c.asn_id,c.cidr) IN (
  SELECT p.asn_id,p.cidr FROM asn_region_scan_chunks p JOIN asns a ON a.id=p.asn_id
  WHERE p.country=ANY(a.region_countries)
   AND family(p.cidr)=4
   AND EXISTS(SELECT 1 FROM asn_prefixes ap WHERE ap.asn_id=p.asn_id AND ap.country=p.country AND ap.prefix >>= p.cidr)
   AND (p.ping_completed_at IS NULL OR p.ping_completed_at < now()-make_interval(days=>$2))
   AND (p.ping_started_at IS NULL OR p.ping_started_at < now()-interval '3 minutes')
  ORDER BY p.ping_completed_at NULLS FIRST,p.ping_started_at NULLS FIRST,p.cidr,p.asn_id
  LIMIT GREATEST(0,$1-(SELECT count(*) FROM asn_region_scan_chunks
   WHERE ping_started_at > now()-interval '3 minutes' AND (ping_completed_at IS NULL OR ping_started_at>ping_completed_at)))
  FOR UPDATE OF p SKIP LOCKED
 ) RETURNING c.asn_id::text,c.cidr::text,c.ping_started_at`, a.scanPressure.limit(asnPingBatchConcurrency), int(asnRegionChunkRetry/(24*time.Hour)))
	if err != nil {
		return nil, err
	}
	var batches []asnPingBatch
	for rows.Next() {
		var batch asnPingBatch
		if err = rows.Scan(&batch.asnID, &batch.cidr, &batch.at); err != nil {
			rows.Close()
			return nil, err
		}
		batches = append(batches, batch)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	return batches, tx.Commit(ctx)
}

func (a *app) runASNPingBatch(ctx context.Context, batch asnPingBatch) error {
	blocked, err := a.blacklistIPs(ctx, []string{batch.cidr})
	if err != nil {
		return err
	}
	_, targets, err := scanTargetsExcluding([]string{batch.cidr}, blocked)
	if err != nil {
		return err
	}
	ips := slices.Collect(targets)
	passed, err := pingFilterIPs(ctx, ips, asnPingTimeout, asnPingConcurrency)
	if err != nil {
		return err
	}
	if err = a.saveASNPingCandidates(ctx, batch, passed); err != nil {
		return err
	}
	log.Printf("ASN Ping 批次完成 cidr=%s checked=%d passed=%d elapsed=%s", batch.cidr, len(ips), len(passed), time.Since(batch.at).Round(time.Millisecond))
	return nil
}

func (a *app) saveASNPingCandidates(ctx context.Context, batch asnPingBatch, passed []netip.Addr) error {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var completed time.Time
	err = tx.QueryRow(ctx, `UPDATE asn_region_scan_chunks c SET ping_completed_at=clock_timestamp()
 WHERE asn_id=$1::uuid AND cidr=$2::text::cidr AND ping_started_at=$3
 AND (ping_completed_at IS NULL OR ping_completed_at<ping_started_at)
 AND EXISTS(SELECT 1 FROM asns a JOIN asn_prefixes p ON p.asn_id=a.id
  WHERE a.id=c.asn_id AND p.country=c.country AND p.country=ANY(a.region_countries) AND p.prefix >>= c.cidr)
 RETURNING ping_completed_at`, batch.asnID, batch.cidr, batch.at).Scan(&completed)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("Ping 批次已过期或 ASN 地区已取消")
	}
	if err != nil {
		return err
	}
	addresses := make([]string, 0, len(passed))
	for _, ip := range passed {
		if ip.Is4() {
			addresses = append(addresses, ip.String())
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO asn_ping_candidates(asn_id,cidr,ip,last_ping_at)
 SELECT $1::uuid,$2::text::cidr,ip::inet,$3 FROM unnest($4::text[]) AS u(ip)
 ON CONFLICT(asn_id,cidr,ip) DO UPDATE SET last_ping_at=EXCLUDED.last_ping_at`, batch.asnID, batch.cidr, completed, addresses); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (a *app) loadPingCandidates(ctx context.Context, job scanJob) (map[netip.Addr]bool, error) {
	rows, err := a.db.Query(ctx, `SELECT DISTINCT host(p.ip) FROM asn_ping_candidates p
 JOIN asn_region_scan_chunks c ON c.asn_id=p.asn_id AND c.cidr=p.cidr
 JOIN asns a ON a.id=p.asn_id
 WHERE family(p.ip)=4 AND p.last_ping_at=c.ping_completed_at AND c.country=ANY(a.region_countries)
  AND ($2='' OR a.id::text=$2) AND ($3='' OR c.country=$3)
  AND EXISTS(SELECT 1 FROM unnest($1::text[]) AS r(cidr) WHERE p.ip <<= r.cidr::cidr)
  AND EXISTS(SELECT 1 FROM asn_prefixes ap WHERE ap.asn_id=a.id AND ap.country=c.country AND ap.prefix >>= c.cidr)
  AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=p.ip)`, job.CIDRs, job.Input.ASNID, job.Input.Country)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := map[netip.Addr]bool{}
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		ip, parseErr := netip.ParseAddr(raw)
		if parseErr != nil {
			return nil, parseErr
		}
		candidates[ip] = true
	}
	return candidates, rows.Err()
}
