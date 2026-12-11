package ipguard

import (
	"context"
	"fmt"
	"log"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	nodePublishBudget  = 60 * time.Second
	nodeRecoveryBudget = 150 * time.Second
	nodeCheckWorkers   = 12
	nodeIPChecks       = 3
)

var nodeCheckMu sync.Mutex

type nodeCheckHistory struct {
	at     time.Time
	passed bool
}

func orderNodeChecks(candidates []dnsCandidate, history map[string]nodeCheckHistory, published map[string]bool, regions map[string]string, now time.Time) {
	priorityBefore := now.Add(-5 * time.Minute)
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i].IP, candidates[j].IP
		first := published[a] && history[a].at.Before(priorityBefore)
		second := published[b] && history[b].at.Before(priorityBefore)
		if first != second {
			return first
		}
		return history[a].at.Before(history[b].at)
	})
	if len(regions) == 0 {
		return
	}
	// Allow a full background round to finish before a region's 15-minute proof expires.
	renewBefore := now.Add(-10*time.Minute + nodeRecoveryBudget)
	expiresBefore := now.Add(-15 * time.Minute)
	covered := map[string]bool{}
	lastAttempt := map[string]time.Time{}
	best := map[string]int{}
	for i, item := range candidates {
		region := regions[item.IP]
		if region == "" {
			continue
		}
		h := history[item.IP]
		if h.at.After(lastAttempt[region]) {
			lastAttempt[region] = h.at
		}
		if h.passed && h.at.After(renewBefore) {
			covered[region] = true
		}
		if !h.at.Before(priorityBefore) {
			continue
		}
		// Renew a working entrance first. Otherwise rotate through alternatives by age.
		j, found := best[region]
		if found {
			prev := history[candidates[j].IP]
			live := h.passed && h.at.After(expiresBefore)
			prevLive := prev.passed && prev.at.After(expiresBefore)
			if live != prevLive {
				if !live {
					continue
				}
			} else if h.passed != prev.passed {
				if !h.passed {
					continue
				}
			} else if h.passed || !h.at.Before(prev.at) {
				continue
			}
		}
		best[region] = i
	}
	var priority []int
	for region, i := range best {
		if !covered[region] {
			priority = append(priority, i)
		}
	}
	if len(priority) == 0 {
		return
	}
	sort.Slice(priority, func(i, j int) bool {
		a, b := priority[i], priority[j]
		ha, hb := history[candidates[a].IP], history[candidates[b].IP]
		liveA, liveB := ha.passed && ha.at.After(expiresBefore), hb.passed && hb.at.After(expiresBefore)
		if liveA != liveB {
			return liveA
		}
		if liveA && !ha.at.Equal(hb.at) {
			return ha.at.Before(hb.at)
		}
		x, y := lastAttempt[regions[candidates[a].IP]], lastAttempt[regions[candidates[b].IP]]
		if x.Equal(y) {
			return a < b
		}
		return x.Before(y)
	})
	selected := make(map[int]bool, len(priority))
	for _, i := range priority {
		selected[i] = true
	}
	ordered := make([]dnsCandidate, 0, len(candidates))
	next := 0
	for i, item := range candidates {
		if selected[i] {
			continue
		}
		// Keep one in every four addresses for the published/oldest-first queue.
		end := min(next+nodeCheckWorkers/nodeIPChecks-1, len(priority))
		for _, j := range priority[next:end] {
			ordered = append(ordered, candidates[j])
		}
		next = end
		ordered = append(ordered, item)
	}
	for _, j := range priority[next:] {
		ordered = append(ordered, candidates[j])
	}
	copy(candidates, ordered)
}

func (a *app) dnsCheckNodes(ctx context.Context, candidates []dnsCandidate) error {
	return a.dnsCheckNodesWithin(ctx, candidates, nodePublishBudget, "publish", nil, checkDNSNode)
}

type dnsNodeCheck func(context.Context, map[string]any, netip.Addr) (*certificateCheck, error)

func checkDNSNode(ctx context.Context, template map[string]any, ip netip.Addr) (*certificateCheck, error) {
	certificateCtx, stopCertificate := context.WithTimeout(ctx, 8*time.Second)
	certificate, err := checkCertificate(certificateCtx, template, ip)
	stopCertificate()
	if err == nil {
		proxyCtx, stopProxy := context.WithTimeout(ctx, 8*time.Second)
		_, err = probeMihomo(proxyCtx, template, ip, "https://www.gstatic.com/generate_204")
		stopProxy()
	}
	return certificate, err
}

