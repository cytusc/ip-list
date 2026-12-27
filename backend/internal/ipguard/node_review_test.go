package ipguard

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func reviewFixture(n int) ([]dnsCandidate, *nodeReviewPlan) {
	items := make([]dnsCandidate, n)
	for i := range items {
		items[i] = dnsCandidate{IP: fmt.Sprintf("8.8.%d.%d", i/250, i%250+1), State: "healthy"}
	}
	p := &nodeReviewPlan{}
	p.reset(items, "")
	for i, item := range items {
		e := p.entries[item.IP]
		e.published, e.verified, e.fast = i < 7, i < 53, i < 801
	}
	return items, p
}

func TestNodeReviewSchedule(t *testing.T) {
	items, p := reviewFixture(1636)
	now := time.Now()
	seen := map[string]bool{}
	for round := range 40 {
		at := now.Add(time.Duration(round) * 3 * time.Minute)
		batch := p.due(items, at)
		if len(batch) > 120 || len(batch) < 7 {
			t.Fatalf("batch size %d", len(batch))
		}
		for _, item := range items[:7] {
			if !slices.Contains(batch, item.IP) {
				t.Fatalf("round %d missing published %s", round, item.IP)
			}
		}
		for _, ip := range batch {
			e := p.entries[ip]
			if at.Sub(e.screened) < e.interval() {
				t.Fatalf("duplicate or early %s", ip)
			}
			e.screened = at
			seen[ip] = true
		}
	}
	if len(seen) != len(items) {
		t.Fatalf("starved %d", len(items)-len(seen))
	}
	p.reset(items[1:], "")
	if p.entries[items[0].IP] != nil || p.entries[items[1].IP].published {
		t.Fatal("removed entrance or publication retained")
	}
}

func TestNodeReviewScreenIsNotEvidence(t *testing.T) {
	items, p := reviewFixture(1636)
	now := time.Now()
	var calls atomic.Int64
	templates := make([]map[string]any, 23)
	p.samples["HKvmess"] = map[string]any{"type": "vmess"}
	e := p.entries[items[0].IP]
	e.country, e.protocol = "HK", "vmess"
	check := func(ctx context.Context, sample map[string]any, ip netip.Addr) (*certificateCheck, error) {
		calls.Add(1)
		if ip.String() == items[0].IP && sample["type"] != "vmess" {
			t.Error("wrong protocol")
		}
		return &certificateCheck{Status: "passed"}, nil
	}
	p.screen(t.Context(), templates, items, now, check)
	if !e.reachable || calls.Load() != 120 || len(items[0].HealthAttempts) != 0 || items[0].HealthControl {
		t.Fatalf("screen changed full evidence or exceeded budget: %+v calls=%d", items[0], calls.Load())
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	p.screen(ctx, templates, items, now.Add(time.Hour), check)
	if !e.screened.Equal(now) || calls.Load() != 120 {
		t.Fatal("cancellation replaced a hint")
	}
	calls.Store(0)
	var perSample [23]atomic.Int32
	for i := range templates {
		templates[i] = map[string]any{"index": i}
	}
	full := func(_ context.Context, sample map[string]any, _ netip.Addr) (*certificateCheck, error) {
		calls.Add(1)
		perSample[sample["index"].(int)].Add(1)
		return &certificateCheck{Status: "passed"}, nil
	}
	states, completed, _ := dnsCheckNodesBudget(t.Context(), templates, items[:1], full, time.Second, nil)
	for i := range perSample {
		if perSample[i].Load() != 2 {
			t.Fatalf("sample %d was not checked twice", i)
		}
	}
	if calls.Load() != 46 || completed != 1 || states[0] != "passed" {
		t.Fatalf("incomplete full validation: calls=%d %v", calls.Load(), states)
	}
}

func TestNodeReviewFailedScreenRechecksPublishedOnly(t *testing.T) {
	items, p := reviewFixture(8)
	now := time.Now()
	history := map[string]nodeCheckHistory{}
	for _, item := range items {
		history[item.IP] = nodeCheckHistory{now.Add(-3 * time.Minute), true}
		p.entries[item.IP].screened = now
	}
	p.entries[items[1].IP].reachable = true
	due := p.prioritize(items, history, nil, now)
	if len(due) != 6 || !history[items[0].IP].passed {
		t.Fatalf("failed hint should only queue published IPs for confirmation: %d", len(due))
	}
}

func TestNodeReviewPermutation(t *testing.T) {
	base, _ := reviewFixture(1636)
	items := slices.Clone(base)
	order := make([]int, len(base))
	for i := range order {
		order[i] = (i*7 + 2) % len(order)
	}
	want := slices.Clone(order)
	applyNodeOrder(items, order)
	for i, j := range want {
		if items[i].IP != base[j].IP {
			t.Fatalf("position %d got %s want %s", i, items[i].IP, base[j].IP)
		}
	}
}

func BenchmarkNodeReviewQueue(b *testing.B) {
	base, p := reviewFixture(1636)
	now := time.Now()
	history := make(map[string]nodeCheckHistory, len(base))
	for i, item := range base {
		history[item.IP] = nodeCheckHistory{now.Add(-time.Duration(i+1) * time.Minute), true}
	}
	for _, mode := range []string{"dns", "tiered"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				items := slices.Clone(base)
				if mode == "tiered" {
					p.due(items, now)
				}
				orderNodeChecks(items, history, nil, nil, now)
				if mode == "tiered" {
					items = p.prioritize(items, history, nil, now)
				}
				rotateNodeChecks(items, "8.8.1.1")
			}
		})
	}
}

