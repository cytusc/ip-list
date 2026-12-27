package ipguard

import (
	"context"
	"encoding/json"
	"log"
	"net/netip"
	"os"
	"sort"
	"sync"
	"time"
)

// Owned by the single node maintenance loop. A screen is only a scheduling
// hint. It never writes health, advances recovery or extends a publication.
type nodeReviewPlan struct {
	entries map[string]*nodeReview
	regions map[string]string
	samples map[string]map[string]any
}

type nodeReview struct {
	published, verified, fast bool
	country, protocol         string
	screened                  time.Time
	reachable                 bool
}

func (p *nodeReviewPlan) reset(items []dnsCandidate, path string) {
	entries := make(map[string]*nodeReview, len(items))
	for _, item := range items {
		e := &nodeReview{}
		if prev := p.entries[item.IP]; prev != nil {
			e.screened, e.reachable = prev.screened, prev.reachable
		}
		entries[item.IP] = e
	}
	p.entries, p.samples = entries, make(map[string]map[string]any)
	for _, protocol := range []string{"vless", "vmess"} {
		if snapshot := readPublishedNodes(path, protocol); snapshot != nil {
			for _, group := range snapshot.Nodes {
				for _, ip := range group {
					if e := entries[ip]; e != nil {
						e.published, e.protocol = true, protocol
					}
				}
			}
		}
	}
}

func (p *nodeReviewPlan) loadProfiles(ctx context.Context, a *app) error {
	primary, secondary := pingTierProbeIDs()
	if primary == "" && secondary == "" {
		return nil
	}
	var vless, vmess map[string]string
	for key, dest := range map[string]*map[string]string{"URLTEST_NODES": &vless, "URLTEST_VMESS_NODES": &vmess} {
		*dest = map[string]string{}
		if raw := os.Getenv(key); raw != "" {
			if err := json.Unmarshal([]byte(raw), dest); err != nil {
				return err
			}
		}
	}
	rows, err := a.db.Query(ctx, `WITH templates AS (
 SELECT 'vless' AS protocol,n.* FROM (`+preferredNodesSQL+`) n UNION ALL
 SELECT 'vmess',key,value,encode(sha256(convert_to(value,'UTF8')),'hex') FROM jsonb_each_text($2::jsonb)
 ) SELECT t.protocol,t.country,t.share_uri,ARRAY(
 SELECT host(q.ip) FROM route_quality q JOIN latency_probes l ON l.id=q.probe_id AND l.enabled
 JOIN available_ip_snapshot s ON s.ip=q.ip AND s.country=t.country
 WHERE q.protocol=t.protocol AND q.node_hash=t.node_hash AND `+qualityVerifiedSQL+`
 AND l.id::text IN ($3,$4)) FROM templates t ORDER BY t.protocol`, vless, vmess, primary, secondary)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var protocol, country, raw string
		var ips []string
		if err := rows.Scan(&protocol, &country, &raw, &ips); err != nil {
			return err
		}
		if sample, err := preferredProbeTemplate(raw, ""); err == nil {
			p.samples[country+protocol] = sample
		}
		for _, ip := range ips {
			if e := p.entries[ip]; e != nil {
				e.verified = true
				if e.protocol == "" {
					e.protocol = protocol
				}
			}
		}
	}
	return rows.Err()
}

func (e *nodeReview) interval() time.Duration {
	switch {
	case e.published:
		return 3 * time.Minute
	case e.verified:
		return 6 * time.Minute
	case e.fast:
		return 45 * time.Minute
	default:
		return 2 * time.Hour
	}
}

// Reserve capacity for the oldest ordinary entries even when the preferred
// pool grows. A job that never started remains due on the next tick.
func (p *nodeReviewPlan) due(items []dnsCandidate, now time.Time) []string {
	var high, normal, slow []string
	for _, item := range items {
		e := p.entries[item.IP]
		// Query latency can vary by a few seconds between otherwise regular ticks.
		if item.Pool == "cf" || item.State != "healthy" || now.Sub(e.screened) < e.interval()-5*time.Second {
			continue
		}
		switch {
		case e.published || e.verified:
			high = append(high, item.IP)
		case e.fast:
			normal = append(normal, item.IP)
		default:
			slow = append(slow, item.IP)
		}
	}
	for _, queue := range [][]string{high, normal, slow} {
		sort.SliceStable(queue, func(i, j int) bool {
			a, b := p.entries[queue[i]], p.entries[queue[j]]
			if a.published != b.published {
				return a.published
			}
			return a.screened.Before(b.screened)
		})
	}
	const limit = nodeCheckWorkers * 10
	batch := make([]string, 0, limit)
	for len(batch) < limit && len(high)+len(normal)+len(slow) > 0 {
		for _, queue := range []struct {
			ips *[]string
			n   int
		}{{&high, 8}, {&normal, 3}, {&slow, 1}} {
			n := min(len(*queue.ips), queue.n, limit-len(batch))
			batch = append(batch, (*queue.ips)[:n]...)
			*queue.ips = (*queue.ips)[n:]
		}
	}
	return batch
}