func (a *app) dnsCheckNodesWithin(ctx context.Context, candidates []dnsCandidate, budget time.Duration, source string, regions map[string]string, check dnsNodeCheck) (roundErr error) {
	roundStart := time.Now()
	needed, completed, unfinished := 0, 0, 0
	skipped := false
	for _, item := range candidates {
		if item.Pool != "cf" && item.State != "failed" {
			needed++
		}
	}
	defer func() {
		log.Printf("node_recheck source=%s lock_skipped=%t candidates=%d completed=%d budget_unfinished=%d elapsed_ms=%d error=%t", source, skipped, needed, completed, unfinished, time.Since(roundStart).Milliseconds(), roundErr != nil)
	}()
	if source == "background" {
		if !nodeCheckMu.TryLock() {
			skipped = true
			return nil
		}
	} else {
		nodeCheckMu.Lock()
	}
	defer nodeCheckMu.Unlock()
	if needed == 0 {
		return nil
	}
	started := time.Now().UTC()
	rows, err := a.db.Query(ctx, `SELECT share_uri,
 (SELECT md5(string_agg(config_hash,',' ORDER BY config_hash)) FROM node_proxy_samples)
 FROM node_proxy_samples ORDER BY config_hash`)
	if err != nil {
		return err
	}
	var templates []map[string]any
	var samplesHash string
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw, &samplesHash); err != nil {
			break
		}
		template, _, parseErr := parseShare(raw)
		if parseErr != nil {
			rows.Close()
			return fmt.Errorf("已启用的加速节点配置无效，请检查节点设置")
		}
		templates = append(templates, template)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	// Rotate unfinished IPs to the front so the phase deadline cannot starve later addresses.
	checked := map[string]nodeCheckHistory{}
	published := map[string]bool{}
	current, err := a.db.Query(ctx, `WITH snapshots AS (
 SELECT report FROM dns_settings WHERE id
 UNION ALL
 (SELECT report FROM dns_sync_runs WHERE report->>'mode'='sync'
 AND jsonb_array_length(COALESCE(report->'records','[]'::jsonb))>0 ORDER BY id DESC LIMIT 1)
 ) SELECT DISTINCT published.ip FROM snapshots,
 LATERAL jsonb_array_elements(COALESCE(report->'records','[]'::jsonb)) record,
 LATERAL jsonb_array_elements_text(COALESCE(record->'current','[]'::jsonb) || COALESCE(record->'desired','[]'::jsonb)) published(ip)`)
	if err != nil {
		return err
	}
	for current.Next() {
		var ip string
		if err = current.Scan(&ip); err != nil {
			break
		}
		published[ip] = true
	}
	if err == nil {
		err = current.Err()
	}
	current.Close()
	if err != nil {
		return err
	}
	history, err := a.db.Query(ctx, `SELECT host(ip),checked_at,
 status='passed' AND COALESCE(delay_ms>0 AND delay_ms<'Infinity'::float8,false)
 FROM node_ip_health WHERE samples_hash=$1`, samplesHash)
	if err != nil {
		return err
	}
	for history.Next() {
		var ip string
		var entry nodeCheckHistory
		if err = history.Scan(&ip, &entry.at, &entry.passed); err != nil {
			break
		}
		checked[ip] = entry
	}
	if err == nil {
		err = history.Err()
	}
	history.Close()
	if err != nil {
		return err
	}
	orderNodeChecks(candidates, checked, published, regions, started)
	eligible := map[string]bool{}
	for _, item := range candidates {
		if item.Pool != "cf" && item.State == "healthy" {
			eligible[item.IP] = true
		}
	}
	var savePassed func(int, float64)
	var saveErr error
	if source == "background" {
		savePassed = func(i int, delay float64) {
			if saveErr == nil {
				item := candidates[i]
				item.Delay, item.HealthControl = delay, true
				saveErr = a.saveNodeHealth(ctx, samplesHash, started, []dnsCandidate{item}, []string{"passed"})
			}
		}
	}
	states, completed, unfinished := dnsCheckNodesBudget(ctx, templates, candidates, check, budget, savePassed)
	if saveErr != nil {
		return saveErr
	}
	if savePassed != nil {
		// Successful evidence and its recovery observation already committed together.
		for i, state := range states {
			if state == "passed" {
				states[i] = ""
			}
		}
		return a.saveNodeHealth(ctx, samplesHash, started, candidates, states)
	}
	if err := a.saveNodeHealth(ctx, samplesHash, started, candidates, states); err != nil {
		return err
	}
	return a.reuseUnfinishedNodeHealth(ctx, samplesHash, candidates, states, eligible)
}

