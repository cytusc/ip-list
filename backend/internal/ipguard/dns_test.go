package ipguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func dnsTestConfig() dnsConfig {
	return dnsConfig{Domain: "reiiv.com", Provider: "huawei", Interval: 300, TTL: 300, MaxIPs: 10, Window: 5, MinSuccess: 80}
}

// Single-IP route/transport fixtures model a complete replacement at a cap
// of one; short-pool protections at cap five are exercised separately.
func dnsSingleIPTestConfig() dnsConfig {
	c := dnsTestConfig()
	c.MaxIPs = 1
	return c
}

func TestDNSCandidateProvider(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	_, err := a.db.Exec(ctx, `
 INSERT INTO nodes(name,address,port,share_uri) VALUES('provider-test','sample.invalid',443,'vless://test@sample.invalid:443?type=grpc&security=tls');
 INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
 SELECT 'grpc',ip::inet,true,10,now(),md5('vless://test@sample.invalid:443?type=grpc&security=tls'),'{"status":"passed"}'::jsonb
 FROM unnest(ARRAY['192.0.2.1','2001:db8::1','198.51.100.1','198.51.100.2']) ip;
 INSERT INTO ip_blacklist(ip) VALUES('198.51.100.2');
 INSERT INTO networks(name,cidr,provider,enabled) VALUES
 ('broad','192.0.0.0/16','宽网段运营商',true),
 ('specific','192.0.2.0/24','精确运营商',true),
 ('disabled','192.0.2.1/32','停用运营商',false),
 ('ipv6','2001:db8::/32','IPv6 运营商',true);
 INSERT INTO available_ip_snapshot SELECT * FROM available_ip_snapshot_source;`)
	if err != nil {
		t.Fatal(err)
	}
	candidates, _, err := a.dnsCandidates(ctx, dnsTestConfig())
	if err != nil || len(candidates) != 2 {
		t.Fatalf("candidates=%+v err=%v", candidates, err)
	}
	want := map[string]string{"192.0.2.1": "精确运营商", "198.51.100.1": ""}
	for _, candidate := range candidates {
		if provider, ok := want[candidate.IP]; !ok || provider != candidate.Provider {
			t.Fatalf("unexpected provider: %+v", candidate)
		}
	}
}

func TestDNSInterruption(t *testing.T) {
	for _, tc := range []struct {
		name    string
		runErr  error
		err     error
		want    bool
		contain string
	}{
		{"service stop", context.Canceled, fmt.Errorf("DNS 发布前节点复查失败: %w", context.Canceled), true, "服务重启"},
		{"run deadline", context.DeadlineExceeded, context.DeadlineExceeded, true, "本轮 DNS 同步达到执行时限"},
		{"provider timeout", nil, fmt.Errorf("查询华为云解析失败: %w", context.DeadlineExceeded), true, "子请求超时，下轮重新核对：查询华为云解析失败"},
		{"child canceled", nil, context.Canceled, true, "子请求取消"},
		{"real failure", nil, errors.New("查询华为云解析失败"), false, ""},
		{"validation failure", nil, errors.New("请输入有效的托管域名"), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message, interrupted := dnsInterruption(tc.runErr, tc.err)
			if interrupted != tc.want || !strings.Contains(message, tc.contain) {
				t.Fatalf("message=%q interrupted=%v", message, interrupted)
			}
		})
	}
}

