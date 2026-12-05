package ipguard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"sync"
	"time"
)

func (a *app) checkDNSWebsite(ctx context.Context, c dnsConfig, candidates []dnsCandidate) error {
	ips := make([]string, 0, len(candidates))
	for _, item := range candidates {
		country := dnsCountry(item.Country)
		if item.Pool == "cf" && item.State == "healthy" && (country == "hk" || country == "jp" || country == "sg") {
			ips = append(ips, item.IP)
		}
	}
	if len(ips) == 0 {
		return nil
	}
	var targetID string
	err := a.db.QueryRow(ctx, `INSERT INTO cf_targets(name,url) VALUES($1,$2)
 ON CONFLICT(url) DO UPDATE SET url=excluded.url RETURNING id::text`, cfTargetName(c.WebsiteURL), c.WebsiteURL).Scan(&targetID)
	if err != nil {
		return err
	}
	rows, err := a.db.Query(ctx, `SELECT host(ip) FROM cf_results WHERE target_id=$1 AND ip=ANY($2::inet[]) AND available AND checked_at>=now()-interval '15 minutes'`, targetID, ips)
	if err != nil {
		return err
	}
	verified := map[string]bool{}
	for rows.Next() {
		var ip string
		if err = rows.Scan(&ip); err != nil {
			rows.Close()
			return err
		}
		verified[ip] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	results := dnsVerifyWebsite(ctx, c.WebsiteURL, candidates, verified, func(ctx context.Context, ip, target string) (int, error) {
		addr, err := netip.ParseAddr(ip)
		if err != nil || !publicMetadataPrefix(netip.PrefixFrom(addr, addr.BitLen())) {
			return 0, fmt.Errorf("非公网地址")
		}
		return probeCF(ctx, addr, target, nil)
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(results) == 0 {
		return nil
	}
	data, err := json.Marshal(results)
	if err != nil {
		return err
	}
	_, err = a.db.Exec(ctx, `INSERT INTO cf_results(target_id,ip,available,delay_ms,http_status,checked_at)
 SELECT $1,r.ip::inet,r.available,0,r.http_status,r.checked_at
 FROM jsonb_to_recordset($2::jsonb) r(ip text,available boolean,http_status integer,checked_at timestamptz)
 ON CONFLICT(target_id,ip) DO UPDATE SET available=excluded.available,delay_ms=excluded.delay_ms,http_status=excluded.http_status,checked_at=excluded.checked_at
 WHERE cf_results.checked_at<=excluded.checked_at`, targetID, string(data))
	return err
}

type dnsWebsiteResult struct {
	IP         string    `json:"ip"`
	Available  bool      `json:"available"`
	HTTPStatus int       `json:"http_status"`
	CheckedAt  time.Time `json:"checked_at"`
}

func dnsVerifyWebsite(ctx context.Context, target string, candidates []dnsCandidate, verified map[string]bool, probe func(context.Context, string, string) (int, error)) []dnsWebsiteResult {
	phase, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	jobs := make(chan int, len(candidates))
	results := make([]dnsWebsiteResult, len(candidates))
	for i := range candidates {
		item := &candidates[i]
		country := dnsCountry(item.Country)
		if item.Pool != "cf" || item.State != "healthy" || (country != "hk" && country != "jp" && country != "sg") {
			continue
		}
		item.HTTPSURL = target
		if verified[item.IP] {
			item.HTTPSState, item.HTTPSReason = "healthy", "复用近期网站检测结果"
		} else {
			jobs <- i
		}
	}
	close(jobs)
	var wg sync.WaitGroup
	for worker := 0; worker < 32; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				item := &candidates[i]
				if phase.Err() != nil {
					item.State, item.HTTPSState, item.Reason = "unknown", "unknown", "网站检测超时，保留已有解析"
					continue
				}
				attempt, stop := context.WithTimeout(phase, 4*time.Second)
				status, err := probe(attempt, item.IP, target)
				stop()
				if phase.Err() != nil {
					item.State, item.HTTPSState, item.Reason = "unknown", "unknown", "网站检测中断，保留已有解析"
					continue
				}
				results[i] = dnsWebsiteResult{IP: item.IP, Available: err == nil, HTTPStatus: status, CheckedAt: time.Now().UTC()}
				if err == nil {
					item.HTTPSState, item.HTTPSReason = "healthy", "网站检测通过"
				} else {
					item.State, item.HTTPSState, item.HTTPSReason = "failed", "failed", err.Error()
					item.Reason = "网站检测失败：" + err.Error()
				}
			}
		}()
	}
	wg.Wait()
	completed := make([]dnsWebsiteResult, 0, len(results))
	for _, result := range results {
		if result.IP != "" {
			completed = append(completed, result)
		}
	}
	return completed
}