// Budget exhaustion cannot invalidate a still-fresh complete check or refresh its age.
func (a *app) reuseUnfinishedNodeHealth(ctx context.Context, hash string, items []dnsCandidate, states []string, eligible map[string]bool) error {
	if hash == "" {
		return nil
	}
	rows, err := a.db.Query(ctx, `SELECT host(h.ip) FROM node_ip_health h
 JOIN ip_health_recovery r ON r.pool='node' AND r.ip=h.ip AND r.samples_hash=h.samples_hash
 AND r.checked_at=h.checked_at AND r.ready
 WHERE h.samples_hash=$1 AND h.samples_hash=(SELECT md5(string_agg(config_hash,',' ORDER BY config_hash)) FROM node_proxy_samples)
 AND h.status='passed' AND h.checked_at>now()-interval '15 minutes'`, hash)
	if err != nil {
		return err
	}
	defer rows.Close()
	usable := map[string]bool{}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return err
		}
		usable[ip] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range items {
		if states[i] == "" && eligible[items[i].IP] && usable[items[i].IP] && items[i].State == "unknown" {
			items[i].State, items[i].Reason = "healthy", "本轮检测未完成，沿用 15 分钟内完整通过且已完成恢复观察的结果"
		}
	}
	return nil
}

// Shared DNS entrances must work for every enabled accelerated TLS sample, with its own SNI.
// Old scan evidence and ICMP success cannot establish current TLS/proxy health.
func dnsCheckNodesWith(ctx context.Context, templates []map[string]any, candidates []dnsCandidate, check func(context.Context, map[string]any, netip.Addr) (*certificateCheck, error)) []string {
	states, _, _ := dnsCheckNodesBudget(ctx, templates, candidates, check, nodePublishBudget, nil)
	return states
}

func dnsCheckNodesBudget(ctx context.Context, templates []map[string]any, candidates []dnsCandidate, check dnsNodeCheck, budget time.Duration, onPassed func(int, float64)) ([]string, int, int) {
	phase, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	deadline, _ := phase.Deadline()
	type result struct {
		attempted, passed int
		delay             float64
		invalid           bool
		details           []nodeHealthAttempt
	}
	type job struct {
		candidate int
		ip        netip.Addr
		nodes     <-chan int
	}
	results := make([][]result, len(candidates))
	for index := range candidates {
		results[index] = make([]result, len(templates))
	}
	jobs := make(chan job)
	var progressMu sync.Mutex
	passedSamples := make([]int, len(candidates))
	var workers sync.WaitGroup
	for worker := 0; worker < nodeCheckWorkers; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := range jobs {
				for node := range j.nodes {
					r := &results[j.candidate][node]
					template := templates[node]
					for attempt := 0; attempt < 2 && phase.Err() == nil && time.Now().Before(deadline); attempt++ {
						attemptCtx, stop := context.WithTimeout(phase, 16*time.Second)
						checkStarted := time.Now()
						certificate, err := check(attemptCtx, template, j.ip)
						delay := float64(time.Since(checkStarted)) / float64(time.Millisecond)
						stop()
						network := fmt.Sprint(template["network"])
						if opts, ok := template["ws-opts"].(map[string]any); ok && opts["v2ray-http-upgrade"] == true {
							network = "httpupgrade"
						}
						detail := nodeHealthAttempt{Protocol: fmt.Sprint(template["type"]) + "/" + network, Certificate: certificate}
						if err != nil {
							detail.Error = err.Error()
							for _, key := range []string{"uuid", "password"} {
								if secret, ok := template[key].(string); ok && secret != "" {
									detail.Error = strings.ReplaceAll(detail.Error, secret, "[redacted]")
								}
							}
							if certificate != nil && certificate.Error != "" {
								detail.Error = certificate.Error
							}
						}
						r.details = append(r.details, detail)
						if certificate != nil && certificate.Status == "invalid" {
							r.invalid = true
							break
						}
						// Timer cancellation can lag behind its deadline; exhausted work is not IP failure.
						if phase.Err() != nil || !time.Now().Before(deadline) {
							break
						}
						r.attempted++
						if err == nil && certificate != nil && (certificate.Status == "passed" || certificate.Status == "not_required") {
							r.passed++
							r.delay = max(r.delay, delay)
						}
					}
					if onPassed != nil && r.passed == 2 {
						progressMu.Lock()
						passedSamples[j.candidate]++
						if passedSamples[j.candidate] == len(templates) {
							// All jobs for this IP have finished. Only failures need cross-IP controls.
							var delay float64
							for _, sample := range results[j.candidate] {
								delay = max(delay, sample.delay)
							}
							onPassed(j.candidate, delay)
						}
						progressMu.Unlock()
					}
				}
			}
		}()
	}
	states := make([]string, len(candidates))