func (p *nodeReviewPlan) screen(ctx context.Context, templates []map[string]any, items []dnsCandidate, now time.Time, check dnsNodeCheck) {
	started := time.Now()
	if len(templates) == 0 || ctx.Err() != nil {
		return
	}
	fallback := templates[0]
	for _, template := range templates {
		if template["network"] == "grpc" {
			fallback = template
			break
		}
	}
	batch := p.due(items, now)
	phase, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	jobs := make(chan string)
	var workers sync.WaitGroup
	for range min(nodeCheckWorkers, len(batch)) {
		workers.Go(func() {
			for raw := range jobs {
				ip, err := netip.ParseAddr(raw)
				if err != nil || !ip.Is4() || !publicMetadataPrefix(netip.PrefixFrom(ip, 32)) || phase.Err() != nil {
					continue
				}
				e := p.entries[raw]
				sample := p.samples[e.country+e.protocol]
				if sample == nil {
					sample = p.samples[e.country+"vless"]
				}
				if sample == nil {
					sample = fallback
				}
				attempt, stop := context.WithTimeout(phase, 6*time.Second)
				cert, err := check(attempt, sample, ip)
				stop()
				if phase.Err() == nil {
					e.screened = now
					e.reachable = err == nil && cert != nil && (cert.Status == "passed" || cert.Status == "not_required")
				}
			}
		})
	}
dispatch:
	for _, ip := range batch {
		select {
		case jobs <- ip:
		case <-phase.Done():
			break dispatch
		}
	}
	close(jobs)
	workers.Wait()
	completed, passed := 0, 0
	for _, ip := range batch {
		if e := p.entries[ip]; e.screened.Equal(now) {
			completed++
			if e.reachable {
				passed++
			}
		}
	}
	log.Printf("node_screen scheduled=%d completed=%d passed=%d elapsed_ms=%d", len(batch), completed, passed, time.Since(started).Milliseconds())
}

// Full checks need three spaced successes. Renew recent passes before starting
// another recovery streak. Reserve a place for DNS/T1 in each group, in
// addition to the independent oldest-pool rotation in rotateNodeChecks.
func (p *nodeReviewPlan) prioritize(items []dnsCandidate, history map[string]nodeCheckHistory, published map[string]bool, now time.Time) []dnsCandidate {
	var live, renew, profiles, fast, rest, deferred []int
	for i := range items {
		ip := items[i].IP
		e, h := p.entries[ip], history[ip]
		age := now.Sub(h.at)
		switch {
		case e.published && h.passed && !e.reachable && e.screened.After(h.at):
			// A failed screen requires confirmation, never immediate withdrawal.
			live = append(live, i)
		case age < 5*time.Minute:
			deferred = append(deferred, i)
		case e.published:
			live = append(live, i)
		case e.verified && h.passed && age < 15*time.Minute:
			if age >= 8*time.Minute {
				renew = append(renew, i)
			} else {
				deferred = append(deferred, i)
			}
		case e.verified && (e.reachable || e.screened.IsZero()):
			profiles = append(profiles, i)
		case e.fast && e.reachable && !published[ip] && p.regions[ip] == "":
			fast = append(fast, i)
		default:
			rest = append(rest, i)
		}
	}
	for _, queue := range [][]int{live, renew, profiles} {
		sort.SliceStable(queue, func(i, j int) bool {
			return history[items[queue[i]].IP].at.Before(history[items[queue[j]].IP].at)
		})
	}
	priority := append(append(append(live, renew...), profiles...), fast...)
	order := make([]int, 0, len(items))
	for len(priority)+len(rest) > 0 {
		if len(priority) > 0 && (len(order)%nodeGroupSize != nodeGroupSize-1 || len(rest) == 0) {
			order, priority = append(order, priority[0]), priority[1:]
		} else {
			order, rest = append(order, rest[0]), rest[1:]
		}
	}
	applyNodeOrder(items, append(order, deferred...))
	return items[:len(order)]
}
