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
	// Geolocation only consumes host IPs. The ordinary pool includes all
	// unblacklisted snapshot addresses; enabling the website pool prioritizes
	// those that are IPv4. Provider ownership and check delays are not inputs.
	// Filter blacklist by the original inet before collapsing masks, then
	// look up the snapshot country and location state at the canonical host.
	rows, err := a.db.Query(ctx, `SELECT host(s.ip) FROM (
 SELECT host(raw.ip)::inet AS ip FROM available_ip_snapshot raw
 WHERE NOT EXISTS (SELECT 1 FROM ip_blacklist b WHERE b.ip=raw.ip)
 UNION SELECT cf.ip FROM (VALUES ($3::text)) website(url), LATERAL (`+websiteCFIPsSQL+`) cf
 WHERE $1 AND NOT EXISTS (SELECT 1 FROM ip_blacklist b WHERE b.ip=cf.ip)
) s
 LEFT JOIN ip_location_overrides o ON o.ip=s.ip
 LEFT JOIN available_ip_snapshot a ON a.ip=s.ip
 LEFT JOIN dns_ip_locations l ON l.ip=s.ip
 WHERE o.ip IS NULL AND COALESCE(a.country,'')='' AND (l.ip IS NULL OR l.policy_version<>$2 OR
 l.checked_at<=now()-CASE WHEN l.country='' THEN interval '5 minutes' ELSE interval '24 hours' END)
 ORDER BY ($1::boolean AND family(s.ip)=4) DESC,l.checked_at NULLS FIRST,s.ip LIMIT 64`, config.WebsiteEnabled, ipLocationPolicyVersion, config.WebsiteURL)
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

func (a *app) maintainDNSLocations(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		config, err := a.loadDNSConfig(ctx)
		if err == nil && config.Enabled {
			var ips []string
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
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
