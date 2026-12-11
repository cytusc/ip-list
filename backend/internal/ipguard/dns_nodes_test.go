package ipguard

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDNSPublishedHealthVisibleWhileAnotherIPIsBlocked(t *testing.T) {
	a := paginationApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const fast, slow = "1.1.1.1", "8.8.8.8"
	_, err := a.db.Exec(ctx, `INSERT INTO nodes(name,address,share_uri) VALUES
 ('sample','sample.example','vless://11111111-1111-4111-8111-111111111111@sample.example:443?type=grpc&security=tls'),
 ('second','second.example','vless://11111111-1111-4111-8111-111111111111@second.example:443?type=grpc&security=tls');
 UPDATE dns_settings SET report='{"mode":"sync","records":[{"current":["1.1.1.1"],"desired":["1.1.1.1"]}]}' WHERE id`)
	if err != nil {
		t.Fatal(err)
	}
	items := []dnsCandidate{{IP: fast, State: "healthy"}, {IP: slow, State: "healthy"}}
	release := make(chan struct{})
	secondSample := make(chan struct{})
	firstPassed := make(chan struct{})
	firstAttempts := 0
	waiting := make(chan struct{})
	var once sync.Once
	check := func(ctx context.Context, template map[string]any, ip netip.Addr) (*certificateCheck, error) {
		if ip.String() == slow {
			once.Do(func() { close(waiting) })
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else if template["server"] == "second.example" {
			select {
			case <-secondSample:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			firstAttempts++
			if firstAttempts == 2 {
				close(firstPassed)
			}
		}
		// A real round trip has measurable duration even on a coarse system clock.
		time.Sleep(time.Millisecond)
		return &certificateCheck{Status: "passed"}, nil
	}
	done := make(chan error, 1)
	go func() { done <- a.dnsCheckNodesWithin(ctx, items, 8*time.Second, "background", nil, check) }()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("round ended before the blocked check: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-firstPassed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	partial := []dnsCandidate{{IP: fast, State: "healthy"}}
	if err := a.loadDNSHuaweiNodeHealth(ctx, partial, nil); err != nil || partial[0].State != "pending" {
		t.Fatalf("partial sample set: %+v, %v", partial, err)
	}
	close(secondSample)
	deadline := time.Now().Add(3 * time.Second)
	for {
		read := []dnsCandidate{{IP: fast, State: "healthy"}, {IP: slow, State: "healthy"}}
		if err := a.loadDNSHuaweiNodeHealth(ctx, read, nil); err != nil {
			t.Fatal(err)
		}
		if read[1].State != "pending" {
			t.Fatalf("unfinished IP admitted: %+v", read[1])
		}
		if read[0].State == "healthy" {
			break
		}
		if time.Now().After(deadline) {
			var evidence string
			err := a.db.QueryRow(ctx, `SELECT status || ' delay=' || coalesce(delay_ms::text,'null') ||
 ' age=' || (now()-checked_at)::text || ' current_hash=' ||
 (samples_hash=(SELECT md5(string_agg(config_hash,',' ORDER BY config_hash)) FROM node_proxy_samples))::text
 FROM node_ip_health WHERE ip=$1::inet`, fast).Scan(&evidence)
			t.Fatalf("published IP still pending while an unrelated check is blocked: evidence=%q err=%v", evidence, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	version := func() string {
		var id string
		if err := a.db.QueryRow(ctx, `SELECT xmin::text FROM ip_health_recovery WHERE pool='node' AND ip=$1::inet`, fast).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	early := version()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if version() != early {
		t.Fatal("round end rewrote an already committed recovery observation")
	}
}

func TestDNSNodeRegionalRecheckOrder(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	var items []dnsCandidate
	for i := 1; i <= 200; i++ {
		items = append(items, dnsCandidate{IP: fmt.Sprintf("8.8.8.%d", i)})
	}
	for _, ip := range []string{"1.1.1.1", "1.0.0.1", "9.9.9.9", "4.2.2.2", "4.2.2.1"} {
		items = append(items, dnsCandidate{IP: ip})
	}
	regions := map[string]string{"1.1.1.1": "HK", "1.0.0.1": "HK", "9.9.9.9": "JP", "4.2.2.2": "DE", "4.2.2.1": "DE"}
	published := map[string]bool{"1.1.1.1": true, "4.2.2.2": true}
	history := map[string]nodeCheckHistory{
		"1.1.1.1": {now.Add(-14 * time.Minute), true},
		"4.2.2.2": {now.Add(-time.Minute), false},
	}
	orderNodeChecks(items, history, published, regions, now)
	first := []string{items[0].IP, items[1].IP, items[2].IP}
	for _, want := range []string{"1.1.1.1", "9.9.9.9", "4.2.2.1"} {
		if !slices.Contains(first, want) {
			t.Fatalf("first batch %v does not cover %s", first, want)
		}
	}
	history["9.9.9.9"] = nodeCheckHistory{now, true}
	orderNodeChecks(items, history, published, regions, now)
	if items[0].IP != "1.1.1.1" || items[1].IP != "4.2.2.1" || items[2].IP == "9.9.9.9" {
		t.Fatalf("fresh region displaced due work: %v", items[:3])
	}
}

func TestDNSNodeRenewsLiveRegionalProof(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	const live, expired = "1.1.1.1", "1.0.0.1"
	history := map[string]nodeCheckHistory{
		live:    {now.Add(-13 * time.Minute), true},
		expired: {now.Add(-15 * time.Minute), true},
	}
	regions := map[string]string{live: "HK", expired: "HK"}
	for _, tc := range []struct {
		name      string
		published map[string]bool
	}{
		{"neither published", nil},
		{"expired published", map[string]bool{expired: true}},
		{"live published", map[string]bool{live: true}},
		{"both published", map[string]bool{live: true, expired: true}},
	} {
		for _, pair := range [][]string{{live, expired}, {expired, live}} {
			items := []dnsCandidate{{IP: pair[0]}, {IP: pair[1]}}
			orderNodeChecks(items, history, tc.published, regions, now)
			if items[0].IP != live {
				t.Errorf("%s input=%v: first=%s, want live entrance %s", tc.name, pair, items[0].IP, live)
			}
		}
	}
	// A failed peer must not push HK's only live proof behind a full batch of slow regions.
	const failed = "1.0.0.2"
	regions[failed] = "HK"
	history[failed] = nodeCheckHistory{now.Add(-time.Minute), false}
	items := []dnsCandidate{{IP: expired}, {IP: failed}, {IP: live}}
	for i, region := range []string{"DE", "GB", "NL", "JP"} {
		ip := fmt.Sprintf("8.8.8.%d", i+1)
		regions[ip] = region
		items = append(items, dnsCandidate{IP: ip})
	}
	orderNodeChecks(items, history, map[string]bool{expired: true}, regions, now)
	states, completed, _ := dnsCheckNodesBudget(context.Background(), make([]map[string]any, nodeIPChecks+1), items,
		func(ctx context.Context, _ map[string]any, ip netip.Addr) (*certificateCheck, error) {
			if ip.String() == live {
				return &certificateCheck{Status: "passed"}, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}, 250*time.Millisecond, nil)
	for i, item := range items {
		if item.IP == live && (states[i] != "passed" || completed != 1) {
			t.Fatalf("live entrance state=%q, completed=%d", states[i], completed)
		}
	}
}

func TestDNSNodeCertificateDoesNotConsumeProxyBudget(t *testing.T) {
	items := []dnsCandidate{{IP: "1.1.1.1", State: "healthy"}}
	states, completed, unfinished := dnsCheckNodesBudget(context.Background(), []map[string]any{{}}, items,
		func(ctx context.Context, _ map[string]any, _ netip.Addr) (*certificateCheck, error) {
			timer := time.NewTimer(8100 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				return &certificateCheck{Status: "passed"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}, 30*time.Second, nil)
	if states[0] != "passed" || completed != 1 || unfinished != 0 {
		t.Fatalf("certificate plus proxy check was cut short: %v completed=%d unfinished=%d", states, completed, unfinished)
	}
}

func TestDNSNodeChecksLimitPerIPConcurrency(t *testing.T) {
	items := []dnsCandidate{{IP: "1.1.1.1"}, {IP: "8.8.8.8"}, {IP: "9.9.9.9"}, {IP: "8.8.4.4"}, {IP: "1.0.0.1"}}
	templates := make([]map[string]any, 8)
	var mu sync.Mutex
	active := map[string]int{}
	total, peak := 0, 0
	states, completed, unfinished := dnsCheckNodesBudget(context.Background(), templates, items,
		func(_ context.Context, _ map[string]any, ip netip.Addr) (*certificateCheck, error) {
			mu.Lock()
			active[ip.String()]++
			total++
			peak = max(peak, total)
			if active[ip.String()] > 3 {
				t.Errorf("same IP overloaded: %s active=%d", ip, active[ip.String()])
			}
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			mu.Lock()
			active[ip.String()]--
			total--
			mu.Unlock()
			return &certificateCheck{Status: "passed"}, nil
		}, time.Second, nil)
	if completed != len(items) || unfinished != 0 || peak < 4 {
		t.Fatalf("lost parallelism or starved an IP: completed=%d unfinished=%d peak=%d", completed, unfinished, peak)
	}
	for _, state := range states {
		if state != "passed" {
			t.Fatal("incomplete sample checks", states)
		}
	}
}

func TestDNSNodeSlowIPDoesNotBlockLaterCandidates(t *testing.T) {
	items := []dnsCandidate{{IP: "1.1.1.1"}, {IP: "8.8.8.8"}, {IP: "9.9.9.9"}, {IP: "8.8.4.4"}, {IP: "1.0.0.1"}}
	templates := make([]map[string]any, 23)
	slow := netip.MustParseAddr(items[0].IP)
	states, completed, unfinished := dnsCheckNodesBudget(context.Background(), templates, items,
		func(ctx context.Context, _ map[string]any, ip netip.Addr) (*certificateCheck, error) {
			if ip == slow {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &certificateCheck{Status: "passed"}, nil
		}, 300*time.Millisecond, nil)
	if !slices.Equal(states, []string{"", "passed", "passed", "passed", "passed"}) || completed != 4 || unfinished != 1 {
		t.Fatalf("states=%q completed=%d unfinished=%d", states, completed, unfinished)
	}
}

func TestNodeRoundCounters(t *testing.T) {
	check := func(context.Context, map[string]any, netip.Addr) (*certificateCheck, error) {
		time.Sleep(time.Millisecond)
		return &certificateCheck{Status: "passed"}, nil
	}
	for _, tc := range []struct {
		budget                time.Duration
		cancel                bool
		completed, unfinished int
	}{{time.Minute, false, 1, 0}, {0, false, 0, 1}, {0, true, 0, 0}} {
		ctx, cancel := context.WithCancel(context.Background())
		if tc.cancel {
			cancel()
		}
		items := []dnsCandidate{{IP: "8.8.8.8"}, {IP: "bad"}, {Pool: "cf"}, {State: "failed"}}
		_, completed, unfinished := dnsCheckNodesBudget(ctx, []map[string]any{{}}, items, check, tc.budget, nil)
		cancel()
		if completed != tc.completed || unfinished != tc.unfinished {
			t.Fatalf("budget=%v canceled=%t: completed=%d unfinished=%d", tc.budget, tc.cancel, completed, unfinished)
		}
		if tc.completed == 1 && items[0].Delay <= 0 {
			t.Fatal("complete proxy check did not retain measured latency")
		}
	}
}

// A deadline can pass before the cancellation timer gets CPU time.
type delayedDeadlineContext struct {
	context.Context
	at time.Time
}

func (c delayedDeadlineContext) Deadline() (time.Time, bool) { return c.at, true }

func TestDNSNodeDeadlineBeforeCancellation(t *testing.T) {
	ctx := delayedDeadlineContext{context.Background(), time.Now().Add(30 * time.Millisecond)}
	items := []dnsCandidate{{IP: "1.1.1.1", State: "healthy"}, {IP: "8.8.8.8", State: "healthy"}}
	control := make(chan struct{})
	var once sync.Once
	states := dnsCheckNodesWith(ctx, []map[string]any{{"type": "vless", "network": "grpc"}}, items,
		func(_ context.Context, _ map[string]any, ip netip.Addr) (*certificateCheck, error) {
			if ip.String() == "1.1.1.1" {
				once.Do(func() { close(control) })
				return &certificateCheck{Status: "passed"}, nil
			}
			<-control
			time.Sleep(time.Until(ctx.at) + time.Millisecond)
			return &certificateCheck{Status: "error"}, context.DeadlineExceeded
		})
	if states[0] != "passed" || states[1] != "" || items[1].State != "unknown" {
		t.Fatal("checker deadline became an IP failure", states, items)
	}
}

func TestDNSNodeRecheck(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outcomes map[string][]string
		want     map[string]string
	}{
		{"expired evidence", map[string][]string{"38.59.225.75": {"ok", "ok"}, "38.59.225.138": {"invalid"}}, map[string]string{"38.59.225.75": "healthy", "38.59.225.138": "failed"}},
		{"certificate failure without control", map[string][]string{"38.59.225.75": {"invalid"}, "38.59.225.138": {"invalid"}}, map[string]string{"38.59.225.75": "failed", "38.59.225.138": "failed"}},
		{"confirmed transport failure", map[string][]string{"38.59.225.75": {"ok", "ok"}, "38.59.225.138": {"timeout", "timeout"}}, map[string]string{"38.59.225.75": "healthy", "38.59.225.138": "failed"}},
		{"intermittent failure", map[string][]string{"38.59.225.75": {"ok", "ok"}, "38.59.225.138": {"timeout", "ok"}}, map[string]string{"38.59.225.75": "healthy", "38.59.225.138": "unknown"}},
		{"checker outage", map[string][]string{"38.59.225.75": {"timeout", "timeout"}, "38.59.225.138": {"timeout", "timeout"}}, map[string]string{"38.59.225.75": "unknown", "38.59.225.138": "unknown"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := []dnsCandidate{{IP: "38.59.225.75", State: "healthy", Delay: 164}, {IP: "38.59.225.138", State: "healthy", Delay: 165}, {IP: "1.1.1.1", Pool: "cf", State: "healthy"}, {IP: "8.8.8.8", State: "failed"}}
			var mu sync.Mutex
			calls := map[string]int{}
			check := func(ctx context.Context, template map[string]any, ip netip.Addr) (*certificateCheck, error) {
				time.Sleep(time.Millisecond)
				mu.Lock()
				defer mu.Unlock()
				if template["servername"] != "gb.062101.xyz" {
					t.Error("lost actual node SNI")
				}
				if len(tc.outcomes[ip.String()]) <= calls[ip.String()] {
					t.Errorf("unexpected check for %s", ip)
					return nil, errors.New("unexpected check")
				}
				outcome := tc.outcomes[ip.String()][calls[ip.String()]]
				calls[ip.String()]++
				switch outcome {
				case "ok":
					return &certificateCheck{Status: "passed"}, nil
				case "invalid":
					return &certificateCheck{Status: "invalid"}, errors.New("hostname mismatch")
				default:
					return nil, context.DeadlineExceeded
				}
			}
			dnsCheckNodesWith(context.Background(), []map[string]any{{"servername": "gb.062101.xyz"}}, items, check)
			for _, item := range items[:2] {
				if item.State != tc.want[item.IP] || calls[item.IP] != len(tc.outcomes[item.IP]) {
					t.Fatalf("%+v calls=%v", items, calls)
				}
			}
			if (items[0].State == "healthy" && items[0].Delay <= 0) || items[2].State != "healthy" || items[3].State != "failed" || calls["1.1.1.1"] != 0 || calls["8.8.8.8"] != 0 {
				t.Fatal("missing proxy latency or modified website pool or failed candidate", items)
			}
		})
	}
}

func TestDNSNodeChecksPrioritizeUnfinishedIPs(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `INSERT INTO node_ip_health(ip,samples_hash,status,checked_at) VALUES
 ('1.1.1.1','','passed',now()),('8.8.8.8','','passed',now()-interval '10 minutes')`); err != nil {
		t.Fatal(err)
	}
	items := []dnsCandidate{{IP: "1.1.1.1", State: "healthy"}, {IP: "8.8.8.8", State: "healthy"}, {IP: "9.9.9.9", State: "healthy"}}
	if err := a.dnsCheckNodes(ctx, items); err != nil {
		t.Fatal(err)
	}
	if items[0].IP != "9.9.9.9" || items[1].IP != "8.8.8.8" || items[2].IP != "1.1.1.1" {
		t.Fatal("completed IPs starved unfinished checks", items)
	}
}

func TestDNSNodeChecksPrioritizePublishedIPsAfterInterruptedRun(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `INSERT INTO node_ip_health(ip,samples_hash,status,checked_at) VALUES
 ('8.8.8.8','','passed',now()-interval '10 minutes');
 INSERT INTO dns_sync_runs(started_at,report) VALUES
 (now()-interval '5 minutes','{"mode":"sync","records":[{"current":["8.8.8.8"],"desired":["9.9.9.9"]}]}'),
 (now(),'{"mode":"sync","interrupted":true}');
 UPDATE dns_settings SET report='{"mode":"sync","interrupted":true}'`); err != nil {
		t.Fatal(err)
	}
	items := []dnsCandidate{{IP: "1.1.1.1", State: "healthy"}, {IP: "8.8.8.8", State: "healthy"}, {IP: "9.9.9.9", State: "healthy"}}
	if err := a.dnsCheckNodes(ctx, items); err != nil {
		t.Fatal(err)
	}
	if items[0].IP != "9.9.9.9" || items[1].IP != "8.8.8.8" || items[2].IP != "1.1.1.1" {
		t.Fatal("interrupted report starved published addresses", items)
	}
}

func TestDNSNodesRequireEachSample(t *testing.T) {
	// HK2 success cannot corroborate a failed EUGame probe.
	templates := []map[string]any{{"servername": "hk.example"}, {"servername": "gb.example"}}
	items := []dnsCandidate{{IP: "38.59.225.75", State: "healthy"}, {IP: "38.59.225.138", State: "healthy"}}
	dnsCheckNodesWith(context.Background(), templates, items, func(ctx context.Context, template map[string]any, ip netip.Addr) (*certificateCheck, error) {
		if template["servername"] == "gb.example" {
			return nil, context.DeadlineExceeded
		}
		return &certificateCheck{Status: "passed"}, nil
	})
	for _, item := range items {
		if item.State != "unknown" {
			t.Fatal("another SNI counted as a healthy control", items)
		}
	}
	// A working sample must not mask a certificate failure for another SNI.
	dnsCheckNodesWith(context.Background(), templates, items, func(ctx context.Context, template map[string]any, ip netip.Addr) (*certificateCheck, error) {
		if template["servername"] == "gb.example" && ip.String() == "38.59.225.138" {
			return &certificateCheck{Status: "invalid", ServerName: "gb.example", Attempts: 1, Fingerprint: strings.Repeat("a1", 32), CheckedAt: time.Now()}, errors.New("hostname mismatch")
		}
		return &certificateCheck{Status: "passed"}, nil
	})
	if items[0].State != "unknown" || items[1].State != "failed" {
		t.Fatal("promoted missing latency evidence or ignored wrong certificate", items)
	}
}

func TestDNSNodesUnknownEvidence(t *testing.T) {
	for _, noTemplates := range []bool{false, true} {
		items := []dnsCandidate{{IP: "38.59.225.75", State: "healthy"}}
		templates := []map[string]any{{"servername": "gb.example"}}
		ctx, cancel := context.WithCancel(context.Background())
		if noTemplates {
			templates = nil
		} else {
			cancel()
		}
		states := dnsCheckNodesWith(ctx, templates, items, func(context.Context, map[string]any, netip.Addr) (*certificateCheck, error) {
			t.Fatal("called after cancellation or without templates")
			return nil, nil
		})
		cancel()
		if items[0].State != "unknown" || states[0] != "" {
			t.Fatal("unstarted checks must not refresh proof age", items, states)
		}
	}
}

func TestDNSNodesRemoveWrongCertificateFromDomain(t *testing.T) {
	items := []dnsCandidate{{IP: "38.59.225.75", Country: "GB", State: "healthy", Delay: 164}, {IP: "38.59.225.138", Country: "GB", State: "healthy", Delay: 165}}
	dnsCheckNodesWith(context.Background(), []map[string]any{{"servername": "gb.example"}}, items, func(ctx context.Context, template map[string]any, ip netip.Addr) (*certificateCheck, error) {
		if ip.String() == "38.59.225.138" {
			return &certificateCheck{Status: "invalid"}, errors.New("hostname mismatch")
		}
		return &certificateCheck{Status: "passed"}, nil
	})
	dnsSelectLatency(items)
	plan := dnsBuildPlan(dnsTestConfig(), items, []dnsRemoteRecord{{ID: "gb", Name: "gb.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"38.59.225.75", "38.59.225.138"}}}, map[string]bool{"gb.reiiv.com/A": true}, false)
	if len(plan) != 1 || plan[0].Name != "gb.reiiv.com" || plan[0].Action != "update" || !slices.Equal(plan[0].Desired, []string{"38.59.225.75"}) {
		t.Fatal(plan)
	}
}

func TestDNSNodePublishGate(t *testing.T) {
	mockDNSTiers(t, nil)
	a := paginationApp(t)
	ctx := context.Background()
	_, err := a.db.Exec(ctx, `
 INSERT INTO nodes(name,address,port,share_uri) VALUES('grpc-sample','sample.invalid',443,'vless://test@sample.invalid:443?type=grpc&security=tls');
 INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
 SELECT 'grpc',ip::inet,true,40,now(),md5('vless://test@sample.invalid:443?type=grpc&security=tls'),'{"status":"passed"}'::jsonb
 FROM unnest(ARRAY['38.59.225.75','38.59.225.138']) ip;
 INSERT INTO dns_ip_locations(ip,country,policy_version) SELECT ip::inet,'GB',3 FROM unnest(ARRAY['38.59.225.75','38.59.225.138']) ip;
 INSERT INTO available_ip_speed_tests(ip,duration_ms,speed_mib_s,checked_at,success)
 SELECT ip::inet,1000,20,now(),true FROM unnest(ARRAY['38.59.225.75','38.59.225.138']) ip;
 INSERT INTO latency_probes(name,token_hash,last_seen,heartbeat_at) VALUES('selected','selected',now(),now());
 INSERT INTO latency_probe_results(probe_id,ip,success,delay_ms,checked_at)
 SELECT id,ip::inet,true,165,now()-make_interval(secs=>age) FROM latency_probes
 CROSS JOIN unnest(ARRAY['38.59.225.75','38.59.225.138']) ip CROSS JOIN generate_series(1,121,20) age;
 INSERT INTO dns_managed_records(domain,zone_id,name,type) VALUES('reiiv.com','dns-test-zone','gb.reiiv.com','A');`)
	if err != nil {
		t.Fatal(err)
	}
	seedDNSProxyHealth(t, a)
	if _, err = a.db.Exec(ctx, `UPDATE node_ip_pool SET certificate=jsonb_build_object('status','invalid','server_name','sample.invalid','attempts',1,'sha256',repeat('a1',32),'checked_at',now()) WHERE ip='38.59.225.138';
 INSERT INTO available_ip_snapshot SELECT * FROM available_ip_snapshot_source`); err != nil {
		t.Fatal(err)
	}
	fake := &dnsFakeProvider{records: []dnsRemoteRecord{{ID: "gb", Name: "gb.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"38.59.225.75", "38.59.225.138"}}}}
	for _, mode := range []string{"preview", "sync"} {
		report := dnsReport{Mode: mode}
		if err := a.executeDNS(ctx, dnsTestConfig(), &report, fake); err != nil {
			t.Fatal(err)
		}
		if len(report.Records) != 1 || report.Records[0].Action != "update" || !slices.Equal(report.Records[0].Desired, []string{"38.59.225.75"}) {
			t.Fatalf("mode=%s report=%+v", mode, report)
		}
		if mode == "preview" && len(fake.writes) != 0 || mode == "sync" && len(fake.writes) != 1 {
			t.Fatal("unexpected cloud writes", fake.writes)
		}
	}
}

func TestDNSNodeInvalidSample(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	_, err := a.db.Exec(ctx, `INSERT INTO nodes(name,address,share_uri) VALUES('invalid','sample.invalid','vless://test@sample.invalid:443?type=grpc&security=tls')`)
	if err != nil {
		t.Fatal(err)
	}
	err = a.dnsCheckNodes(ctx, []dnsCandidate{{IP: "38.59.225.75", State: "healthy"}})
	if err == nil {
		t.Fatal("accepted invalid gRPC sample")
	}
}

func TestDNSUnknownProxyCannotRestoreRejectedProbeIP(t *testing.T) {
	items := []dnsCandidate{{IP: "1.1.1.1", State: "pending", Reason: "success ratio too low"}}
	template := map[string]any{"type": "vless", "network": "ws", "uuid": "private-uuid", "password": "private-password", "ws-opts": map[string]any{"v2ray-http-upgrade": true}}
	dnsCheckNodesWith(context.Background(), []map[string]any{template}, items, func(context.Context, map[string]any, netip.Addr) (*certificateCheck, error) {
		return nil, errors.New("proxy failure private-uuid private-password")
	})
	if items[0].State != "pending" {
		t.Fatal("unknown check preserved rejected IP", items)
	}
	if len(items[0].HealthAttempts) != 2 {
		t.Fatal("attempt history missing", items)
	}
	for _, attempt := range items[0].HealthAttempts {
		if strings.Contains(attempt.Error, "private-") || attempt.Protocol != "vless/httpupgrade" {
			t.Fatal("diagnostics leaked credentials or lost transport", attempt)
		}
	}
}

func TestDNSNodePartialBudgetDoesNotResetRecovery(t *testing.T) {
	for _, negative := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		items := []dnsCandidate{{IP: "8.8.8.8", State: "healthy"}}
		firstDone := make(chan struct{})
		calls := 0
		states := dnsCheckNodesWith(ctx, []map[string]any{{"network": "grpc"}, {"network": "ws"}}, items,
			func(ctx context.Context, template map[string]any, _ netip.Addr) (*certificateCheck, error) {
				if template["network"] == "grpc" {
					calls++
					if calls == 2 {
						close(firstDone)
					}
					if negative && calls == 1 {
						return nil, errors.New("completed connection failure")
					}
					return &certificateCheck{Status: "passed"}, nil
				}
				<-firstDone
				<-ctx.Done()
				return nil, ctx.Err()
			})
		cancel()
		want := ""
		if negative {
			want = "unknown"
		}
		if states[0] != want || items[0].State != "unknown" {
			t.Fatalf("negative=%v states=%v items=%+v", negative, states, items)
		}
	}
}

func TestDNSReuseUnfinishedNodeHealth(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	_, err := a.db.Exec(ctx, `INSERT INTO nodes(name,address,share_uri) VALUES
 ('sample','sample.example','vless://11111111-1111-4111-8111-111111111111@sample.example:443?type=grpc&security=tls')`)
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	if err = a.db.QueryRow(ctx, `SELECT md5(string_agg(config_hash,',' ORDER BY config_hash)) FROM node_proxy_samples`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, status, state string
		ready, eligible     bool
		age                 time.Duration
		hash                string
		want                bool
	}{
		{"fresh complete proof", "passed", "unknown", true, true, time.Minute, hash, true},
		{"expired proof", "passed", "unknown", true, true, 16 * time.Minute, hash, false},
		{"old sample set", "passed", "unknown", true, true, time.Minute, "old", false},
		{"still recovering", "passed", "unknown", false, true, time.Minute, hash, false},
		{"failed proof", "failed", "unknown", true, true, time.Minute, hash, false},
		{"unknown proof", "unknown", "unknown", true, true, time.Minute, hash, false},
		{"latency rejected", "passed", "pending", true, true, time.Minute, hash, false},
		{"not originally eligible", "passed", "unknown", true, false, time.Minute, hash, false},
		{"new connection failure", "passed", "unknown", true, true, time.Minute, hash, false},
		{"wrong certificate", "passed", "failed", true, true, time.Minute, hash, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now().UTC().Add(-tc.age)
			_, err := a.db.Exec(ctx, `INSERT INTO node_ip_health(ip,samples_hash,status,checked_at) VALUES('8.8.8.8',$1,$2,$3)
   ON CONFLICT(ip) DO UPDATE SET samples_hash=excluded.samples_hash,status=excluded.status,checked_at=excluded.checked_at`, tc.hash, tc.status, at)
			if err != nil {
				t.Fatal(err)
			}
			_, err = a.db.Exec(ctx, `INSERT INTO ip_health_recovery(pool,ip,samples_hash,checked_at,ready,state) VALUES('node','8.8.8.8',$1,$2,$3,'{}')
   ON CONFLICT(pool,ip) DO UPDATE SET samples_hash=excluded.samples_hash,checked_at=excluded.checked_at,ready=excluded.ready`, tc.hash, at, tc.ready)
			if err != nil {
				t.Fatal(err)
			}
			states := []string{""}
			if tc.name == "new connection failure" {
				states[0] = "unknown"
			}
			if tc.name == "wrong certificate" {
				states[0] = "failed"
			}
			items := []dnsCandidate{{IP: "8.8.8.8", State: tc.state}}
			if err = a.reuseUnfinishedNodeHealth(ctx, hash, items, states, map[string]bool{"8.8.8.8": tc.eligible}); err != nil {
				t.Fatal(err)
			}
			if (items[0].State == "healthy") != tc.want {
				t.Fatalf("unexpected admission: %+v", items)
			}
			var saved time.Time
			if err = a.db.QueryRow(ctx, `SELECT checked_at FROM node_ip_health WHERE ip='8.8.8.8'`).Scan(&saved); err != nil || saved.Sub(at).Abs() > time.Microsecond {
				t.Fatalf("reused proof timestamp changed: %s %v", saved, err)
			}
		})
	}
}
