package ipguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSingBoxSpeedArchivePersistsEvidence(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	ip := netip.MustParseAddr("192.0.2.41")
	if _, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip) VALUES ($1::inet)`, ip.String()); err != nil {
		t.Fatal(err)
	}
	result := availableIPSpeedResult{Duration: 700, SpeedMiBs: 6.25, Engine: "sing-box", LatencyMS: 83, FirstMS: 251, ReusedMS: 83}
	if err := a.saveAvailableIPSpeedResult(ctx, ip, result, true); err != nil {
		t.Fatal(err)
	}
	var engine string
	var delay, first, reused int
	var speed float64
	var success bool
	if err := a.db.QueryRow(ctx, `SELECT measurement_engine,real_latency_ms,speed_mib_s,success,first_http_ms,reused_http_ms
 FROM available_ip_speed_tests WHERE ip=$1::inet`, ip.String()).Scan(&engine, &delay, &speed, &success, &first, &reused); err != nil {
		t.Fatal(err)
	}
	if engine != "sing-box" || delay != 83 || speed != 6.25 || !success || first != 251 || reused != 83 {
		t.Fatal(engine, delay, speed, success)
	}
	if err := a.saveAvailableIPSpeedResult(ctx, ip, availableIPSpeedResult{Engine: "sing-box", FailureKind: "grpc_transport_forbidden"}, false); err != nil {
		t.Fatal(err)
	}
	var kind string
	var previousPreserved, currentLatencyAbsent bool
	if err := a.db.QueryRow(ctx, `SELECT failure_kind,last_success_at IS NOT NULL AND speed_mib_s=6.25,
 first_http_ms IS NULL AND reused_http_ms IS NULL FROM available_ip_speed_tests WHERE ip=$1`, ip.String()).
		Scan(&kind, &previousPreserved, &currentLatencyAbsent); err != nil || kind != "grpc_transport_forbidden" || !previousPreserved || !currentLatencyAbsent {
		t.Fatalf("403 archive evidence: %q %t %t %v", kind, previousPreserved, currentLatencyAbsent, err)
	}
	if err := a.db.QueryRow(ctx, `SELECT count(*) FROM (`+probeCloudSpeedMembersSQL+`) AS wanted`).Scan(&delay); err != nil || delay != 0 {
		t.Fatalf("failed latest sample must not qualify: %d %v", delay, err)
	}
}

func TestDNSSpeedVisibleWhileAnotherMeasurementIsBlocked(t *testing.T) {
	a := paginationApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ips []netip.Addr
	var addresses []string
	for ip := netip.MustParseAddr("192.0.2.1"); len(ips) < availableIPSpeedSaveBatch+2; ip = ip.Next() {
		ips = append(ips, ip)
		addresses = append(addresses, ip.String())
	}
	if _, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip) SELECT unnest($1::inet[])`, addresses); err != nil {
		t.Fatal(err)
	}
	blocked := ips[len(ips)-1]
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.measureAvailableIPSpeeds(ctx, ips, nil, func(ctx context.Context, ip netip.Addr) (availableIPSpeedResult, error) {
			if ip == blocked {
				select {
				case <-release:
				case <-ctx.Done():
					return availableIPSpeedResult{}, ctx.Err()
				}
			}
			return availableIPSpeedResult{Duration: 1000, SpeedMiBs: 10}, nil
		})
	}()
	defer func() { close(release); <-done }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		var count int
		if err := a.db.QueryRow(ctx, `SELECT count(*) FROM available_ip_speed_tests WHERE success`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == len(ips)-1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("DNS can see %d of %d finished measurements while one is blocked", count, len(ips)-1)
		}
	}
	items := []dnsCandidate{{IP: addresses[0], State: "healthy"}, {IP: blocked.String(), State: "healthy"}}
	if err := a.filterDNSSlowIPs(ctx, items); err != nil || items[0].State != "healthy" || items[1].State != "pending" {
		t.Fatalf("unexpected DNS eligibility while round is running: %+v, err=%v", items, err)
	}
}

