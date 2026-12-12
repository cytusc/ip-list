package ipguard

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type dnsQueryCounter struct{ samples int }

func (counter *dnsQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "latency_probe_results") {
		counter.samples++
	}
	return ctx
}

func (*dnsQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func dnsEfficiencyApp(t *testing.T) *app {
	t.Helper()
	a := paginationApp(t)
	mockDNSTiers(t, nil)
	_, err := a.db.Exec(context.Background(), `
 INSERT INTO nodes(name,address,port,share_uri) VALUES('sample','sample.invalid',443,'vless://test@sample.invalid:443?type=grpc&security=tls');
 INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
 SELECT 'grpc',ip::inet,true,20,now(),md5('vless://test@sample.invalid:443?type=grpc&security=tls'),' {"status":"passed"}'::jsonb
 FROM unnest(ARRAY['1.1.1.1','8.8.8.8']) ip;
 INSERT INTO ip_location_overrides(ip,country) VALUES('1.1.1.1','US'),('8.8.8.8','DE');
 INSERT INTO available_ip_speed_tests(ip,duration_ms,speed_mib_s,checked_at,success)
 SELECT ip::inet,1000,20,now(),true FROM unnest(ARRAY['1.1.1.1','8.8.8.8']) ip;
 INSERT INTO latency_probes(name,token_hash) VALUES('list-latency','list-latency');
 INSERT INTO latency_probe_results(probe_id,ip,delay_ms,success,checked_at)
 SELECT id,ip::inet,20,true,now() FROM latency_probes CROSS JOIN unnest(ARRAY['1.1.1.1','8.8.8.8']) ip;
 INSERT INTO available_ip_snapshot SELECT * FROM available_ip_snapshot_source;`)
	if err != nil {
		t.Fatal(err)
	}
	seedDNSProxyHealth(t, a)
	return a
}

func seedDNSProxyHealth(t *testing.T, a *app) {
	t.Helper()
	_, err := a.db.Exec(context.Background(), `INSERT INTO node_ip_health(ip,samples_hash,status,checked_at,delay_ms)
 SELECT DISTINCT ip,(SELECT md5(string_agg(config_hash,',' ORDER BY config_hash)) FROM node_proxy_samples),'passed',now(),20
 FROM node_ip_pool ON CONFLICT(ip) DO UPDATE SET samples_hash=excluded.samples_hash,status='passed',checked_at=now(),delay_ms=20`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestDNSPoolsShareProbeReads(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `
 INSERT INTO cf_targets(name,url) VALUES('site','https://site.example/');
 INSERT INTO cf_results(target_id,ip,available,delay_ms,http_status,checked_at)
 SELECT id,'1.1.1.1',true,20,200,now() FROM cf_targets;`); err != nil {
		t.Fatal(err)
	}
	counter := &dnsQueryCounter{}
	config := a.db.Config()
	config.ConnConfig.Tracer = counter
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a = &app{db: db}
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL = true, "https://site.example/"
	c.Protocol = "vless/grpc"
	items, uncertain, err := a.dnsCandidates(ctx, c)
	if err != nil || uncertain || len(items) != 4 || counter.samples != 0 {
		t.Fatalf("items=%+v uncertain=%v reads=%d err=%v", items, uncertain, counter.samples, err)
	}
	for _, item := range items {
		if item.State != "healthy" || (item.Pool != "cf" && item.Delay != 20) {
			t.Fatalf("shared sample changed health: %+v", item)
		}
	}
	c.Protocol = "trojan/ws"
	items, _, err = a.dnsCandidates(ctx, c)
	if err != nil || len(items) != 4 {
		t.Fatalf("DNS reapplied protocol admission to list IPs: %+v err=%v", items, err)
	}
	if _, err := a.db.Exec(ctx, "UPDATE cf_results SET delay_ms=0"); err != nil {
		t.Fatal(err)
	}
	items, _, err = a.dnsCandidates(ctx, c)
	if err != nil || len(items) != 4 || items[0].State != "healthy" {
		t.Fatalf("available URL scan rejected for missing latency: %+v err=%v", items, err)
	}
}

func TestDNSHuaweiRoutesQueryUsesFreshNodeProof(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, "UPDATE node_ip_health SET checked_at=now()-interval '16 minutes' WHERE ip='8.8.8.8'"); err != nil {
		t.Fatal(err)
	}
	var queried []string
	mockDNSTiers(t, func(ips []string) []string {
		queried = slices.Clone(ips)
		return ips
	})
	old := dnsRemoteRecord{ID: "de", Name: "de.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"9.9.9.9"}}
	for _, renewed := range []bool{false, true} {
		want, action, values := []string{"1.1.1.1"}, "hold", old.Values
		if renewed {
			seedDNSProxyHealth(t, a)
			want, action, values = append(want, "8.8.8.8"), "update", []string{"8.8.8.8"}
		}
		fake := &dnsFakeProvider{records: []dnsRemoteRecord{old}}
		report := dnsReport{Mode: "sync"}
		if err := a.executeDNS(ctx, dnsSingleIPTestConfig(), &report, fake); err != nil {
			t.Fatal(err)
		}
		if !sameSet(queried, want) {
			t.Fatalf("renewed=%t route lookup got %v, want %v", renewed, queried, want)
		}
		index := slices.IndexFunc(report.Records, func(record dnsPlanRecord) bool { return record.Name == old.Name })
		if index < 0 || report.Records[index].Action != action || !sameSet(report.Records[index].Desired, values) {
			t.Fatalf("renewed=%t records=%+v", renewed, report.Records)
		}
	}
}

func TestDNSChangedRecordsShareCloudSnapshot(t *testing.T) {
	a := dnsEfficiencyApp(t)
	fake := &dnsFakeProvider{}
	reads := 0
	fake.onRecords = func() { reads++ }
	report := dnsReport{Mode: "sync"}
	if err := a.executeDNS(context.Background(), dnsTestConfig(), &report, fake); err != nil {
		t.Fatal(err)
	}
	if reads != 2 || len(fake.writes) != 2 {
		t.Fatalf("reads=%d writes=%+v", reads, fake.writes)
	}
}

func TestDNSSyncPublishedLocalT1DuringRecheck(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	const local, fallback = "8.8.8.8", "1.1.1.1"
	if _, err := a.db.Exec(ctx, `UPDATE available_ip_snapshot SET country='HK' WHERE ip='1.1.1.1'`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, status, state, want string
		speed                     float64
	}{
		{"expired proof", "passed", dnsProxyRechecking, local, 6},
		{"confirmed failure", "failed", "failed", fallback, 6},
		{"below speed threshold", "passed", "pending", fallback, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := a.db.Exec(ctx, `WITH health AS (
 UPDATE node_ip_health SET status=$1,checked_at=now()-interval '16 minutes' WHERE ip='8.8.8.8')
 UPDATE available_ip_speed_tests SET speed_mib_s=$2 WHERE ip='8.8.8.8'`, tc.status, tc.speed); err != nil {
				t.Fatal(err)
			}
			const name = "de.reiiv.com"
			fake := &dnsFakeProvider{records: []dnsRemoteRecord{
				{ID: "de", Name: name, Type: "A", Line: "default_view", TTL: 300, Status: "ACTIVE", Values: []string{local, "9.9.9.9"}},
				{ID: "de-t", Name: name, Type: "A", Line: "Dianxin", TTL: 300, Status: "ACTIVE", Values: []string{local}},
				{ID: "de-u", Name: name, Type: "A", Line: "Liantong", TTL: 300, Status: "ACTIVE", Values: []string{fallback}},
			}}
			report := dnsReport{Mode: "sync"}
			if err := a.executeDNS(ctx, dnsSingleIPTestConfig(), &report, fake); err != nil {
				t.Fatal(err)
			}
			idx := slices.IndexFunc(report.Candidates, func(c dnsCandidate) bool { return c.IP == local })
			if idx < 0 || report.Candidates[idx].State != tc.state {
				t.Fatalf("want state %s: %+v", tc.state, report.Candidates)
			}
			writes := map[string][]string{}
			for _, r := range fake.writes {
				if r.Name == name {
					writes[r.Line] = r.Desired
				}
			}
			wantDefault := []string{tc.want}
			if tc.state == dnsProxyRechecking {
				wantDefault = nil
				idx := slices.IndexFunc(report.Records, func(r dnsPlanRecord) bool { return r.Name == name && r.Line == "default_view" })
				if idx < 0 || report.Records[idx].Action != "hold" || !sameSet(report.Records[idx].Desired, []string{local, "9.9.9.9"}) {
					t.Fatalf("recheck-only set was rewritten: %+v", report.Records)
				}
			}
			if !slices.Equal(writes["default_view"], wantDefault) || writes["Liantong"] != nil {
				t.Fatalf("unexpected default or Unicom change: %v", writes)
			}
			if tc.want == local && writes["Dianxin"] != nil || tc.want == fallback && !slices.Equal(writes["Dianxin"], []string{fallback}) {
				t.Fatalf("unexpected Telecom change: %v", writes)
			}
		})
	}
}

func TestDNSSyncReplacesNonT1WithRegionalFallback(t *testing.T) {
	a := dnsEfficiencyApp(t)
	mockDNSTiers(t, func(_ []string) []string { return []string{"1.1.1.1"} })
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `UPDATE available_ip_snapshot SET country=CASE WHEN ip='1.1.1.1' THEN 'HK' ELSE 'MY' END`); err != nil {
		t.Fatal(err)
	}
	remote := dnsRemoteRecord{ID: "my", Name: "my.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"8.8.8.8"}}
	fake := &dnsFakeProvider{records: []dnsRemoteRecord{remote}}
	report := dnsReport{Mode: "sync"}
	if err := a.executeDNS(ctx, dnsSingleIPTestConfig(), &report, fake); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 3 || fake.writes[1].Name != remote.Name || fake.writes[1].Action != "update" {
		t.Fatalf("missing country replacement: %+v", fake.writes)
	}
	for _, record := range fake.writes {
		if !sameSet(record.Desired, []string{"1.1.1.1"}) {
			t.Fatalf("non-T1 proposed for publication: %+v", record)
		}
	}
	outage := &dnsFakeProvider{records: []dnsRemoteRecord{remote}}
	t.Setenv("CONTROL_INTERNAL_TOKEN", "wrong-token")
	report = dnsReport{Mode: "sync"}
	if err := a.executeDNS(ctx, dnsSingleIPTestConfig(), &report, outage); err != nil {
		t.Fatal(err)
	}
	if len(outage.writes) != 0 || len(report.Records) != 1 || report.Records[0].Action != "hold" || !sameSet(report.Records[0].Desired, remote.Values) {
		t.Fatalf("failed qualification should preserve existing DNS: %+v", report)
	}
}

func TestDNSWebsiteSyncReusesProbeHTTPS(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `
 INSERT INTO cf_targets(name,url) VALUES('site','https://status.icu.im/');
 INSERT INTO cf_results(target_id,ip,available,delay_ms,http_status,checked_at)
 SELECT id,ip::inet,true,delay,200,now() FROM cf_targets
 CROSS JOIN (VALUES('1.1.1.1',20),('8.8.8.8',25)) s(ip,delay);
 UPDATE ip_location_overrides SET country='HK';
 UPDATE available_ip_snapshot SET country='HK';
 UPDATE available_ip_speed_tests SET success=false;
 UPDATE node_ip_health SET checked_at=now()-interval '16 minutes';
 UPDATE latency_probes SET region='hangzhou',last_seen=now(),heartbeat_at=now();
 INSERT INTO latency_probes(name,token_hash,region,last_seen,heartbeat_at)
 VALUES('website-guangzhou','website-guangzhou','guangzhou',now(),now());
 INSERT INTO website_probe_results(probe_id,ip,target_url,success,delay_ms,http_status,error_kind,checked_at)
 SELECT id,ip::inet,'https://status.icu.im/',true,delay,200,'',now()-make_interval(secs=>age)
 FROM latency_probes CROSS JOIN (VALUES('1.1.1.1',20),('8.8.8.8',25)) target(ip,delay)
 CROSS JOIN generate_series(0,120,30) age;`); err != nil {
		t.Fatal(err)
	}
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL = true, "https://status.icu.im/"
	fake := &dnsFakeProvider{}
	report := dnsReport{Mode: "sync"}
	if err := a.executeDNS(ctx, c, &report, fake); err != nil {
		t.Fatal(err)
	}
	for _, record := range report.Records {
		if record.Name != "url.reiiv.com" || !sameSet(record.Desired, []string{"1.1.1.1", "8.8.8.8"}) || !record.Applied {
			t.Fatalf("URL HTTPS probe reuse changed with node speed failure: %+v", report)
		}
	}
	if len(fake.writes) != 1 {
		t.Fatalf("node IPs with failed speed tests were published: %+v", report)
	}
	if _, err := a.db.Exec(ctx, `DELETE FROM available_ip_snapshot;
 INSERT INTO cf_ip_pool(ip,available,delay_ms,http_status,checked_at)
 SELECT ip,available,delay_ms,http_status,checked_at FROM cf_results`); err != nil {
		t.Fatal(err)
	}
	fake = &dnsFakeProvider{}
	report = dnsReport{Mode: "sync"}
	if err := a.executeDNS(ctx, c, &report, fake); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 1 || len(report.Records) != 1 || report.Records[0].Name != "url.reiiv.com" || !sameSet(report.Records[0].Desired, []string{"1.1.1.1", "8.8.8.8"}) {
		t.Fatalf("website lost independent HTTPS candidates: %+v", report)
	}
}