func TestNodeReviewFullRecovery(t *testing.T) {
	base, p := reviewFixture(1636)
	history := map[string]nodeCheckHistory{}
	recovery := map[string]*healthRecovery{}
	start := time.Now()
	var cursor string
	for round := range 20 {
		now := start.Add(time.Duration(round) * 3 * time.Minute)
		items := slices.Clone(base)
		orderNodeChecks(items, history, nil, nil, now)
		items = p.prioritize(items, history, nil, now)
		rotateNodeChecks(items, cursor)
		if len(items) < 12 {
			t.Fatal("ordinary work lost")
		}
		cursor = items[8].IP
		for _, item := range items[:12] {
			if now.Sub(history[item.IP].at) < 5*time.Minute {
				t.Fatal("repeated fresh full check")
			}
			history[item.IP] = nodeCheckHistory{now, true}
			if recovery[item.IP] == nil {
				recovery[item.IP] = &healthRecovery{}
			}
			recovery[item.IP].observe("passed", now, true)
		}
	}
	for _, item := range base[:7] {
		if recovery[item.IP] == nil || recovery[item.IP].Rounds < 3 || start.Add(time.Hour).Sub(history[item.IP].at) >= 15*time.Minute {
			t.Fatalf("published entrance starved: %s", item.IP)
		}
	}
	ready, ordinary := 0, 0
	for ip, h := range recovery {
		if !p.entries[ip].verified {
			ordinary++
		} else if h.Rounds >= 3 && start.Add(time.Hour).Sub(history[ip].at) < 15*time.Minute {
			ready++
		}
	}
	t.Logf("one simulated hour, 12 full checks per round: published=7 ready_profiles=%d ordinary_seen=%d", ready, ordinary)
	if ready <= 7 || ordinary == 0 {
		t.Fatal("no room for recovery or rotation")
	}
}

func TestNodeReviewCurrentProfiles(t *testing.T) {
	a := paginationApp(t)
	ctx := t.Context()
	items, p := reviewFixture(5)
	path := filepath.Join(t.TempDir(), "published.json")
	if err := os.WriteFile(path, []byte(`{"verified_at":"2026-12-27T09:00:00Z","nodes":{"vmess":{"HK":{"telecom":"8.8.0.1"}},"vless":{"HK":{"telecom":"8.8.0.1"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	p.reset(items, path)
	var id string
	if err := a.db.QueryRow(ctx, `INSERT INTO latency_probes(name,token_hash) VALUES('line',$1) RETURNING id::text`, probeTokenHash(strings.Repeat("a", 40))).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PING_TIER_PRIMARY_PROBE_ID", "")
	t.Setenv("PING_TIER_SECONDARY_PROBE_ID", id)
	t.Setenv("URLTEST_NODES", `{"HK":"hk.example.org"}`)
	vmess := vmessFixture("hk.example.org")
	t.Setenv("URLTEST_VMESS_NODES", `{"HK":"`+vmess+`"}`)
	if _, err := a.db.Exec(ctx, `INSERT INTO node_test_samples(name,share_uri) VALUES('hk','vless://11111111-1111-4111-8111-111111111111@hk.example.org:443?type=grpc&security=tls&sni=hk.example.org');
 INSERT INTO available_ip_snapshot(ip,country) SELECT ('8.8.0.'||i)::inet,'HK' FROM generate_series(1,5) i`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx, `INSERT INTO route_quality(probe_id,ip,protocol,node_hash,measured_at,http_204_at,paired,ping_p50_ms,ping_p95_ms,urltest_p50_ms,urltest_p95_ms,gap_p50_ms,gap_p95_ms,downloads)
 SELECT $1,ip,CASE WHEN ip='8.8.0.3' THEN 'vmess' ELSE 'vless' END,
 CASE WHEN ip='8.8.0.3' THEN encode(sha256(convert_to($2,'UTF8')),'hex') WHEN ip='8.8.0.5' THEN repeat('0',32) ELSE n.config_hash END,
 now()-interval '30 days',CASE WHEN ip<>'8.8.0.4' THEN now()-interval '30 days' END,5,20,25,30,50,10,25,0
 FROM available_ip_snapshot CROSS JOIN node_proxy_samples n`, id, vmess); err != nil {
		t.Fatal(err)
	}
	if err := p.loadProfiles(ctx, a); err != nil {
		t.Fatal(err)
	}
	for i, item := range items {
		e := p.entries[item.IP]
		if e.published != (i == 0) || e.verified != (i < 3) {
			t.Fatalf("unexpected priority %s %+v", item.IP, e)
		}
	}
	if len(p.samples) != 2 {
		t.Fatal("missing representative protocol templates")
	}
}