func TestDNSSpeedQueueReservesOneDueT1PerRegion(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	for _, key := range []string{"PING_TIER_PRIMARY_PROBE_ID", "PING_TIER_SECONDARY_PROBE_ID"} {
		var id string
		err := a.db.QueryRow(ctx, `INSERT INTO latency_probes(name,token_hash)
 VALUES ($1::text,convert_to($1::text,'UTF8')) RETURNING id::text`, key).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, id)
	}
	_, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip,country)
 SELECT '192.0.2.0'::inet + i,'HK' FROM generate_series(1,200) i;
 INSERT INTO available_ip_snapshot(ip,country) VALUES ('198.51.100.1','SG'),('198.51.100.2','SG');
 INSERT INTO available_ip_speed_tests(ip,checked_at,success) VALUES
 ('198.51.100.1',now()-interval '30 minutes',false),('198.51.100.2',now()-interval '10 minutes',false);
 INSERT INTO latency_probe_t1_members(ip,unicom_id,telecom_id)
 SELECT s.ip,u.id,d.id FROM available_ip_snapshot s,latency_probes u,latency_probes d
 WHERE s.country='SG' AND u.name='PING_TIER_PRIMARY_PROBE_ID' AND d.name='PING_TIER_SECONDARY_PROBE_ID'`)
	if err != nil {
		t.Fatal(err)
	}
	installSpeedTestTemplate(t, a)
	a.runAvailableIPSpeedRound(ctx, syntheticSpeedFailure)
	var selected, singapore int
	var oldestSelected bool
	err = a.db.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE s.country='SG'),
 coalesce(bool_or(t.ip='198.51.100.1'),false)
 FROM available_ip_speed_tests t JOIN available_ip_snapshot s USING(ip)
 WHERE t.checked_at>now()-interval '1 minute'`).Scan(&selected, &singapore, &oldestSelected)
	if err != nil || selected != availableIPSpeedTestRoundLimit || singapore != 1 || !oldestSelected {
		t.Fatalf("selected=%d singapore=%d oldest selected=%t err=%v", selected, singapore, oldestSelected, err)
	}
}

