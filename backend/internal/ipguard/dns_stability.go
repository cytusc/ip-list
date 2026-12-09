package ipguard

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"golang.org/x/text/language"
)

func (a *app) loadDNSListLatency(ctx context.Context, items []dnsCandidate) error {
	ips := []string{}
	for _, item := range items {
		if item.needsDNSMeasurements() && item.Pool != "cf" {
			ips = append(ips, item.IP)
		}
	}
	if len(ips) == 0 {
		return nil
	}
	rows, err := a.db.Query(ctx, `WITH samples AS (
 SELECT t.ip,sample.delay_ms FROM unnest($1::inet[]) t(ip)
 CROSS JOIN latency_probes p
 CROSS JOIN LATERAL (`+availableIPRecentProbeSamplesSQL+`) sample
 WHERE p.enabled AND sample.success AND sample.delay_ms>=0 AND sample.delay_ms<'Infinity'::float8
 AND sample.checked_at>=date_trunc('minute',now())-interval '15 minutes' AND sample.checked_at<=now()
), ranked AS (
 SELECT ip,delay_ms,row_number() OVER (PARTITION BY ip ORDER BY delay_ms) AS position,
 count(*) OVER (PARTITION BY ip) AS total FROM samples
)
 SELECT host(ip),avg(delay_ms) FROM ranked WHERE position<=ceil(total*0.95) GROUP BY ip`, ips)
	if err != nil {
		return err
	}
	defer rows.Close()
	delays := map[string]float64{}
	for rows.Next() {
		var ip string
		var delay float64
		if err := rows.Scan(&ip, &delay); err != nil {
			return err
		}
		delays[ip] = delay
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for index := range items {
		item := &items[index]
		if !item.needsDNSMeasurements() || item.Pool == "cf" {
			continue
		}
		if delay, ok := delays[item.IP]; ok {
			item.Delay = delay
		} else {
			item.State, item.Reason = "pending", "可用 IP 列表暂无 P95 平均延迟，暂不进入 DNS"
		}
	}
	return nil
}

// dnsP95Mean removes successful samples above the interpolated 95th percentile.
func dnsP95Mean(samples []dnsSample) (float64, bool) {
	delays := make([]float64, 0, len(samples))
	for _, s := range samples {
		if s.Success && s.Delay >= 0 && !math.IsNaN(s.Delay) && !math.IsInf(s.Delay, 0) {
			delays = append(delays, s.Delay)
		}
	}
	if len(delays) == 0 {
		return 0, false
	}
	sort.Float64s(delays)
	cutoff := delays[len(delays)-1]
	if len(delays) >= 5 {
		position := 0.95 * float64(len(delays)-1)
		lower := int(position)
		cutoff = delays[lower] + (delays[lower+1]-delays[lower])*(position-float64(lower))
	}
	end := sort.Search(len(delays), func(i int) bool { return delays[i] > cutoff })
	if end == 0 {
		end = 1
	}
	total := 0.0
	for _, delay := range delays[:end] {
		total += delay
	}
	return total / float64(end), true
}

func dnsAsiaPacific(country string) bool {
	region, err := language.ParseRegion(country)
	return err == nil && (language.MustParseRegion("142").Contains(region) || language.MustParseRegion("009").Contains(region))
}

// Each country uses its fastest IP's trimmed mean, independently per pool.
func dnsSelectLatency(candidates []dnsCandidate) {
	type group struct{ pool, country, line string }
	baseline := map[group]float64{}
	for _, item := range candidates {
		if item.State != "healthy" || dnsCountry(item.Country) == "" || item.Delay < 0 || math.IsNaN(item.Delay) || math.IsInf(item.Delay, 0) {
			continue
		}
		key := group{item.Pool, strings.ToUpper(item.Country), item.Line}
		current, ok := baseline[key]
		if !ok || item.Delay < current {
			baseline[key] = item.Delay
		}
	}
	for i := range candidates {
		item := &candidates[i]
		minimum, ok := baseline[group{item.Pool, strings.ToUpper(item.Country), item.Line}]
		if item.State != "healthy" || !ok {
			continue
		}
		margin := 20.0
		if dnsAsiaPacific(item.Country) {
			margin = 10
		}
		reason := fmt.Sprintf("列表 P95 平均延迟 %.1f ms，%s 地区最低 %.1f ms，上限 %.1f ms", item.Delay, strings.ToUpper(item.Country), minimum, minimum+margin)
		if item.Pool == "cf" && strings.HasPrefix(item.Reason, "网站暂无合格 T1") {
			reason = fmt.Sprintf("%s，%s 地区最低 %.1f ms，上限 %.1f ms", item.Reason, strings.ToUpper(item.Country), minimum, minimum+margin)
		}
		item.Reason = reason
		if item.Delay > minimum+margin {
			item.State = "pending"
			item.Reason = "超过地区延迟门槛：" + item.Reason
		}
	}
}