dispatch:
	for index, item := range candidates {
		if item.Pool == "cf" || item.State == "failed" || len(templates) == 0 {
			continue
		}
		ip, err := netip.ParseAddr(item.IP)
		if err != nil || !publicMetadataPrefix(netip.PrefixFrom(ip, ip.BitLen())) {
			continue
		}
		// At most three workers drain this IP's samples. Others can start the next IP immediately.
		nodes := make(chan int, len(templates))
		for node := range templates {
			nodes <- node
		}
		close(nodes)
		for range min(nodeIPChecks, len(templates)) {
			select {
			case jobs <- job{index, ip, nodes}:
			case <-phase.Done():
				break dispatch
			}
		}
	}
	close(jobs)
	workers.Wait()
	completed, unfinished := 0, 0
	exhausted := ctx.Err() == nil && !time.Now().Before(deadline)
	if parentDeadline, ok := ctx.Deadline(); ok && !deadline.Before(parentDeadline) {
		exhausted = false
	}
	controls := make([]bool, len(templates))
	for _, row := range results {
		for node, r := range row {
			controls[node] = controls[node] || r.passed == 2
		}
	}
	for i := range candidates {
		item := &candidates[i]
		if item.Pool == "cf" || item.State == "failed" {
			continue
		}
		passed := len(templates) > 0
		complete, observedFailure := len(templates) > 0, false
		attempted := false
		failed, invalid := false, false
		item.HealthControl = len(templates) > 0
		item.Delay = 0
		for node, r := range results[i] {
			item.Delay = max(item.Delay, r.delay)
			item.HealthControl = item.HealthControl && controls[node]
			item.HealthAttempts = append(item.HealthAttempts, r.details...)
			attempted = attempted || r.attempted > 0 || r.invalid
			passed = passed && r.passed == 2
			complete = complete && r.attempted == 2
			observedFailure = observedFailure || r.attempted > r.passed
			invalid = invalid || r.invalid
			failed = failed || (r.attempted == 2 && r.passed == 0 && controls[node])
		}
		switch {
		case invalid:
			for _, attempt := range item.HealthAttempts {
				if dnsVerifiedInvalidPeer(attempt.Certificate, time.Now()) {
					item.explicitFailure = true
					break
				}
			}
			states[i] = "failed"
			item.State, item.Reason = "failed", "DNS 发布前复查：节点 SNI 证书验证失败"
		case failed:
			states[i] = "failed"
			item.State, item.Reason = "failed", "DNS 发布前复查：同一加速节点有健康对照 IP，本 IP 连续两次连接失败"
		case !passed:
			// Leave unstarted work at the front of the next background recheck.
			if attempted && (complete || observedFailure) {
				states[i] = "unknown"
			}
			if item.State != "pending" {
				item.State, item.Reason = "unknown", "DNS 发布前复查：未通过全部测试样本的两次检测，暂停入选"
				if len(item.HealthAttempts) == 0 && len(templates) > 0 {
					item.Reason = "本轮检测预算耗尽，尚未执行检测，等待后续轮次优先复查"
				}
			}
		default:
			states[i] = "passed"
		}
		if invalid || failed || complete {
			completed++
		} else if exhausted && len(templates) > 0 {
			if ip, err := netip.ParseAddr(item.IP); err == nil && publicMetadataPrefix(netip.PrefixFrom(ip, ip.BitLen())) {
				unfinished++
			}
		}
	}
	return states, completed, unfinished
}