func TestAvailableIPSpeedSurvivesOutageAndRetries(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := a.db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO nodes(name,address,port,share_uri) VALUES('speed-fixture','sample.invalid',443,'vless://test@sample.invalid:443?type=grpc&security=tls');
 INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
 SELECT 'grpc',ip::inet,true,20,now(),md5('vless://test@sample.invalid:443?type=grpc&security=tls'),'{"status":"passed"}'::jsonb
 FROM unnest(ARRAY['192.0.2.1','192.0.2.2','192.0.2.3','192.0.2.4','192.0.2.5']) ip;
 INSERT INTO available_ip_speed_tests(ip,duration_ms,speed_mib_s,checked_at,success) VALUES
 ('192.0.2.1',1000,20,now(),true),
 ('192.0.2.2',1000,20,now()-interval '5 hours',true),
 ('192.0.2.3',0,0,now(),false),
 ('192.0.2.4',0,0,now()-interval '6 minutes',false);`)
	// Fresh health evidence is absent after an outage; an empty pool must not erase history.
	a.runAvailableIPSpeedTests(ctx)
	var count int
	if err := a.db.QueryRow(ctx, `SELECT count(*) FROM available_ip_speed_tests`).Scan(&count); err != nil || count != 4 {
		t.Fatalf("history lost while pool unavailable: count=%d err=%v", count, err)
	}
	verifyPoolFixture(t, a.db)
	// The page snapshot, not the health-gated node pool, is the speed-test
	// candidate set: every address shown as available must get a measurement.
	exec(`INSERT INTO available_ip_snapshot(ip)
 SELECT ip::inet FROM unnest(ARRAY['192.0.2.1','192.0.2.2','192.0.2.3','192.0.2.4','192.0.2.5']) ip`)
	// The upgrade backfills timestamps for successful results saved by older versions.
	exec(`ALTER TABLE available_ip_speed_tests DROP COLUMN last_success_at`)
	exec(schema)
	var lastSuccess time.Time
	if err := a.db.QueryRow(ctx, `SELECT last_success_at FROM available_ip_speed_tests WHERE ip='192.0.2.1'`).Scan(&lastSuccess); err != nil {
		t.Fatal(err)
	}
	var recentFailure time.Time
	if err := a.db.QueryRow(ctx, `SELECT checked_at FROM available_ip_speed_tests WHERE ip='192.0.2.3'`).Scan(&recentFailure); err != nil {
		t.Fatal(err)
	}
	// No template means no attempt: neither overwrite old success nor create a failure.
	a.runAvailableIPSpeedRound(ctx, func(context.Context, map[string]any, netip.Addr) (availableIPSpeedResult, error) {
		panic("measurement called without a template")
	})
	if err := a.db.QueryRow(ctx, `SELECT count(*) FROM available_ip_speed_tests WHERE ip='192.0.2.2' AND success`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("missing template changed old success: %d %v", count, err)
	}
	if err := a.db.QueryRow(ctx, `SELECT count(*) FROM available_ip_speed_tests WHERE ip='192.0.2.5'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("missing template created an unmeasured result: %d %v", count, err)
	}
	installSpeedTestTemplate(t, a)
	a.runAvailableIPSpeedRound(ctx, syntheticSpeedFailure)
	var success bool
	var checked time.Time
	if err := a.db.QueryRow(ctx, `SELECT success FROM available_ip_speed_tests WHERE ip='192.0.2.1'`).Scan(&success); err != nil || !success {
		t.Fatalf("fresh success was retested: %v %v", success, err)
	}
	for _, ip := range []string{"192.0.2.2", "192.0.2.4", "192.0.2.5"} {
		if err := a.db.QueryRow(ctx, `SELECT success,checked_at FROM available_ip_speed_tests WHERE ip=$1::inet`, ip).Scan(&success, &checked); err != nil || success || time.Since(checked) > time.Minute {
			t.Fatalf("due/recovered IP not retried: ip=%s success=%v checked=%v err=%v", ip, success, checked, err)
		}
	}
	if err := a.db.QueryRow(ctx, `SELECT checked_at FROM available_ip_speed_tests WHERE ip='192.0.2.3'`).Scan(&checked); err != nil || !checked.Equal(recentFailure) {
		t.Fatalf("recent failure retried too soon: %v %v", checked, err)
	}
	// A failed retry keeps successful metrics but cannot qualify for new DNS publication.
	ip := netip.MustParseAddr("192.0.2.1")
	if err := a.saveAvailableIPSpeedResult(ctx, ip, availableIPSpeedResult{}, false); err != nil {
		t.Fatal(err)
	}
	var duration int64
	var speed float64
	if err := a.db.QueryRow(ctx, `SELECT duration_ms,speed_mib_s,success FROM available_ip_speed_tests WHERE ip=$1::inet`, ip.String()).Scan(&duration, &speed, &success); err != nil || duration != 1000 || speed != 20 || success {
		t.Fatalf("failure erased successful metrics: %d %v %v %v", duration, speed, success, err)
	}
	items := []dnsCandidate{{IP: ip.String(), Country: "HK", State: "healthy"}}
	if err := a.filterDNSSlowIPs(ctx, items); err != nil || items[0].State != "pending" {
		t.Fatalf("historical speed qualified: %+v %v", items, err)
	}
	response := pageRequest(t, a.availableIPs, "/available-ips", 200)
	var listed []availableIP
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range listed {
		if item.IP == ip.String() {
			found = true
			if item.SpeedTest == nil || item.SpeedTest.Success || item.SpeedPassed || item.SpeedTest.SpeedMiBs != 20 || item.SpeedTest.LastSuccessAt == nil || !item.SpeedTest.LastSuccessAt.Equal(lastSuccess) {
				t.Fatalf("API lost historical speed or marked it current: %+v", item)
			}
		}
	}
	if !found {
		t.Fatal("recovered IP missing from API")
	}
	var retained time.Time
	if err := a.db.QueryRow(ctx, `SELECT last_success_at FROM available_ip_speed_tests WHERE ip=$1::inet`, ip.String()).Scan(&retained); err != nil || !retained.Equal(lastSuccess) {
		t.Fatalf("failure changed success timestamp: %v %v", retained, err)
	}
	if err := a.saveAvailableIPSpeedResult(ctx, ip, availableIPSpeedResult{Duration: 2000, SpeedMiBs: 30}, true); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRow(ctx, `SELECT duration_ms,speed_mib_s,success,last_success_at FROM available_ip_speed_tests WHERE ip=$1::inet`, ip.String()).Scan(&duration, &speed, &success, &retained); err != nil || duration != 2000 || speed != 30 || !success || !retained.After(lastSuccess) {
		t.Fatalf("recovery did not replace metrics: %d %v %v %v %v", duration, speed, success, retained, err)
	}
}