// A fresh application check supplements (never replaces) probe stability.
// Both requests retain the business Host/SNI, verify TLS and pin the TCP IP.
// Bound this phase so slow endpoints cannot consume the entire DNS deadline.
func dnsCheckWebsiteHTTPS(ctx context.Context, c dnsConfig, candidates []dnsCandidate) {
	check := func(ctx context.Context, ip, target string) error {
		addr, err := netip.ParseAddr(ip)
		if err != nil || !publicMetadataPrefix(netip.PrefixFrom(addr, addr.BitLen())) {
			return fmt.Errorf("非公网地址")
		}
		_, err = probeCF(ctx, addr, target, nil)
		return err
	}
	dnsCheckWebsiteWith(ctx, c, candidates, check)
}

func dnsCheckWebsiteWith(ctx context.Context, c dnsConfig, candidates []dnsCandidate, check func(context.Context, string, string) error) {
	phase, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	type result struct {
		passed, attempted int
		reason            string
		details           []string
	}
	results := make([]result, len(candidates))
	jobs := make(chan int, len(candidates))
	for i := range candidates {
		if candidates[i].Pool == "cf" {
			jobs <- i
		}
	}
	close(jobs)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				for attempt := 0; attempt < 2 && phase.Err() == nil && c.WebsiteURL != ""; attempt++ {
					attemptCtx, stop := context.WithTimeout(phase, 4*time.Second)
					err := check(attemptCtx, candidates[i].IP, c.WebsiteURL)
					stop()
					if phase.Err() != nil {
						break
					}
					results[i].attempted++
					if err == nil {
						results[i].passed++
						results[i].details = append(results[i].details, "passed")
					} else {
						results[i].reason = err.Error()
						results[i].details = append(results[i].details, err.Error())
					}
				}
			}
		}()
	}
	wg.Wait()
	// No healthy control endpoint means the checker/route/business origin may
	// be down. Treat failures as unknown rather than deleting the whole pool.
	controlOK := false
	for _, r := range results {
		controlOK = controlOK || r.passed == 2
	}
	for i := range candidates {
		item := &candidates[i]
		if item.Pool != "cf" {
			continue
		}
		r := results[i]
		item.HealthControl = controlOK
		item.HTTPSAttempts = r.details
		item.HTTPSURL = c.WebsiteURL
		switch {
		case r.passed == 2:
			item.HTTPSState = "healthy"
			item.HTTPSReason = "实际业务 HTTPS 连续两次通过，证书及 HTTP 状态正常"
		case r.attempted == 2 && r.passed == 0 && controlOK:
			item.HTTPSState, item.State = "failed", "failed"
			item.HTTPSReason = "实际业务 HTTPS 连续两次失败：" + r.reason
			item.Reason = item.HTTPSReason
		default:
			item.HTTPSState = "unknown"
			item.HTTPSReason = "HTTPS 检测未连续通过，或没有健康对照 IP，保留已有解析并暂停新增"
			if item.State != "failed" && item.State != "pending" {
				item.State, item.Reason = "unknown", item.HTTPSReason
			}
		}
	}
}
