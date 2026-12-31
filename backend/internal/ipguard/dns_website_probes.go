package ipguard

import (
	"context"
	"os"
	"strings"
	"time"
)

func dnsWebsiteProbeID() string {
	return strings.ToLower(strings.TrimSpace(os.Getenv("DNS_WEBSITE_PROBE_ID")))
}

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

// Both predicates use the same probe samples and per-candidate evaluation time
// as the verdict; a later read cannot reliably reconstruct their intersection.
func dnsWebsiteProbeVerdict(probes []websiteProbe, now time.Time, c dnsConfig) (websiteVerdict, float64) {
	return dnsWebsiteProbeVerdictForRegions(probes, now, c, 2)
}

func dnsWebsiteProbeVerdictForRegions(probes []websiteProbe, now time.Time, c dnsConfig, minimumRegions int) (websiteVerdict, float64) {
	healthy := 0
	regions := map[string]bool{}
	worstDelay := 0.0
	var cert, sustained bool
	for _, probe := range probes {
		if !probe.Online || len(probe.Samples) == 0 {
			continue
		}
		latest := probe.Samples[len(probe.Samples)-1]
		freshness := max(90*time.Second, probe.Freshness)
		if now.Sub(latest.At) > freshness {
			continue
		}
		cert = cert || latest.ErrorKind == "certificate"
		if cert && sustained {
			return websiteBoth, 0
		}
		// Already have a negative verdict. Only the missing kind of evidence
		// can change the summary; don't sort more samples than necessary.
		if sustained || (cert && !probe.ControlOK) {
			continue
		}
		samples := make([]dnsSample, 0, len(probe.Samples))
		for _, sample := range probe.Samples {
			samples = append(samples, sample.dnsSample)
		}
		state, delay := dnsProbeHealth(samples, now, freshness, c)
		state = dnsCorroborateFailure(state, probe.ControlOK)
		if state == "failed" {
			sustained = true
			if cert {
				return websiteBoth, 0
			}
			continue
		}
		if state == "healthy" && latest.Success {
			healthy++
			if probe.Region != "" {
				regions[probe.Region] = true
			}
			worstDelay = max(worstDelay, delay)
		}
	}
	if cert {
		return websiteCertificateOnly, 0
	}
	if sustained {
		return websiteSustainedOnly, 0
	}
	if len(regions) >= max(1, minimumRegions) && healthy == len(probes) {
		return websiteHealthy, worstDelay
	}
	return websiteInsufficient, 0
}

func (a *app) checkDNSWebsite(ctx context.Context, c dnsConfig, candidates []dnsCandidate) (*websiteProbeSummary, error) {
	blacklistRows, err := a.db.Query(ctx, `SELECT host(ip) FROM ip_blacklist`)
	if err != nil {
		return nil, err
	}
	blacklisted := map[string]bool{}
	for blacklistRows.Next() {
		var ip string
		if err := blacklistRows.Scan(&ip); err != nil {
			blacklistRows.Close()
			return nil, err
		}
		blacklisted[ip] = true
	}
	err = blacklistRows.Err()
	blacklistRows.Close()
	if err != nil {
		return nil, err
	}
	targets, err := a.websiteProbeIPs(ctx, c.WebsiteURL)
	if err != nil {
		return nil, err
	}
	selectedProbe := dnsWebsiteProbeID()
	minimumRegions := 2
	if selectedProbe != "" {
		minimumRegions = 1
	}
	// The website worker handles at most 32 targets concurrently, with two
	// four-second attempts and one second between attempts per target.
	rows, err := a.db.Query(ctx, `WITH probes AS (
 SELECT *,GREATEST(90,30+9*ceil($3::numeric/LEAST(GREATEST(concurrency,1),32))::int) AS freshness_seconds
 FROM latency_probes WHERE enabled AND ($4::text='' OR id::text=$4)
 )
 SELECT p.id::text,p.region,p.freshness_seconds,`+probeOnlineSQL+`,
 EXISTS(SELECT 1 FROM website_probe_results control WHERE control.probe_id=p.id AND control.target_url=$1
 AND control.success AND control.checked_at>=now()-interval '90 seconds'),
 COALESCE(host(s.ip),''),s.success,s.delay_ms,s.error_kind,s.checked_at
 FROM probes p LEFT JOIN website_probe_results s ON s.probe_id=p.id AND s.target_url=$1
 AND s.checked_at>=now()-make_interval(secs=>GREATEST($2::int*60,360,2*p.freshness_seconds))
 ORDER BY p.id,s.checked_at`, c.WebsiteURL, c.Window, len(targets), selectedProbe)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	probes := map[string]websiteProbe{}
	samples := map[string]map[string][]websiteSample{}
	for rows.Next() {
		var id, ip, region string
		var freshnessSeconds int
		var online, control bool
		var success *bool
		var delay *float64
		var kind *string
		var at *time.Time
		if err := rows.Scan(&id, &region, &freshnessSeconds, &online, &control, &ip, &success, &delay, &kind, &at); err != nil {
			return nil, err
		}
		freshness := time.Duration(freshnessSeconds) * time.Second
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
		return nil, err
	}
	summary := &websiteProbeSummary{}
	for index := range candidates {
		item := &candidates[index]
		if item.Pool != "cf" {
			continue
		}
		item.websiteProbeID = ""
		if blacklisted[item.IP] {
			item.explicitFailure = true
			summary.add(item.Country, websiteBlacklisted)
			item.State, item.HTTPSState, item.Reason = "failed", "failed", "IP 已列入黑名单"
			continue
		}
		checks := make([]websiteProbe, 0, len(probes))
		for id, probe := range probes {
			probe.Samples = samples[item.IP][id]
			checks = append(checks, probe)
		}
		verdict, delay := dnsWebsiteProbeVerdictForRegions(checks, time.Now(), c, minimumRegions)
		item.explicitFailure = verdict == websiteCertificateOnly || verdict == websiteBoth
		summary.add(item.Country, verdict)
		state := verdict.state()
		item.HTTPSURL, item.HTTPSState = c.WebsiteURL, state
		switch state {
		case "healthy":
			item.Delay = delay
			item.HTTPSReason = "所有启用探针的近期真实 HTTPS 验证通过，覆盖至少两个地区"
			if selectedProbe != "" {
				item.websiteProbeID = selectedProbe
				item.HTTPSReason = "指定网站探针的近期真实 HTTPS 验证通过"
			}
		case "failed":
			item.State = "failed"
			item.HTTPSReason = "HTTPS 证书错误或有健康对照的探针持续失败"
		default:
			item.State = "unknown"
			item.HTTPSReason = "HTTPS 跨探针证据不足、探针离线或短暂失败，暂停准入并保留已有解析"
		}
		item.Reason = item.HTTPSReason
	}
	return summary, nil
}