func TestInconclusiveGRPCKeepsPriorAvailability(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	const raw = "vless://test@server.invalid:443?type=grpc"
	if _, err := a.db.Exec(ctx, "INSERT INTO nodes(name,address,port,share_uri) VALUES('fixture','server.invalid',443,$1)", raw); err != nil {
		t.Fatal(err)
	}
	var hash string
	if err := a.db.QueryRow(ctx, "SELECT md5($1::text)", raw).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	job := scanJob{Protocol: "vless/grpc", ConfigHash: hash, FinishedAt: &now}
	job.Results = []scanResult{{IP: "192.0.2.24", Status: "success", Delay: 66}, {IP: "192.0.2.25", Status: "success", Delay: 99}}
	if err := a.saveIPResults(ctx, job); err != nil {
		t.Fatal(err)
	}
	next := now.Add(time.Minute)
	job.FinishedAt = &next
	job.Results = []scanResult{{IP: "192.0.2.24", Status: "inconclusive"}, {IP: "192.0.2.25", Status: "failed"}}
	if err := a.saveIPResults(ctx, job); err != nil {
		t.Fatal(err)
	}
	var available bool
	var latency int
	if err := a.db.QueryRow(ctx, "SELECT available,delay_ms FROM node_ip_pool WHERE ip='192.0.2.24'").Scan(&available, &latency); err != nil || !available || latency != 66 {
		t.Fatalf("403 must not invalidate prior evidence: available=%v delay=%d err=%v", available, latency, err)
	}
	if err := a.db.QueryRow(ctx, "SELECT available FROM node_ip_pool WHERE ip='192.0.2.25'").Scan(&available); err != nil || available {
		t.Fatalf("ordinary failed IP handling changed: available=%v err=%v", available, err)
	}
}

func installSpeedTestTemplate(t *testing.T, a *app) {
	t.Helper()
	if _, err := a.db.Exec(context.Background(), `INSERT INTO nodes(name,address,port,share_uri,enabled)
	VALUES('HK2-gRPC','sample.invalid',443,'vless://49f2f964-46d4-4ba6-a5f7-3fd4234a89a1@sample.invalid:443?type=grpc&security=tls',true)`); err != nil {
		t.Fatal(err)
	}
}

func syntheticSpeedFailure(context.Context, map[string]any, netip.Addr) (availableIPSpeedResult, error) {
	return availableIPSpeedResult{Engine: "sing-box", FailureKind: "timeout"}, errors.New("synthetic measurement failure")
}

func TestAvailableIPSpeedRoundReportsOutcomeWithoutInventingResults(t *testing.T) {
	for _, tc := range []struct {
		name, wantLog        string
		run, invalidTemplate bool
		result               availableIPSpeedResult
		measureErr           error
		rows, successes      int
	}{
		{name: "not run"},
		{name: "invalid template", run: true, invalidTemplate: true, wantLog: "定时 IP 测速跳过：HK2-gRPC 测速模板无效"},
		{name: "download failed after 204", run: true, wantLog: "latency_passed=1 download_passed=0 download_failed_after_204=1", result: availableIPSpeedResult{Engine: "sing-box", LatencyMS: 40, FailureKind: "download_failed"}, measureErr: errors.New("synthetic download timeout"), rows: 1},
		{name: "download passed below threshold", run: true, wantLog: "low=1 save_errors=0 latency_passed=1 download_passed=1 download_failed_after_204=0", result: availableIPSpeedResult{Engine: "sing-box", LatencyMS: 40, SpeedMiBs: 0.5}, rows: 1, successes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := paginationApp(t)
			ctx := context.Background()
			if _, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip,country) VALUES ('192.0.2.1','HK')`); err != nil {
				t.Fatal(err)
			}
			installSpeedTestTemplate(t, a)
			if tc.invalidTemplate {
				if _, err := a.db.Exec(ctx, `UPDATE nodes SET share_uri='not-a-valid-node' WHERE name='HK2-gRPC'`); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			writer := log.Writer()
			log.SetOutput(&output)
			t.Cleanup(func() { log.SetOutput(writer) })
			if tc.run {
				a.runAvailableIPSpeedRound(ctx, func(context.Context, map[string]any, netip.Addr) (availableIPSpeedResult, error) {
					return tc.result, tc.measureErr
				})
			}
			logged := output.String()
			if tc.wantLog == "" && logged != "" || tc.wantLog != "" && !strings.Contains(logged, tc.wantLog) {
				t.Fatalf("unexpected round log: %q, want %q", logged, tc.wantLog)
			}
			var rows, successes int
			if err := a.db.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE success) FROM available_ip_speed_tests`).Scan(&rows, &successes); err != nil || rows != tc.rows || successes != tc.successes {
				t.Fatalf("rows=%d successes=%d err=%v", rows, successes, err)
			}
		})
	}
}

