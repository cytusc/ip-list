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
	candidates, _, err := a.dnsCandidates(ctx, config)
	if err != nil {
		return nil, err
	}
	if err := a.filterDNSSlowIPs(ctx, candidates); err != nil {
		return nil, err
	}
	ips, websiteIPs := []string{}, []string{}
	for _, candidate := range candidates {
		if candidate.State != "healthy" {
			continue
		}
		ips = append(ips, candidate.IP)
		if candidate.Pool == "cf" {
			websiteIPs = append(websiteIPs, candidate.IP)
		}
	}
	rows, err := a.db.Query(ctx, `SELECT host(s.ip) FROM (SELECT DISTINCT unnest($1::text[])::inet AS ip) s
 LEFT JOIN ip_location_overrides o ON o.ip=s.ip
 LEFT JOIN dns_ip_locations l ON l.ip=s.ip
 WHERE o.ip IS NULL AND (l.ip IS NULL OR l.policy_version<>$2 OR
 l.checked_at<=now()-CASE WHEN l.country='' THEN interval '5 minutes' ELSE interval '24 hours' END)
 ORDER BY (host(s.ip)=ANY($3::text[])) DESC,l.checked_at NULLS FIRST,s.ip LIMIT 64`, ips, ipLocationPolicyVersion, websiteIPs)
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