func TestDNSWebsiteKeepsHTTPSDelay(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `
 UPDATE latency_probe_results SET delay_ms=35 WHERE ip='8.8.8.8';
 INSERT INTO latency_probe_results(probe_id,ip,delay_ms,success,checked_at)
 SELECT id,'9.9.9.9',70,true,now() FROM latency_probes;`); err != nil {
		t.Fatal(err)
	}
	items := []dnsCandidate{
		{IP: "1.1.1.1", Pool: "cf", Country: "HK", State: "healthy", Delay: 100},
		{IP: "8.8.8.8", Pool: "cf", Country: "HK", State: "healthy", Delay: 115},
		{IP: "9.9.9.9", Pool: "cf", Country: "JP", State: "healthy", Delay: 200},
		{IP: "9.9.9.10", Pool: "cf", Country: "SG", State: "unknown", Delay: 1},
	}
	if err := a.loadDNSListLatency(ctx, items); err != nil {
		t.Fatal(err)
	}
	dnsSelectLatency(items)
	if items[0].Delay != 100 || items[0].State != "healthy" ||
		items[1].Delay != 115 || items[1].State != "pending" ||
		items[2].Delay != 200 || items[2].State != "healthy" ||
		items[3].State != "unknown" {
		t.Fatalf("website HTTPS latency selection: %+v", items)
	}
}

