package ipguard

import (
	"context"
	"time"
)

type websiteSample struct {
	dnsSample
	ErrorKind string
}

type websiteProbe struct {
	Region    string
	Online    bool
	ControlOK bool
	Freshness time.Duration
	Samples   []websiteSample
}

func dnsWebsiteProbeHealth(probes []websiteProbe, now time.Time, c dnsConfig) (string, float64) {
	healthy := 0
	regions := map[string]bool{}
	worstDelay := 0.0
	for _, probe := range probes {
		if !probe.Online || len(probe.Samples) == 0 {
			continue
		}
		latest := probe.Samples[len(probe.Samples)-1]
		freshness := max(90*time.Second, probe.Freshness)
		if now.Sub(latest.At) > freshness {
			continue
		}
		if latest.ErrorKind == "certificate" {
			return "failed", 0
		}
		samples := make([]dnsSample, 0, len(probe.Samples))
		for _, sample := range probe.Samples {
			samples = append(samples, sample.dnsSample)
		}
		state, delay := dnsProbeHealth(samples, now, freshness, c)
		state = dnsCorroborateFailure(state, probe.ControlOK)
		if state == "failed" {
			return "failed", 0
		}
		if state == "healthy" && latest.Success {
			healthy++
			if probe.Region != "" {
				regions[probe.Region] = true
			}
			worstDelay = max(worstDelay, delay)
		}
	}
	if len(regions) >= 2 && healthy == len(probes) {
		return "healthy", worstDelay
	}
	return "unknown", 0
}

func (a *app) checkDNSWebsite(ctx context.Context, c dnsConfig, candidates []dnsCandidate) error {
	blacklistRows, err := a.db.Query(ctx, `SELECT host(ip) FROM ip_blacklist`)
	if err != nil {
		return err
	}
	blacklisted := map[string]bool{}
	for blacklistRows.Next() {
		var ip string
		if err := blacklistRows.Scan(&ip); err != nil {
			blacklistRows.Close()
			return err
		}
		blacklisted[ip] = true
	}
	err = blacklistRows.Err()
	blacklistRows.Close()
	if err != nil {
		return err
	}
	var targetCount int
	if err := a.db.QueryRow(ctx, `SELECT count(*) FROM (`+websiteProbeIPsSQL+`) targets`).Scan(&targetCount); err != nil {
		return err
	}
	rows, err := a.db.Query(ctx, `SELECT p.id::text,p.region,p.concurrency,`+probeOnlineSQL+`,
 EXISTS(SELECT 1 FROM website_probe_results control WHERE control.probe_id=p.id AND control.target_url=$1
 AND control.success AND control.checked_at>=now()-interval '90 seconds'),
 COALESCE(host(s.ip),''),s.success,s.delay_ms,s.error_kind,s.checked_at
 FROM latency_probes p LEFT JOIN website_probe_results s ON s.probe_id=p.id AND s.target_url=$1
 AND s.checked_at>=now()-make_interval(mins=>GREATEST($2,6))
 WHERE p.enabled ORDER BY p.id,s.checked_at`, c.WebsiteURL, c.Window)
	if err != nil {
		return err
	}
	defer rows.Close()
	probes := map[string]websiteProbe{}
	samples := map[string]map[string][]websiteSample{}
	for rows.Next() {
		var id, ip, region string
		var concurrency int
		var online, control bool
		var success *bool
		var delay *float64
		var kind *string
		var at *time.Time
		if err := rows.Scan(&id, &region, &concurrency, &online, &control, &ip, &success, &delay, &kind, &at); err != nil {
			return err
		}
		concurrency = min(max(concurrency, 1), 32)
		freshness := time.Duration(30+9*((targetCount+concurrency-1)/concurrency)) * time.Second
		probes[id] = websiteProbe{Region: region, Online: online, ControlOK: control, Freshness: freshness}
		if at == nil {
			continue
		}
		if samples[ip] == nil {
			samples[ip] = map[string][]websiteSample{}
		}
		samples[ip][id] = append(samples[ip][id], websiteSample{dnsSample: dnsSample{At: *at, Success: *success, Delay: *delay}, ErrorKind: *kind})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for index := range candidates {
		item := &candidates[index]
		if item.Pool != "cf" {
			continue
		}
		if blacklisted[item.IP] {
			item.State, item.HTTPSState, item.Reason = "failed", "failed", "IP 已列入黑名单"
			continue
		}
		checks := make([]websiteProbe, 0, len(probes))
		for id, probe := range probes {
			probe.Samples = samples[item.IP][id]
			checks = append(checks, probe)
		}
		state, delay := dnsWebsiteProbeHealth(checks, time.Now(), c)
		item.HTTPSURL, item.HTTPSState = c.WebsiteURL, state
		switch state {
		case "healthy":
			item.Delay = delay
			item.HTTPSReason = "所有启用探针的近期真实 HTTPS 验证通过，覆盖至少两个地区"
		case "failed":
			item.State = "failed"
			item.HTTPSReason = "HTTPS 证书错误或有健康对照的探针持续失败"
		default:
			item.State = "unknown"
			item.HTTPSReason = "HTTPS 跨探针证据不足、探针离线或短暂失败，暂停准入并保留已有解析"
		}
		item.Reason = item.HTTPSReason
	}
	return nil
}
