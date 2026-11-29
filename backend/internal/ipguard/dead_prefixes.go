package ipguard

import (
	"context"
	"log"
	"net/netip"
	"sort"
	"time"
)

const (
	deadPrefixBits  = 24
	deadPrefixRetry = 7 * 24 * time.Hour
)

const deadPrefixUpsertSQL = `INSERT INTO dead_prefixes(cidr,protocol,fail_count,first_failed_at,last_failed_at,retry_at,enabled,reason)
 SELECT r.cidr::cidr,$2::varchar(32),1,$3::timestamptz,$3::timestamptz,$3::timestamptz + ($4::int * interval '1 day'),true,$5::varchar(200)
 FROM unnest($1::text[]) AS r(cidr)
 ON CONFLICT(cidr) DO UPDATE SET
   protocol=excluded.protocol,
   fail_count=dead_prefixes.fail_count+1,
   last_failed_at=excluded.last_failed_at,
   retry_at=excluded.retry_at,
   enabled=true,
   reason=excluded.reason`

// pingDeadPrefixStats returns full /24 blocks whose every address was included
// in this ping batch and none of them answered. A partial block is ignored so
// blacklist exclusions or chunk edges can never mark a whole range dead.
func pingDeadPrefixStats(ips, passed []netip.Addr) []string {
	if len(ips) == 0 {
		return nil
	}
	total := make(map[netip.Prefix]int)
	answered := make(map[netip.Prefix]int)
	for _, ip := range ips {
		if !ip.Is4() {
			continue
		}
		total[netip.PrefixFrom(ip, deadPrefixBits).Masked()]++
	}
	for _, ip := range passed {
		if !ip.Is4() {
			continue
		}
		answered[netip.PrefixFrom(ip, deadPrefixBits).Masked()]++
	}
	dead := make([]string, 0, len(total))
	for block, count := range total {
		if count == 1<<(32-deadPrefixBits) && answered[block] == 0 {
			dead = append(dead, block.String())
		}
	}
	sort.Strings(dead)
	return dead
}

// markPingDeadPrefixes records /24 blocks that failed the ping prefilter. It is
// deliberately best-effort: a database problem must not stop the remaining
// connectivity scan.
func (a *app) markPingDeadPrefixes(ctx context.Context, protocol string, blocks []string) error {
	if len(blocks) == 0 {
		return nil
	}
	_, err := a.db.Exec(ctx, deadPrefixUpsertSQL, blocks, protocol, time.Now().UTC(),
		int(deadPrefixRetry/(24*time.Hour)), "整段 /24 Ping 无响应")
	return err
}

// deadPrefixStats returns /24 blocks that failed every tested address and
// blocks that had at least one success. A block is only considered when all
// 256 addresses are present in this round, so partial incremental rounds never
// mark a range.
func deadPrefixStats(job scanJob) (dead, recovered []string) {
	if job.Status != "completed" || job.Total <= 0 || job.Completed != job.Total || job.Success == 0 {
		return nil, nil
	}
	type blockStat struct {
		total   int
		success bool
	}
	blocks := make(map[netip.Prefix]*blockStat)
	for _, result := range job.Results {
		ip, err := netip.ParseAddr(result.IP)
		if err != nil || !ip.Is4() {
			continue
		}
		block := netip.PrefixFrom(ip, deadPrefixBits).Masked()
		stat := blocks[block]
		if stat == nil {
			stat = &blockStat{}
			blocks[block] = stat
		}
		stat.total++
		stat.success = stat.success || result.Status == "success"
	}
	dead = make([]string, 0, len(blocks))
	recovered = make([]string, 0, len(blocks))
	for block, stat := range blocks {
		if stat.total != 1<<(32-deadPrefixBits) {
			continue
		}
		if stat.success {
			recovered = append(recovered, block.String())
		} else {
			dead = append(dead, block.String())
		}
	}
	return dead, recovered
}

// markDeadPrefixes is deliberately best-effort: a missing migration or a
// transient database error must not discard an otherwise valid scan result.
func (a *app) markDeadPrefixes(ctx context.Context, job scanJob) error {
	dead, recovered := deadPrefixStats(job)
	if len(dead) == 0 && len(recovered) == 0 {
		return nil
	}
	finished := time.Now().UTC()
	if job.FinishedAt != nil {
		finished = job.FinishedAt.UTC()
	}
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if len(recovered) > 0 {
		if _, err = tx.Exec(ctx, `DELETE FROM dead_prefixes
 WHERE cidr IN (SELECT r.cidr::cidr FROM unnest($1::text[]) AS r(cidr))`, recovered); err != nil {
			return err
		}
	}
	if len(dead) > 0 {
		if _, err = tx.Exec(ctx, deadPrefixUpsertSQL, dead, job.Protocol, finished,
			int(deadPrefixRetry/(24*time.Hour)), "整段 /24 连通失败"); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// excludePingDeadBlocks removes addresses that belong to /24 blocks with no
// ICMP response at all. Addresses in partially responsive blocks still go to
// the gRPC probe even when they did not answer ping: blocking ICMP is common
// and does not imply that the proxy endpoint is unavailable.
func excludePingDeadBlocks(ips []netip.Addr, blocks []string) []netip.Addr {
	if len(blocks) == 0 {
		return ips
	}
	dead := make(map[netip.Prefix]struct{}, len(blocks))
	for _, raw := range blocks {
		prefix, err := netip.ParsePrefix(raw)
		if err == nil {
			dead[prefix.Masked()] = struct{}{}
		}
	}
	out := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		block := netip.PrefixFrom(ip, deadPrefixBits).Masked()
		if _, skip := dead[block]; !skip {
			out = append(out, ip)
		}
	}
	return out
}

func (a *app) activeDeadPrefixes(ctx context.Context, cidrs []string) []string {
	if len(cidrs) == 0 {
		return nil
	}
	rows, err := a.db.Query(ctx, `SELECT d.cidr::text FROM dead_prefixes d
 WHERE d.enabled AND d.retry_at>now()
   AND EXISTS(SELECT 1 FROM unnest($1::text[]) AS r(cidr) WHERE d.cidr && r.cidr::cidr)
 ORDER BY d.cidr`, cidrs)
	if err != nil {
		// The optimization should never make normal scans unavailable. This is
		// also what a deployment that has not run the schema initializer sees.
		log.Printf("读取失效 /24 失败，本轮不跳过: %v", err)
		return nil
	}
	defer rows.Close()
	var prefixes []string
	for rows.Next() {
		var cidr string
		if err = rows.Scan(&cidr); err != nil {
			log.Printf("读取失效 /24 失败，本轮不跳过: %v", err)
			return nil
		}
		prefixes = append(prefixes, cidr)
	}
	if err = rows.Err(); err != nil {
		log.Printf("读取失效 /24 失败，本轮不跳过: %v", err)
		return nil
	}
	return prefixes
}