func TestDNSCachedCountriesPreserveLocationPolicy(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `
 INSERT INTO dns_ip_locations(ip,country,policy_version,location,checked_at) VALUES
 ('1.1.1.1','JP',$1,'{"status":"confirmed"}',now()),
 ('9.9.9.9','HK',$1,'{"status":"confirmed"}',now()),
 ('9.9.9.10','HK',$1,'{"status":"conflict"}',now()),
 ('9.9.9.11','HK',$1,'{"status":"confirmed"}',now()-interval '25 hours'),
 ('9.9.9.12','HK',$1-1,'{"status":"confirmed"}',now()),
 ('9.9.9.13','',$1,'{"status":"insufficient"}',now())`, ipLocationPolicyVersion); err != nil {
		t.Fatal(err)
	}
	countries, err := a.dnsCachedCountries(ctx, []string{"1.1.1.1", "8.8.8.8", "9.9.9.9", "9.9.9.10", "9.9.9.11", "9.9.9.12", "9.9.9.13"})
	if err != nil || len(countries) != 3 || countries["1.1.1.1"] != "US" || countries["8.8.8.8"] != "DE" || countries["9.9.9.9"] != "HK" {
		t.Fatalf("countries=%v err=%v", countries, err)
	}
}

func TestDNSLocationBackfillUsesAvailableCandidates(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `
 DELETE FROM ip_location_overrides;
 UPDATE available_ip_snapshot SET country='';
 INSERT INTO cf_targets(name,url) VALUES('site','https://site.example/');
 INSERT INTO cf_results(target_id,ip,available,delay_ms,http_status,checked_at)
 SELECT id,'9.9.9.9',true,20,200,now() FROM cf_targets;`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx, `INSERT INTO dns_ip_locations(ip,country,policy_version,location,checked_at)
 VALUES('1.1.1.1','',$1,'{"status":"unavailable"}',now()-interval '6 minutes')`, ipLocationPolicyVersion); err != nil {
		t.Fatal(err)
	}
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL = true, "https://site.example/"
	ips, err := a.pendingDNSLocations(ctx, c)
	if err != nil || !slices.Equal(ips, []string{"8.8.8.8", "1.1.1.1"}) {
		t.Fatalf("ips=%v err=%v", ips, err)
	}
	a.cacheListCountry(ctx, "9.9.9.9", ipLocation{Status: "conflict"})
	a.cacheListCountry(ctx, "8.8.8.8", ipLocation{Status: "unavailable"})
	a.cacheListCountry(ctx, "1.1.1.1", ipLocation{Country: "HK", Status: "consensus"})
	ips, err = a.pendingDNSLocations(ctx, c)
	if err != nil || len(ips) != 0 {
		t.Fatalf("fresh positive/negative cache retried: ips=%v err=%v", ips, err)
	}
}