func TestAvailableIPSpeedPilotRequiresSharedTransportEvidence(t *testing.T) {
	for _, tc := range []struct {
		name              string
		denials, prefixes int
		got204, want      bool
	}{
		{"cross-prefix rejection and no 204", 6, 4, false, true},
		{"only one rejected prefix", 24, 1, false, false},
		{"sparse rejection", 5, 5, false, false},
		{"only timeout", 0, 8, false, false},
		{"reaches target before download fails", 12, 8, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pilot []availableIPSpeedSample
			for i := range availableIPSpeedGateSample {
				result := availableIPSpeedResult{FailureKind: "timeout"}
				if i < tc.denials {
					result.FailureKind = "grpc_transport_forbidden"
				}
				if tc.got204 && i == availableIPSpeedGateSample-1 {
					result = availableIPSpeedResult{LatencyMS: 42, FailureKind: "download_failed"}
				}
				pilot = append(pilot, availableIPSpeedSample{IP: netip.AddrFrom4([4]byte{192, 0, byte(i % tc.prefixes), byte(i + 1)}), Result: result})
			}
			if blocked, _, _ := availableIPSpeedPilotBlocked(pilot); blocked != tc.want {
				t.Fatalf("blocked=%t want %t", blocked, tc.want)
			}
		})
	}
}

func TestAvailableIPSpeedPilotRotatesWithoutReorderingRemainder(t *testing.T) {
	ips := make([]netip.Addr, 30)
	for i := range ips {
		ips[i] = netip.AddrFrom4([4]byte{198, 18, byte(i), 1})
	}
	first, rest := availableIPSpeedPilotIPs(ips, 24)
	if len(first) != 24 || first[0] != ips[24] || first[6] != ips[0] || len(rest) != 6 {
		t.Fatalf("unexpected rotated selection: pilot=%v rest=%v", first, rest)
	}
	for i, ip := range rest {
		if ip != ips[18+i] {
			t.Fatalf("rest[%d]=%s instead of %s", i, ip, ips[18+i])
		}
	}
}

func TestAvailableIPSpeedPilotLimitsOutageAndResumesWithFreshResults(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	installSpeedTestTemplate(t, a)
	if _, err := a.db.Exec(ctx, "INSERT INTO available_ip_snapshot(ip,country) SELECT ('198.18.'|| n ||'.1')::inet,'HK' FROM generate_series(1,30) n; "+
		"INSERT INTO available_ip_speed_tests(ip,duration_ms,speed_mib_s,checked_at,success,last_success_at,measurement_engine,real_latency_ms) VALUES ('198.18.1.1',1000,20,now()-interval '5 hours 59 minutes',true,now()-interval '5 hours 59 minutes','sing-box',60), "+
		"('198.18.2.1',1000,20,now()-interval '6 hours 1 minute',true,now()-interval '6 hours 1 minute','sing-box',60)"); err != nil {
		t.Fatal(err)
	}
	var before time.Time
	if err := a.db.QueryRow(ctx, "SELECT checked_at FROM available_ip_speed_tests WHERE ip='198.18.1.1'").Scan(&before); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	a.runAvailableIPSpeedRound(ctx, func(context.Context, map[string]any, netip.Addr) (availableIPSpeedResult, error) {
		hits.Add(1)
		return availableIPSpeedResult{Engine: "sing-box", FailureKind: "grpc_transport_forbidden"}, errors.New("synthetic 403")
	})
	if hits.Load() != availableIPSpeedGateSample {
		t.Fatalf("outage measured %d candidates, want %d", hits.Load(), availableIPSpeedGateSample)
	}
	var after time.Time
	var success bool
	if err := a.db.QueryRow(ctx, "SELECT checked_at,success FROM available_ip_speed_tests WHERE ip='198.18.1.1'").Scan(&after, &success); err != nil || !success || !after.Equal(before) {
		t.Fatalf("outage replaced qualifying prior evidence: %v %t %v", after, success, err)
	}
	var count int
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM available_ip_speed_tests").Scan(&count); err != nil || count != 2 {
		t.Fatalf("outage created false candidate records: %d %v", count, err)
	}
	var fresh, expired bool
	if err := a.db.QueryRow(ctx, "SELECT coalesce(bool_or(ip='198.18.1.1'),false),coalesce(bool_or(ip='198.18.2.1'),false) FROM ("+probeCloudSpeedMembersSQL+") AS candidates").Scan(&fresh, &expired); err != nil || !fresh || expired {
		t.Fatalf("outage changed six-hour eligibility: fresh=%t expired=%t err=%v", fresh, expired, err)
	}
	hits.Store(0)
	a.runAvailableIPSpeedRound(ctx, func(context.Context, map[string]any, netip.Addr) (availableIPSpeedResult, error) {
		hits.Add(1)
		return availableIPSpeedResult{Engine: "sing-box", Duration: 1000, LatencyMS: 60, SpeedMiBs: 6}, nil
	})
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM available_ip_speed_tests WHERE success AND checked_at>$1 AND last_success_at=checked_at", before).Scan(&count); err != nil || count != 30 || hits.Load() != 30 {
		t.Fatalf("recovery did not archive each candidate exactly once: rows=%d calls=%d err=%v", count, hits.Load(), err)
	}
}
