package ipguard

import (
	"context"
	"errors"
	"log"
	"time"
)

var errProbeCompactionBusy = errors.New("probe compaction already running")

// A batch moves samples and updates summaries in one transaction. Additive
// upserts also handle late reports and buckets split across batches safely.
func (a *app) compactProbeSamples(ctx context.Context, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var locked bool
	if err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(736429102)`).Scan(&locked); err != nil {
		return 0, err
	}
	if !locked {
		return 0, errProbeCompactionBusy
	}
	cleanupLimit := min(limit, 10000)
	websiteExpired, err := tx.Exec(ctx, `DELETE FROM website_probe_results WHERE ctid = ANY(ARRAY(
 SELECT ctid FROM website_probe_results WHERE checked_at<now()-interval '2 hours' ORDER BY checked_at LIMIT $1))`, cleanupLimit)
	if err != nil {
		return 0, err
	}
	batches, err := tx.Exec(ctx, `DELETE FROM latency_probe_batches WHERE ctid = ANY(ARRAY(
 SELECT ctid FROM latency_probe_batches WHERE received_at<now()-interval '25 hours' ORDER BY received_at LIMIT $1))`, cleanupLimit)
	if err != nil {
		return 0, err
	}
	var moved int64
	err = tx.QueryRow(ctx, `WITH removed AS (
 DELETE FROM latency_probe_results
 WHERE ctid = ANY(ARRAY(SELECT ctid FROM latency_probe_results
 WHERE checked_at<date_bin('15 minutes',now()-interval '2 hours','2000-01-01'::timestamptz)
 ORDER BY checked_at LIMIT $1))
 RETURNING *
 ), summarized AS (
 INSERT INTO latency_probe_rollups(probe_id,ip,mode,tcp_port,bucket_start,sample_count,success_count,delay_sum,min_delay_ms,max_delay_ms)
 SELECT probe_id,ip,mode,tcp_port,date_bin('15 minutes',checked_at,'2000-01-01'::timestamptz),
 count(*),count(*) FILTER(WHERE success),COALESCE(sum(delay_ms) FILTER(WHERE success),0),
 min(delay_ms) FILTER(WHERE success),max(delay_ms) FILTER(WHERE success)
 FROM removed WHERE checked_at>=date_bin('15 minutes',now()-interval '24 hours','2000-01-01'::timestamptz)
 GROUP BY probe_id,ip,mode,tcp_port,5
 ON CONFLICT(probe_id,ip,mode,tcp_port,bucket_start) DO UPDATE SET
 sample_count=latency_probe_rollups.sample_count+excluded.sample_count,
 success_count=latency_probe_rollups.success_count+excluded.success_count,
 delay_sum=latency_probe_rollups.delay_sum+excluded.delay_sum,
 min_delay_ms=LEAST(latency_probe_rollups.min_delay_ms,excluded.min_delay_ms),
 max_delay_ms=GREATEST(latency_probe_rollups.max_delay_ms,excluded.max_delay_ms)
 RETURNING 1
 ) SELECT count(*) FROM removed`, limit).Scan(&moved)
	if err != nil {
		return 0, err
	}
	// Bound expiry work as well; disabled probes are included automatically.
	expired, err := tx.Exec(ctx, `DELETE FROM latency_probe_rollups WHERE ctid = ANY(ARRAY(
 SELECT ctid FROM latency_probe_rollups WHERE bucket_start<date_bin('15 minutes',now()-interval '24 hours','2000-01-01'::timestamptz)
 ORDER BY bucket_start LIMIT $1))`, cleanupLimit)
	if err != nil {
		return 0, err
	}
	total := moved + expired.RowsAffected() + websiteExpired.RowsAffected() + batches.RowsAffected()
	if total > 0 {
		return total, tx.Commit(ctx)
	}
	// Fold existing five-minute summaries into the new buckets without losing
	// counts, including buckets split across batches or receiving late samples.
	var rebinned int64
	err = tx.QueryRow(ctx, `WITH removed AS (
 DELETE FROM latency_probe_rollups WHERE ctid = ANY(ARRAY(
 SELECT ctid FROM latency_probe_rollups
 WHERE bucket_start<>date_bin('15 minutes',bucket_start,'2000-01-01'::timestamptz)
 ORDER BY bucket_start LIMIT $1 FOR UPDATE)) RETURNING *
 ), merged AS (
 INSERT INTO latency_probe_rollups(probe_id,ip,mode,tcp_port,bucket_start,sample_count,success_count,delay_sum,min_delay_ms,max_delay_ms)
 SELECT probe_id,ip,mode,tcp_port,date_bin('15 minutes',bucket_start,'2000-01-01'::timestamptz),
 sum(sample_count),sum(success_count),sum(delay_sum),min(min_delay_ms),max(max_delay_ms)
 FROM removed GROUP BY probe_id,ip,mode,tcp_port,5
 ON CONFLICT(probe_id,ip,mode,tcp_port,bucket_start) DO UPDATE SET
 sample_count=latency_probe_rollups.sample_count+excluded.sample_count,
 success_count=latency_probe_rollups.success_count+excluded.success_count,
 delay_sum=latency_probe_rollups.delay_sum+excluded.delay_sum,
 min_delay_ms=LEAST(latency_probe_rollups.min_delay_ms,excluded.min_delay_ms),
 max_delay_ms=GREATEST(latency_probe_rollups.max_delay_ms,excluded.max_delay_ms)
 RETURNING 1
 ) SELECT count(*) FROM removed`, cleanupLimit).Scan(&rebinned)
	if err != nil {
		return 0, err
	}
	return rebinned, tx.Commit(ctx)
}

const maxProbeBatch = 60000

// Small batches repeatedly update the same 15-minute rollups. Grow back
// promptly when storage recovers, even if the backlog never empties.
func nextProbeBatch(limit int, elapsed time.Duration) int {
	switch {
	case elapsed >= 20*time.Second:
		return max(5000, limit/2)
	case elapsed <= 5*time.Second:
		return min(maxProbeBatch, limit*2)
	default:
		return limit
	}
}

func (a *app) maintainProbeSamples(ctx context.Context) {
	limit := maxProbeBatch
	lastVacuum := time.Time{}
	lastLog := time.Time{}
	var pendingLog int64
	for {
		nextPass := time.NewTimer(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)))
		deadline := time.Now().Add(45 * time.Second)
		var total int64
		drained := false
		for ctx.Err() == nil && time.Until(deadline) > 0 {
			started := time.Now()
			// Stop starting batches at the pass deadline. Give an in-flight
			// transaction its own budget so the last batch can commit.
			work, cancel := context.WithTimeout(ctx, 45*time.Second)
			n, err := a.compactProbeSamples(work, limit)
			timedOut := work.Err() == context.DeadlineExceeded
			cancel()
			if err != nil {
				if ctx.Err() == nil && err != errProbeCompactionBusy {
					log.Printf("压缩探针采样失败 (limit=%d): %v", limit, err)
					if timedOut {
						limit = max(5000, limit/2)
					}
				}
				break
			}
			total += n
			if n == 0 {
				limit = maxProbeBatch
				drained = true
				break
			}
			elapsed := time.Since(started)
			limit = nextProbeBatch(limit, elapsed)
			if time.Until(deadline) < max(10*time.Second, 2*elapsed) {
				break
			}
			// Give foreground queries room during the initial historical backfill.
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
		pendingLog += total
		// Compaction runs every minute. Keep one useful summary instead of a
		// success line per pass, which is mostly repeated fixed-cost noise.
		if pendingLog > 0 && (lastLog.IsZero() || time.Since(lastLog) >= 30*time.Minute) {
			log.Printf("已压缩/清理 %d 条探针采样/汇总记录", pendingLog)
			pendingLog = 0
			lastLog = time.Now()
		}
		if drained && time.Since(lastVacuum) >= 6*time.Hour && ctx.Err() == nil {
			maintenance, stop := context.WithTimeout(ctx, 2*time.Minute)
			_, err := a.db.Exec(maintenance, `VACUUM (ANALYZE) latency_probe_results, latency_probe_rollups`)
			stop()
			if err != nil {
				log.Printf("维护探针采样统计失败: %v", err)
			} else {
				lastVacuum = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			nextPass.Stop()
			return
		case <-nextPass.C:
		}
	}
}

// Recent raw samples and fifteen-minute history are read from one MVCC snapshot.
// Unprocessed historical raw data is grouped on read during initial backfill;
// partial batches and late arrivals are merged with the stored summaries.
const probeHistorySQL = `WITH bounds AS (
 SELECT date_bin('15 minutes',now()-interval '2 hours','2000-01-01'::timestamptz) AS cutoff,
 now()-make_interval(hours=>$3) AS since
 ), probe AS (
 SELECT id,mode,CASE WHEN mode='tcp' THEN tcp_port ELSE 0 END AS port FROM latency_probes WHERE id=$1
 ), historical AS (
 SELECT date_bin('15 minutes',r.checked_at,'2000-01-01'::timestamptz) AS at,
 count(*)::bigint AS total,count(*) FILTER(WHERE success)::bigint AS ok,
 COALESCE(sum(delay_ms) FILTER(WHERE success),0) AS sum_delay,
 min(delay_ms) FILTER(WHERE success) AS low,max(delay_ms) FILTER(WHERE success) AS high
 FROM latency_probe_results r JOIN probe p ON r.probe_id=p.id AND r.mode=p.mode AND r.tcp_port=p.port
 CROSS JOIN bounds b WHERE r.ip=$2::inet AND r.checked_at<b.cutoff
 AND r.checked_at>=date_bin('15 minutes',b.since,'2000-01-01'::timestamptz)
 GROUP BY 1
 UNION ALL
 SELECT date_bin('15 minutes',r.bucket_start,'2000-01-01'::timestamptz),r.sample_count,r.success_count,r.delay_sum,r.min_delay_ms,r.max_delay_ms
 FROM latency_probe_rollups r JOIN probe p ON r.probe_id=p.id AND r.mode=p.mode AND r.tcp_port=p.port
 CROSS JOIN bounds b WHERE r.ip=$2::inet AND r.bucket_start>=date_bin('15 minutes',b.since,'2000-01-01'::timestamptz)
 ), history AS (
 SELECT 0::bigint AS id,at AS checked_at,COALESCE(sum(sum_delay)/NULLIF(sum(ok),0),0)::float8 AS delay_ms,
 sum(ok)>0 AS success,900 AS bucket_seconds,sum(total)::bigint AS sample_count,
 sum(ok)::bigint AS success_count,sum(sum_delay)::float8 AS delay_sum,min(low) AS min_delay_ms,max(high) AS max_delay_ms
 FROM historical GROUP BY at
 ), recent AS (
 SELECT r.id,r.checked_at,r.delay_ms,r.success,0 AS bucket_seconds,0::bigint AS sample_count,
 0::bigint AS success_count,0::float8 AS delay_sum,NULL::float8 AS min_delay_ms,NULL::float8 AS max_delay_ms
 FROM latency_probe_results r JOIN probe p ON r.probe_id=p.id AND r.mode=p.mode AND r.tcp_port=p.port
 CROSS JOIN bounds b WHERE r.ip=$2::inet AND r.checked_at>=b.cutoff AND r.checked_at>b.since
 AND r.checked_at<=now() ORDER BY r.checked_at DESC,r.id DESC LIMIT 1000
 ) SELECT CASE WHEN bucket_seconds>0 THEN -row_number() OVER(ORDER BY checked_at,id) ELSE id END,
 $2::text,delay_ms,success,checked_at,bucket_seconds,sample_count,success_count,delay_sum,min_delay_ms,max_delay_ms
 FROM (SELECT * FROM history UNION ALL SELECT * FROM recent) combined ORDER BY checked_at,id`