func TestDNSMissingLocationDoesNotBlockCachedReplacement(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	previousClient := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: locationRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Error("DNS sync requested an external location lookup")
		return nil, fmt.Errorf("external location lookup forbidden during sync")
	})}
	t.Cleanup(func() { http.DefaultClient = previousClient })
	if _, err := a.db.Exec(ctx, "DELETE FROM ip_location_overrides WHERE ip='8.8.8.8'; UPDATE available_ip_snapshot SET country='' WHERE ip='8.8.8.8'"); err != nil {
		t.Fatal(err)
	}
	fake := &dnsFakeProvider{records: []dnsRemoteRecord{
		{ID: "de", Name: "de.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"8.8.8.8"}},
	}}
	report := dnsReport{Mode: "sync"}
	if err := a.executeDNS(ctx, dnsTestConfig(), &report, fake); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 1 || fake.writes[0].Name != "us.reiiv.com" {
		t.Fatalf("cached replacement blocked: %+v", report)
	}
	for _, candidate := range report.Candidates {
		if candidate.IP == "8.8.8.8" && (candidate.State != "unknown" || candidate.Country != "") {
			t.Fatalf("missing location admitted: %+v", candidate)
		}
	}
	for _, record := range report.Records {
		if record.Name == "de.reiiv.com" && !slices.Equal(record.Desired, []string{"8.8.8.8"}) {
			t.Fatalf("published unknown address lost: %+v", record)
		}
	}
}