func TestDNSRunNextInterval(t *testing.T) {
	a := paginationApp(t)
	cfg := dnsTestConfig()
	cfg.Provider = "cloudflare"
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDFLARE_API_TOKEN", "test-token")
	for _, tc := range []struct {
		name                string
		wantSeconds         int
		interrupted, failed bool
	}{
		{"deadline", 5, true, false},
		{"canceled", 5, true, false},
		{"provider error", 300, false, true},
		{"completed", 300, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := a.db.Exec(context.Background(), "UPDATE dns_settings SET config=$1,requested='sync',report='{}'", string(raw)); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch tc.name {
				case "canceled":
					cancel()
					<-r.Context().Done()
				case "deadline":
					<-r.Context().Done()
				case "provider error":
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				default:
					if r.URL.Path == "/zones" {
						fmt.Fprint(w, `{"success":true,"result":[{"id":"test","name":"reiiv.com","status":"active"}]}`)
					} else {
						fmt.Fprint(w, `{"success":true,"result":[]}`)
					}
				}
			}))
			defer server.Close()
			t.Setenv("CLOUDFLARE_API_BASE", server.URL)
			a.runDNSOnce(ctx)
			var seconds int
			var interrupted, failed bool
			err := a.db.QueryRow(context.Background(), `SELECT round(extract(epoch FROM next_run_at-(report->>'finished_at')::timestamptz))::int,
 COALESCE((report->>'interrupted')::boolean,false),report ? 'error' FROM dns_settings WHERE id AND NOT running`).Scan(&seconds, &interrupted, &failed)
			if err != nil || seconds != tc.wantSeconds || interrupted != tc.interrupted || failed != tc.failed {
				t.Fatalf("next run in %ds (want %ds), interrupted=%t failed=%t err=%v", seconds, tc.wantSeconds, interrupted, failed, err)
			}
		})
	}
}

