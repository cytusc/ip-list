package ipguard

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

func (a *app) pendingDNSLocations(ctx context.Context, config dnsConfig) ([]string, error) {
	// Filter blacklist by the original inet before collapsing masks, then
	// look up the snapshot country and location state at the canonical host.
	rows, err := a.db.Query(ctx, `SELECT host(s.ip) FROM (
 SELECT host(raw.ip)::inet AS ip FROM available_ip_snapshot raw
 WHERE family(raw.ip)=4 AND NOT EXISTS (SELECT 1 FROM ip_blacklist b WHERE b.ip=raw.ip)
 UNION SELECT cf.ip FROM (VALUES ($3::text)) website(url), LATERAL (`+websiteCFIPsSQL+`) cf
 WHERE $1 AND NOT EXISTS (SELECT 1 FROM ip_blacklist b WHERE b.ip=cf.ip)
) s
 LEFT JOIN ip_location_overrides o ON o.ip=s.ip
 LEFT JOIN available_ip_snapshot a ON a.ip=s.ip
 LEFT JOIN dns_ip_locations l ON l.ip=s.ip
 WHERE o.ip IS NULL AND COALESCE(a.country,'')='' AND (l.ip IS NULL OR l.policy_version<>$2 OR
 l.checked_at<=now()-CASE WHEN l.country='' THEN interval '5 minutes' ELSE interval '24 hours' END)
 ORDER BY l.checked_at NULLS FIRST,s.ip LIMIT 64`, config.WebsiteEnabled, ipLocationPolicyVersion, config.WebsiteURL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := []string{}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return nil, err
		}
		pending = append(pending, ip)
	}
	return pending, rows.Err()
}

func dnsLocationInterval(pending int, err error) time.Duration {
	if err == nil && pending == 0 {
		return 30 * time.Second
	}
	return 5 * time.Second
}

func (a *app) maintainDNSLocations(ctx context.Context) {
	interval := dnsLocationInterval(0, nil)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		var ips []string
		config, err := a.loadDNSConfig(ctx)
		if err == nil && config.Enabled {
			ips, err = a.pendingDNSLocations(ctx, config)
			if err == nil && len(ips) > 0 {
				jobs := make(chan string, len(ips))
				for _, ip := range ips {
					jobs <- ip
				}
				close(jobs)
				var ready atomic.Int64
				var workers sync.WaitGroup
				for worker := 0; worker < 8; worker++ {
					workers.Add(1)
					go func() {
						defer workers.Done()
						for ip := range jobs {
							country, lookupErr := a.dnsLocation(ctx, ip)
							if lookupErr == nil && country != "" {
								ready.Add(1)
							} else if lookupErr != nil && !errors.Is(lookupErr, errLocationConflict) && ctx.Err() == nil {
								a.cacheListCountry(ctx, ip, ipLocation{Status: "unavailable"})
							}
						}
					}()
				}
				workers.Wait()
				log.Printf("DNS 后台定位完成 checked=%d ready=%d", len(ips), ready.Load())
			}
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("DNS 后台定位失败: %v", err)
		}
		if next := dnsLocationInterval(len(ips), err); next != interval {
			interval = next
			ticker.Reset(interval)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