func TestDNSSkipsUnchangedRecordRechecks(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(map[bool]string{false: "update", true: "cloud conflict"}[conflict], func(t *testing.T) {
			a := dnsEfficiencyApp(t)
			fake := &dnsFakeProvider{records: []dnsRemoteRecord{
				{ID: "us", Name: "us.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"1.1.1.1"}},
				{ID: "de", Name: "de.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"9.9.9.9"}},
			}}
			reads := 0
			fake.onRecords = func() {
				reads++
				if conflict && reads == 2 {
					fake.records = append([]dnsRemoteRecord(nil), fake.records...)
					fake.records[1].Values = []string{"8.8.4.4"}
				}
			}
			report := dnsReport{Mode: "sync"}
			if err := a.executeDNS(context.Background(), dnsSingleIPTestConfig(), &report, fake); err != nil {
				t.Fatal(err)
			}
			if reads != 2 || len(report.Records) != 2 {
				t.Fatalf("reads=%d report=%+v", reads, report)
			}
			wantWrites := 1
			if conflict {
				wantWrites = 0
			}
			if len(fake.writes) != wantWrites || report.Records[1].Action != "unchanged" || !report.Records[1].Applied {
				t.Fatalf("writes=%+v records=%+v", fake.writes, report.Records)
			}
			var managed bool
			if err := a.db.QueryRow(context.Background(), `SELECT EXISTS(SELECT 1 FROM dns_managed_records WHERE name='us.reiiv.com')`).Scan(&managed); err != nil || !managed {
				t.Fatalf("unchanged record not adopted: managed=%v err=%v", managed, err)
			}
		})
	}
}

func TestDNSUsesListCountryAndRejectsFailedSpeed(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `UPDATE available_ip_speed_tests SET success=false;
 UPDATE available_ip_snapshot SET country='HK';
 UPDATE node_ip_pool SET delay_ms=2000 WHERE ip='8.8.8.8';
 INSERT INTO dns_ip_locations(ip,country,location) VALUES('1.1.1.1','','{"status":"unavailable"}');`); err != nil {
		t.Fatal(err)
	}
	fake := &dnsFakeProvider{records: []dnsRemoteRecord{
		{ID: "us", Name: "us.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"1.1.1.1"}},
	}}
	report := dnsReport{Mode: "sync"}
	if err := a.executeDNS(ctx, dnsTestConfig(), &report, fake); err != nil {
		t.Fatal(err)
	}
	for _, item := range report.Candidates {
		if item.State != "pending" || item.Country != "HK" {
			t.Fatalf("list country was not reused: %+v", item)
		}
	}
	if len(fake.writes) != 0 {
		t.Fatalf("failed speeds were admitted: %+v", report)
	}
}

func TestDNSDoesNotPublishListIPsWithoutMeasurements(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip,country)
 SELECT ('1.1.2.'||address)::inet,'HK' FROM generate_series(1,43) address`); err != nil {
		t.Fatal(err)
	}
	config := dnsTestConfig()
	config.MaxIPs = 50
	config.Protocol = "vless/grpc"
	fake := &dnsFakeProvider{}
	report := dnsReport{Mode: "sync"}
	if err := a.executeDNS(ctx, config, &report, fake); err != nil {
		t.Fatal(err)
	}
	if len(report.Candidates) != 43 {
		t.Fatalf("list candidates lost: %d", len(report.Candidates))
	}
	if len(fake.writes) != 0 {
		t.Fatalf("unmeasured IPs were published: %+v", report.Records)
	}
}

func TestDNSReusesListP95AndLatestSpeed(t *testing.T) {
	a := paginationApp(t)
	mockDNSTiers(t, nil)
	ctx := context.Background()
	_, err := a.db.Exec(ctx, `CREATE TABLE measurements(ip inet,delay float8,speed float8,success boolean);
 INSERT INTO measurements VALUES
 ('191.101.132.132',33,6.63,true),('152.175.7.15',33.21,5.52,true),
 ('152.175.9.55',35.86,0.25,true),('152.175.6.228',36.22,1.44,true),
 ('47.86.228.158',37.15,5.62,true),('47.75.104.254',38.88,6.18,true),
 ('43.161.253.137',40.17,3.23,false),('156.59.125.64',39.68,5.22,true),
 ('43.100.53.46',39.79,1.24,true),('47.86.10.14',40.55,5.53,true),
 ('47.75.104.211',40.91,5.30,false),('47.75.125.163',44.98,1.12,true),
 ('150.109.117.145',44.81,2.44,true),('1.1.1.1',44,10,true);
 INSERT INTO nodes(name,address,share_uri) VALUES('sample','sample.invalid','vless://test@sample.invalid:443?type=grpc&security=tls');
 INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
 SELECT 'grpc',ip,true,719,now(),md5('vless://test@sample.invalid:443?type=grpc&security=tls'),'{"status":"passed"}' FROM measurements;
 INSERT INTO available_ip_snapshot(ip,country,checks)
 SELECT ip,'HK','[{"delay_ms":719}]' FROM measurements;
 INSERT INTO available_ip_speed_tests(ip,duration_ms,speed_mib_s,success,last_success_at,checked_at)
 SELECT ip,1000,speed,success,now(),now() FROM measurements;
 INSERT INTO latency_probes(name,token_hash) VALUES('list','list');
 INSERT INTO latency_probe_results(probe_id,ip,delay_ms,success,checked_at)
 SELECT p.id,m.ip,CASE WHEN n=20 THEN 999 ELSE m.delay END,true,now()-n*interval '1 second'
 FROM latency_probes p CROSS JOIN measurements m CROSS JOIN generate_series(1,20) n;
 INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,delay_ms,success,checked_at)
 SELECT p.id,m.ip,'tcp',80,1,true,now() FROM latency_probes p CROSS JOIN measurements m;
 INSERT INTO latency_probe_results(probe_id,ip,delay_ms,success,checked_at)
 SELECT p.id,m.ip,1,true,now()-interval '18 minutes' FROM latency_probes p CROSS JOIN measurements m;`)
	if err != nil {
		t.Fatal(err)
	}
	fake := &dnsFakeProvider{records: []dnsRemoteRecord{
		{ID: "hk", Name: "hk.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"152.175.9.55", "47.75.125.163"}},
	}}
	c := dnsTestConfig()
	c.Provider = "cloudflare"
	c.MaxIPs = 3
	report := dnsReport{Mode: "sync"}
	if err := a.executeDNS(ctx, c, &report, fake); err != nil {
		t.Fatal(err)
	}
	want := []string{"191.101.132.132", "152.175.7.15", "47.86.228.158"}
	for _, record := range report.Records {
		if !sameSet(record.Desired, want) || !record.Applied {
			t.Fatalf("P95/speed selection mismatch: %+v", report)
		}
	}
	if len(fake.writes) != 2 {
		t.Fatalf("missing HK and SG fallback: %+v", report)
	}
	for _, item := range report.Candidates {
		if item.IP == "191.101.132.132" && (item.Delay != 33 || item.State != "healthy") {
			t.Fatalf("list P95 did not replace scan delay: %+v", item)
		}
		if item.IP == "1.1.1.1" && item.State != "pending" {
			t.Fatalf("fast download bypassed P95 threshold: %+v", item)
		}
	}
}

func TestDNSUsesAvailableListWithoutSecondHealthGate(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `UPDATE available_ip_snapshot SET country='HK';
 UPDATE node_ip_pool SET checked_at=now()-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, status, hash, age string
	}{
		{"failed after scan", "failed", "current", "1 minute"},
		{"incomplete after scan", "unknown", "current", "1 minute"},
		{"passed after scan", "passed", "current", "1 minute"},
		{"failure before scan", "failed", "current", "2 hours"},
		{"failure from old samples", "failed", "old", "1 minute"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := a.db.Exec(ctx, `INSERT INTO node_ip_health(ip,samples_hash,status,checked_at)
 SELECT '8.8.8.8',CASE WHEN $1='current' THEN md5(string_agg(config_hash,',' ORDER BY config_hash)) ELSE 'old' END,
 $2,now()-$3::interval FROM node_proxy_samples
 ON CONFLICT(ip) DO UPDATE SET samples_hash=excluded.samples_hash,status=excluded.status,checked_at=excluded.checked_at`, test.hash, test.status, test.age); err != nil {
				t.Fatal(err)
			}
			fake := &dnsFakeProvider{records: []dnsRemoteRecord{
				{ID: "hk", Name: "hk.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"8.8.8.8"}},
			}}
			report := dnsReport{Mode: "sync"}
			config := dnsTestConfig()
			config.Provider = "cloudflare"
			if err := a.executeDNS(ctx, config, &report, fake); err != nil {
				t.Fatal(err)
			}
			for _, candidate := range report.Candidates {
				if len(candidate.HealthAttempts) != 0 {
					t.Fatalf("DNS repeated node checks: %+v", candidate)
				}
			}
			want := []string{"1.1.1.1", "8.8.8.8"}
			for _, record := range report.Records {
				if !sameSet(record.Desired, want) {
					t.Fatalf("available list rejected by second health gate: %+v", report)
				}
			}
			if len(report.Records) == 0 {
				t.Fatal("missing DNS plan")
			}
		})
	}
}