func TestDNSHealth(t *testing.T) {
	now := time.Now()
	sample := func(seconds int, ok bool) dnsSample {
		return dnsSample{At: now.Add(time.Duration(-seconds) * time.Second), Success: ok, Delay: 39}
	}
	for _, tc := range []struct {
		name    string
		samples []dnsSample
		want    string
	}{
		{"stable", []dnsSample{sample(80, true), sample(40, true), sample(1, true)}, "healthy"},
		{"brief total outage remains unconfirmed", []dnsSample{sample(120, false), sample(60, false), sample(1, false)}, "pending"},
		{"short loss", []dnsSample{sample(120, true), sample(40, true), sample(1, false)}, "pending"},
		{"poor success ratio with latest success", []dnsSample{sample(90, false), sample(40, false), sample(1, true)}, "pending"},
		{"stale", []dnsSample{sample(240, true), sample(180, true)}, "unknown"},
		{"sparse", []dnsSample{sample(40, true), sample(1, true)}, "unknown"},
		{"future ignored", []dnsSample{sample(-30, true), sample(1, true)}, "unknown"},
		{"missing", nil, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := dnsProbeHealth(tc.samples, now, 90*time.Second, dnsTestConfig())
			if got != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
}

func TestDNSCountryAndDesired(t *testing.T) {
	for _, code := range []string{"HK", "MO", "TW", "JP", "US"} {
		if dnsCountry(code) != strings.ToLower(code) {
			t.Fatal(code)
		}
	}
	for _, code := range []string{"ZZ", "EU", "001", "hk.foo", ""} {
		if dnsCountry(code) != "" {
			t.Fatal(code)
		}
	}
	c := dnsTestConfig()
	c.MaxIPs = 1
	candidates := []dnsCandidate{
		{IP: "191.222.220.126", Country: "HK", State: "healthy", Delay: 39},
		{IP: "47.243.169.208", Country: "HK", State: "healthy", Delay: 55},
		{IP: "103.135.251.114", Country: "HK", State: "failed"},
		{IP: "8.8.8.8", Country: "US", State: "unknown"},
		{IP: "2606:4700:4700::1111", Country: "JP", State: "healthy", Delay: 20},
		{IP: "127.0.0.1", Country: "HK", State: "healthy"},
	}
	desired := dnsDesired(c, candidates)
	if len(desired) != 2 || !slices.Equal(desired["hk.reiiv.com/A"].Desired, []string{"191.222.220.126"}) {
		t.Fatal(desired)
	}
	c.Domain = "REIIV.COM."
	if err := c.validate(); err != nil || c.Domain != "reiiv.com" {
		t.Fatal(c, err)
	}
	c.Domain = "bad/host"
	if c.validate() == nil {
		t.Fatal("accepted invalid domain")
	}
}

func TestDNSContinuousFailurePolicy(t *testing.T) {
	now := time.Now()
	c := dnsTestConfig()
	c.MinSuccess = 1
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	sample := func(seconds int, ok bool) dnsSample {
		return dnsSample{At: now.Add(-time.Duration(seconds) * time.Second), Success: ok, Delay: 70}
	}
	for _, tc := range []struct {
		name    string
		samples []dnsSample
		want    string
	}{
		{"intermittent loss below 80 percent", []dnsSample{sample(120, true), sample(100, false), sample(80, false), sample(60, true), sample(40, false), sample(20, true), sample(1, true)}, "healthy"},
		{"brief latest timeout", []dnsSample{sample(100, true), sample(80, false), sample(60, true), sample(40, true), sample(20, false), sample(1, false)}, "healthy"},
		{"continuous failure under five minutes", []dnsSample{sample(100, true), sample(61, false), sample(41, false), sample(21, false), sample(1, false)}, "healthy"},
		{"never reached briefly", []dnsSample{sample(81, false), sample(61, false), sample(41, false), sample(21, false), sample(1, false)}, "pending"},
		{"missing reports interrupt failure streak", []dnsSample{sample(200, false), sample(1, false)}, "unknown"},
		{"old success and brief recent timeout stays eligible", []dnsSample{sample(100, true), sample(20, false), sample(1, false)}, "healthy"},
		{"stale samples", []dnsSample{sample(240, true), sample(180, true)}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, delay := dnsProbeHealth(tc.samples, now, 90*time.Second, c)
			if got != tc.want || got == "healthy" && delay != 70 {
				t.Fatalf("state=%s delay=%v, want %s", got, delay, tc.want)
			}
		})
	}
}

func TestDNSJapaneseIPSelectionCapsAtFiveAfterTieBreak(t *testing.T) {
	ips := []string{"45.66.129.24", "45.66.129.48", "45.66.129.225", "45.66.129.247", "45.153.245.217", "152.175.34.232", "152.175.36.150", "191.222.212.167", "191.222.214.71"}
	candidates := []dnsCandidate{{IP: "103.135.251.114", Country: "JP", State: "failed"}}
	for _, ip := range ips {
		candidates = append(candidates, dnsCandidate{IP: ip, Country: "JP", State: "healthy", Delay: 70})
	}
	plan := dnsBuildPlan(dnsTestConfig(), candidates, nil, nil, false)
	if len(plan) != 1 || plan[0].Name != "jp.reiiv.com" || len(plan[0].Desired) != 5 {
		t.Fatalf("expected five distinct healthy IPs in Japan record: %+v", plan)
	}
	slices.Sort(ips)
	for _, ip := range ips[:5] {
		if !slices.Contains(plan[0].Desired, ip) {
			t.Fatalf("healthy IP missing: %s", ip)
		}
	}
}

func TestDNSPlans(t *testing.T) {
	c := dnsTestConfig()
	hk := dnsRemoteRecord{ID: "hk", Name: "hk.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"103.135.251.114", "191.222.220.126"}}
	healthy := []dnsCandidate{{IP: "191.222.220.126", Country: "HK", State: "healthy"}, {IP: "8.8.8.8", Country: "US", State: "healthy"}, {IP: "103.135.251.114", Country: "HK", State: "failed"}}
	p := dnsBuildPlan(c, healthy, []dnsRemoteRecord{hk}, nil, false)
	if len(p) != 3 || p[0].Action != "hold" || !sameSet(p[0].Desired, hk.Values) || p[2].Name != "us.reiiv.com" || p[2].Action != "create" {
		t.Fatal(p)
	}
	for _, tc := range []struct {
		name      string
		ips       []dnsCandidate
		records   []dnsRemoteRecord
		managed   map[string]bool
		uncertain bool
		want      string
	}{
		{"monitor outage", healthy, []dnsRemoteRecord{hk}, nil, true, "hold"},
		{"unknown country sample", append(healthy, dnsCandidate{IP: "47.243.107.190", Country: "HK", State: "unknown"}), []dnsRemoteRecord{hk}, nil, false, "hold"},
		{"owned empty", nil, []dnsRemoteRecord{hk}, map[string]bool{"hk.reiiv.com/A": true}, false, "hold"},
		{"unowned empty", nil, []dnsRemoteRecord{hk}, nil, false, "hold"},
		{"duplicate line", healthy, []dnsRemoteRecord{hk, hk}, nil, false, "hold"},
		{"cname", healthy, []dnsRemoteRecord{hk, {ID: "cname", Name: "hk.reiiv.com", Type: "CNAME"}}, nil, false, "hold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := dnsBuildPlan(c, tc.ips, tc.records, tc.managed, tc.uncertain)
			if got[0].Action != tc.want {
				t.Fatal(got)
			}
		})
	}
	filtered := dnsBuildPlan(c, append(healthy, dnsCandidate{IP: "103.135.251.114", Country: "HK", State: "unknown"}), []dnsRemoteRecord{hk}, nil, false)
	if filtered[0].Action != "hold" || !sameSet(filtered[0].Desired, hk.Values) {
		t.Fatal("partial set evicted a published IP without explicit safety proof", filtered)
	}
	preserved := dnsBuildPlan(c, []dnsCandidate{{IP: "103.135.251.114", Country: "HK", State: "unknown"}, {IP: "191.222.220.126", Country: "HK", State: "failed"}, {IP: "8.8.8.8", Country: "US", State: "healthy"}}, []dnsRemoteRecord{hk}, nil, false)
	if !slices.Equal(preserved[0].Desired, hk.Values) {
		t.Fatal("lost uncertain IP without a healthy replacement in its own record", preserved)
	}
	other := hk
	other.Line = "Dianxin"
	other.Name = "www.reiiv.com"
	if p := dnsBuildPlan(c, nil, []dnsRemoteRecord{other}, nil, false); len(p) != 0 {
		t.Fatal(p)
	}
	changed := hk
	changed.Values = []string{"1.1.1.1"}
	if dnsSameRemote([]dnsRemoteRecord{hk}, []dnsRemoteRecord{changed}, hk.Name, hk.Type) {
		t.Fatal("missed manual edit")
	}
	if !dnsSameRemote([]dnsRemoteRecord{hk}, []dnsRemoteRecord{hk, other}, hk.Name, hk.Type) {
		t.Fatal("unrelated change")
	}
}

func TestDNSProbeFailureEvidencePreservesRecords(t *testing.T) {
	remote := dnsRemoteRecord{ID: "hk", Name: "hk.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"103.135.251.114"}}
	for _, tc := range []struct {
		name     string
		state    string
		otherOK  bool
		preserve bool
	}{
		{"probe network outage", "failed", false, true},
		{"missing reports", "unknown", true, true},
		{"confirmed target failure", "failed", true, true},
		{"healthy target", "healthy", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := dnsCandidate{IP: remote.Values[0], Country: "HK", State: dnsCorroborateFailure(tc.state, tc.otherOK)}
			plan := dnsBuildPlan(dnsTestConfig(), []dnsCandidate{candidate}, []dnsRemoteRecord{remote}, map[string]bool{"hk.reiiv.com/A": true}, false)
			wantRecords := 1
			if tc.state == "healthy" {
				wantRecords = 2 // Hong Kong plus the new Singapore fallback.
			}
			if len(plan) != wantRecords || slices.Contains(plan[0].Desired, remote.Values[0]) != tc.preserve {
				t.Fatalf("unexpected plan: %+v", plan)
			}
		})
	}
}

type dnsFakeProvider struct {
	records   []dnsRemoteRecord
	writes    []dnsPlanRecord
	fail      bool
	onRecords func()
}

func (f *dnsFakeProvider) Zone(context.Context, string) (string, error) { return "dns-test-zone", nil }
func (f *dnsFakeProvider) Records(context.Context, string) ([]dnsRemoteRecord, error) {
	if f.onRecords != nil {
		f.onRecords()
	}
	return f.records, nil
}
func (f *dnsFakeProvider) Apply(_ context.Context, _ string, r dnsPlanRecord, _ int32) error {
	if f.fail {
		return errors.New("test cloud failure")
	}
	f.writes = append(f.writes, r)
	return nil
}

func TestDNSIntegration(t *testing.T) {
	mockDNSTiers(t, nil)
	a := paginationApp(t)
	ctx := context.Background()
	db := a.db
	protocol := "grpc"
	_, err := db.Exec(ctx, `INSERT INTO nodes(name,address,share_uri)
 VALUES('sample','sample.invalid','vless://test@sample.invalid:443?type=grpc&security=tls');
 INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
 SELECT 'grpc',ip::inet,true,39,now(),md5(share_uri),'{"status":"passed"}' FROM nodes
 CROSS JOIN unnest(ARRAY['191.222.220.126','103.135.251.114','8.8.8.8']) ip;
 INSERT INTO dns_ip_locations(ip,country,policy_version) VALUES('191.222.220.126','HK',3),('8.8.8.8','US',3) ON CONFLICT(ip) DO UPDATE SET country=excluded.country,policy_version=excluded.policy_version,checked_at=now()`)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM node_ip_pool WHERE protocol=$1", protocol)
	if _, err = db.Exec(ctx, `INSERT INTO available_ip_speed_tests(ip,duration_ms,speed_mib_s,checked_at,success)
 VALUES('191.222.220.126',1000,20,now(),true),('8.8.8.8',1000,20,now(),true)
 ON CONFLICT(ip) DO UPDATE SET success=true,speed_mib_s=20,checked_at=now()`); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM available_ip_speed_tests WHERE ip IN ('191.222.220.126','8.8.8.8')")
	defer db.Exec(ctx, "DELETE FROM dns_managed_records WHERE zone_id='dns-test-zone'")
	if _, err = db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip,country)
 VALUES('191.222.220.126','HK'),('103.135.251.114',''),('8.8.8.8','US')`); err != nil {
		t.Fatal(err)
	}
	var probe string
	err = db.QueryRow(ctx, `INSERT INTO latency_probes(name,token_hash,last_seen,heartbeat_at) VALUES($1,$2,now(),now()) RETURNING id::text`, "dns-test-"+time.Now().Format("150405.000000"), []byte(time.Now().String())).Scan(&probe)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM latency_probes WHERE id=$1", probe)
	_, err = db.Exec(ctx, `INSERT INTO latency_probe_results(probe_id,ip,success,delay_ms,checked_at)
 SELECT $1::uuid,ip::inet,ip<>'103.135.251.114',39,now()-make_interval(secs=>age)
 FROM unnest(ARRAY['191.222.220.126','103.135.251.114','8.8.8.8']) ip CROSS JOIN generate_series(1,601,20) age`, probe)
	if err != nil {
		t.Fatal(err)
	}
	execute := a.executeDNS
	seedDNSProxyHealth(t, a)
	c := dnsSingleIPTestConfig() // complete one-address replacements for the sync/queue error-path checks below
	c.Protocol = "vless/grpc"
	c.ProbeID = probe
	fake := &dnsFakeProvider{records: []dnsRemoteRecord{{ID: "hk", Name: "hk.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"191.222.220.126", "103.135.251.114"}}}}
	report := dnsReport{Mode: "preview"}
	if err = execute(ctx, c, &report, fake); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 0 || len(report.Records) != 3 || report.Records[0].Action != "update" || len(report.Records[0].Desired) != 1 {
		t.Fatal(report)
	}
	for _, ip := range report.Candidates {
		if ip.IP == "103.135.251.114" && ip.State != "unknown" {
			t.Fatal(ip)
		}
	}
	report.Mode = "sync"
	if err = execute(ctx, c, &report, fake); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 3 || !report.Records[0].Applied {
		t.Fatal(report)
	}
	if _, err = db.Exec(ctx, "UPDATE latency_probe_results SET success=false WHERE probe_id=$1", probe); err != nil {
		t.Fatal(err)
	}
	fake.writes = nil
	if err = execute(ctx, c, &report, fake); err != nil || len(fake.writes) != 0 || report.Records[0].Action != "hold" {
		t.Fatalf("missing P95 did not preserve existing DNS: %+v, %v", report, err)
	}
	if _, err = db.Exec(ctx, "UPDATE latency_probe_results SET success=true WHERE probe_id=$1 AND ip<>'103.135.251.114'", probe); err != nil {
		t.Fatal(err)
	}
	fake.fail = true
	if err = execute(ctx, c, &report, fake); err == nil || report.Records[0].Applied {
		t.Fatal("cloud error not reported", report)
	}
	_, err = db.Exec(ctx, "UPDATE latency_probes SET last_seen=now()-interval '1 hour' WHERE id=$1", probe)
	if err != nil {
		t.Fatal(err)
	}
	fake.fail = false
	fake.writes = nil
	reads := 0
	fake.onRecords = func() {
		reads++
		if reads == 2 {
			if _, err := db.Exec(ctx, "UPDATE latency_probes SET last_seen=now()-interval '1 hour' WHERE id=$1", probe); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A disconnected probe does not block publication of scanned IPs.
	if _, err = db.Exec(ctx, "UPDATE latency_probes SET last_seen=now() WHERE id=$1", probe); err != nil {
		t.Fatal(err)
	}
	if err = execute(ctx, c, &report, fake); err != nil || len(fake.writes) != 3 {
		t.Fatalf("probe disconnected during sync: %+v, %v", report, err)
	}
	fake.onRecords = nil
	fake.writes = nil
	if err = execute(ctx, c, &report, fake); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 3 || report.Records[0].Action != "update" {
		t.Fatal(report)
	}
	// Auth is covered by the protected router; exercise settings/queue SQL here.
	saved, err := a.loadDNSConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		raw, _ := json.Marshal(saved)
		db.Exec(ctx, "UPDATE dns_settings SET config=$1,requested='' WHERE id", string(raw))
	}()
	valid := dnsTestConfig()
	body, _ := json.Marshal(valid)
	saveRequest := func() *http.Request {
		r := httptest.NewRequest("PUT", "/dns", strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	w := httptest.NewRecorder()
	a.saveDNS(w, saveRequest())
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	t.Setenv("HUAWEICLOUD_SDK_AK", "test-ak")
	t.Setenv("HUAWEICLOUD_SDK_SK", "test-sk")
	req := httptest.NewRequest("POST", "/dns/preview", nil)
	req.SetPathValue("mode", "preview")
	w = httptest.NewRecorder()
	a.requestDNS(w, req)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	a.requestDNS(w, req)
	if w.Code != 409 {
		t.Fatal("duplicate queue", w.Code)
	}
	lock, err := a.dnsLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	a.saveDNS(w, saveRequest())
	dnsUnlock(lock)
	if w.Code != 409 {
		t.Fatal("running edit", w.Code)
	}
	t.Setenv("HUAWEICLOUD_SDK_AK", "")
	a.runDNSOnce(ctx)
	var running bool
	var requested, runError string
	err = db.QueryRow(ctx, "SELECT running,requested,report->>'error' FROM dns_settings WHERE id").Scan(&running, &requested, &runError)
	if err != nil || running || requested != "" || runError == "" {
		t.Fatal("worker did not persist error", running, requested, runError, err)
	}
	w = httptest.NewRecorder()
	a.getDNS(w, httptest.NewRequest("GET", "/dns", nil))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}

}
