package ipguard

import (
	"context"
	"log"
	"time"
)

// Keep current connectivity samples, including failures used to resume scans.
// Legacy protocol copies and samples for replaced/disabled nodes cannot be used.
func (a *app) pruneConnectivityData(ctx context.Context) (int64, error) {
	var removed int64
	// Drop legacy protocol copies first. Keeping this as its own statement lets
	// PostgreSQL use the protocol-leading primary key statistics instead of
	// forcing a hash subplan into an OR with the much larger active-config set.
	tag, err := a.db.Exec(ctx, `DELETE FROM node_ip_pool p WHERE p.protocol <> $1`, connectivityProtocol)
	if err != nil {
		return 0, err
	}
	removed += tag.RowsAffected()
	// Resolve the active configuration set once. The previous correlated
	// NOT EXISTS performed an index probe for every one of the 482k grpc rows;
	// this hash anti-join removes stale rows in a single table scan.
	tag, err = a.db.Exec(ctx, `DELETE FROM node_ip_pool p
 WHERE p.protocol=$1
 AND (p.config_hash IS NULL OR p.config_hash NOT IN (
  SELECT md5(share_uri) FROM nodes WHERE enabled AND share_uri<>''
 ))`, connectivityProtocol)
	if err != nil {
		return 0, err
	}
	removed += tag.RowsAffected()
	// A failed probe is only worth remembering while the scheduler may still
	// skip that address. The table had grown to millions of rows of dead scan
	// results, which made every pool projection scan far more than the few
	// thousand addresses it actually needed.
	tag, err = a.db.Exec(ctx, `DELETE FROM node_ip_pool p
 WHERE NOT p.available AND p.checked_at < now()-interval '3 days'`)
	if err != nil {
		return 0, err
	}
	removed += tag.RowsAffected()
	// CF results keep every reachable address; failed checks are history.
	tag, err = a.db.Exec(ctx, `DELETE FROM cf_results r
 WHERE NOT r.available AND r.checked_at < now()-interval '7 days'`)
	if err != nil {
		return 0, err
	}
	removed += tag.RowsAffected()
	tag, err = a.db.Exec(ctx, `DELETE FROM cf_ip_pool p
 WHERE NOT p.available AND p.checked_at < now()-interval '7 days'`)
	if err != nil {
		return 0, err
	}
	removed += tag.RowsAffected()
	tag, err = a.db.Exec(ctx, `DELETE FROM node_scan_rounds WHERE started_at < now()-interval '7 days'
 AND (status NOT IN ('running','waiting') OR updated_at < now()-interval '2 minutes')`)
	if err != nil {
		return 0, err
	}
	removed += tag.RowsAffected()
	// Finished queue rows are only an execution trail; keep a week for diagnosis.
	tag, err = a.db.Exec(ctx, `DELETE FROM engine_jobs
 WHERE status IN ('done','failed') AND finished_at < now()-interval '7 days'`)
	if err != nil {
		return 0, err
	}
	removed += tag.RowsAffected()
	if removed > 0 && a.redis != nil {
		_ = a.redis.Del(ctx, "ipfilter:scan:network-progress").Err()
	}
	return removed, nil
}

func (a *app) maintainConnectivityData(ctx context.Context) {
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		cleanup, cancel := context.WithTimeout(ctx, 2*time.Minute)
		removed, err := a.pruneConnectivityData(cleanup)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("清理冗余检测数据失败: %v", err)
		} else if removed > 0 {
			log.Printf("已清理 %d 条过期或失效检测数据", removed)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