func TestDNSRejectsStaleSnapshotCertificateAndPreservesEmptyGroup(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `UPDATE available_ip_snapshot SET country='HK';
 UPDATE node_ip_pool SET certificate=jsonb_build_object('status','invalid','server_name','sample.invalid','attempts',1,'sha256',repeat('a2',32),'checked_at',now()) WHERE ip='8.8.8.8'`); err != nil {
		t.Fatal(err)
	}
	for _, replacement := range []bool{true, false} {
		if !replacement {
			if _, err := a.db.Exec(ctx, `UPDATE node_ip_pool SET available=false WHERE ip='1.1.1.1'`); err != nil {
				t.Fatal(err)
			}
		}
		fake := &dnsFakeProvider{records: []dnsRemoteRecord{
			{ID: "hk", Name: "hk.reiiv.com", Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"8.8.8.8"}},
		}}
		report := dnsReport{Mode: "sync"}
		if err := a.executeDNS(ctx, dnsTestConfig(), &report, fake); err != nil {
			t.Fatal(err)
		}
		for _, record := range report.Records {
			if replacement && !sameSet(record.Desired, []string{"1.1.1.1"}) {
				t.Fatalf("stale certificate was published: %+v", report)
			}
			if !replacement && (record.Action != "hold" || !sameSet(record.Desired, []string{"8.8.8.8"})) {
				t.Fatalf("empty group lost its records: %+v", report)
			}
		}
		if len(report.Records) == 0 || (!replacement && len(fake.writes) != 0) {
			t.Fatalf("unexpected cloud writes: %+v", report)
		}
	}
}
