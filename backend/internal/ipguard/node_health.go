package ipguard

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"
)

func (a *app) saveNodeHealth(ctx context.Context, samplesHash string, started time.Time, candidates []dnsCandidate, states []string) error {
	type proof struct {
		IP     string  `json:"ip"`
		Status string  `json:"status"`
		Reason string  `json:"reason"`
		Delay  float64 `json:"delay_ms"`
	}
	proofs := []proof{}
	for i, state := range states {
		if state != "" {
			proofs = append(proofs, proof{candidates[i].IP, state, candidates[i].Reason, candidates[i].Delay})
		}
	}
	if len(proofs) == 0 || samplesHash == "" {
		return nil
	}
	raw, err := json.Marshal(proofs)
	if err != nil {
		return err
	}
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7021081)`); err != nil {
		return err
	}
	var current bool
	err = tx.QueryRow(ctx, `WITH sample_set AS MATERIALIZED (
 SELECT md5(string_agg(config_hash,',' ORDER BY config_hash)) AS hash FROM node_proxy_samples
 ), saved AS (INSERT INTO node_ip_health(ip,samples_hash,status,checked_at,reason,delay_ms)
 SELECT r.ip::inet,$2::text,r.status,$3::timestamptz,r.reason,r.delay_ms FROM jsonb_to_recordset($1::jsonb) r(ip text,status text,reason text,delay_ms float8)
 WHERE $2::text=(SELECT hash FROM sample_set)
 ON CONFLICT(ip) DO UPDATE SET samples_hash=excluded.samples_hash,status=excluded.status,
	checked_at=excluded.checked_at,reason=excluded.reason,delay_ms=excluded.delay_ms WHERE node_ip_health.checked_at<=excluded.checked_at RETURNING ip)
 SELECT COALESCE(hash=$2::text,false) AND (SELECT count(*) FROM saved)=jsonb_array_length($1::jsonb)
 FROM sample_set`, string(raw), samplesHash, started).Scan(&current)
	if err == nil && !current {
		return fmt.Errorf("检测期间加速节点样本或检测结果已更新，暂停发布并等待重新验证")
	}
	if err != nil {
		return err
	}
	if err = saveHealthRecovery(ctx, tx, "node", samplesHash, started, candidates, states); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Recheck even when DNS sync is disabled. Unknown results expire without
// turning a checker outage into permanent failures; old evidence is retried.
func (a *app) maintainNodeHealth(ctx context.Context) {
	// Keep website checks on their own five-minute cadence.
	go runHealthChecks(ctx, 5*time.Minute, "网站", a.recheckWebsiteHealth)
	plan := &nodeReviewPlan{}
	runHealthChecks(ctx, 3*time.Minute, "节点", func(ctx context.Context) error {
		return a.recheckNodeHealth(ctx, plan)
	})
}

func runHealthChecks(ctx context.Context, interval time.Duration, name string, check func(context.Context) error) {
	timer := time.NewTicker(interval)
	defer timer.Stop()
	for ctx.Err() == nil {
		if err := check(ctx); err != nil && ctx.Err() == nil {
			log.Printf("%s可用池复查失败: %v", name, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

func (a *app) recheckNodeHealth(ctx context.Context, plan *nodeReviewPlan) error {
	ctx, cancel := context.WithTimeout(ctx, 210*time.Second)
	defer cancel()
	rows, err := a.db.Query(ctx, `SELECT host(p.ip) FROM node_ip_evidence p
 LEFT JOIN node_ip_health h ON h.ip=p.ip WHERE p.protocol='grpc' AND p.available
 AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=p.ip)
 ORDER BY h.checked_at NULLS FIRST,p.ip`)
	if err != nil {
		return err
	}
	items := []dnsCandidate{}
	for rows.Next() {
		var item dnsCandidate
		if err = rows.Scan(&item.IP); err != nil {
			break
		}
		item.State = "healthy"
		items = append(items, item)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	plan.reset(items, a.publishedNodesPath)
	if err := plan.loadProfiles(ctx, a); err != nil {
		log.Printf("读取优选档案优先级失败，继续在用节点和常规复查: %v", err)
	}
	plan.regions, err = a.nodeRecheckRegions(ctx, items, plan)
	if err != nil {
		log.Printf("读取 T1 地区复查优先级失败，继续常规复查: %v", err)
	}
	return a.dnsCheckNodesWithin(ctx, items, nodeRecoveryBudget, "background", plan, checkDNSNode)
}

func (a *app) nodeRecheckRegions(ctx context.Context, items []dnsCandidate, plan *nodeReviewPlan) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	ips := make([]string, 0, len(items))
	for _, item := range items {
		ips = append(ips, item.IP)
	}
	countries, err := a.dnsCachedCountries(ctx, ips)
	if err != nil {
		return nil, err
	}
	// Speed and T1 only determine priority. Keep the full health queue intact.
	located := make([]dnsCandidate, 0, len(countries))
	for _, item := range items {
		if country := countries[item.IP]; country != "" {
			item.Country = country
			plan.entries[item.IP].country = country
			located = append(located, item)
		}
	}
	if err := a.filterDNSSlowIPs(ctx, located); err != nil {
		return nil, err
	}
	ips = ips[:0]
	for _, item := range located {
		if item.State == "healthy" {
			ips = append(ips, item.IP)
			plan.entries[item.IP].fast = true
		}
	}
	if len(ips) == 0 {
		return nil, nil
	}
	t1, err := dnsFetchT1(ctx, ips)
	if err != nil {
		return nil, err
	}
	regions := make(map[string]string, len(t1))
	for _, ip := range ips {
		if t1[ip] {
			regions[ip] = dnsCountry(countries[ip])
		}
	}
	return regions, nil
}
