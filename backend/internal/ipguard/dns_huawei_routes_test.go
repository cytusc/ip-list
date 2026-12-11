package ipguard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huaweicloud/huaweicloud-sdk-go-v3/core/auth/basic"
	dns "github.com/huaweicloud/huaweicloud-sdk-go-v3/services/dns/v2"
)

func TestDNSHuaweiApplyUsesPlannedLine(t *testing.T) {
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.Method == http.MethodPut && !strings.HasSuffix(r.URL.Path, "/telecom-id") {
			t.Errorf("updated wrong record: %s", r.URL.Path)
		}
		requests = append(requests, body)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = w.Write([]byte(`{"id":"telecom-id","status":"ACTIVE"}`))
	}))
	defer server.Close()
	auth, err := basic.NewCredentialsBuilder().WithAk("test-ak").WithSk("test-sk").WithProjectId("test-project").SafeBuild()
	if err != nil {
		t.Fatal(err)
	}
	client, err := dns.DnsClientBuilder().WithEndpoint(server.URL).WithCredential(auth).SafeBuild()
	if err != nil {
		t.Fatal(err)
	}
	provider := &huaweiDNS{client: dns.NewDnsClient(client)}
	for _, line := range []string{"default_view", "Dianxin", "Liantong"} {
		record := dnsPlanRecord{Name: "hk.cdn.951106.xyz", Type: "A", Line: line, Desired: []string{"1.1.1.1"}, Action: "create"}
		if err := provider.Apply(context.Background(), "test-zone", record, 300); err != nil {
			t.Fatal(err)
		}
		if requests[len(requests)-1]["line"] != line {
			t.Fatalf("wrong create line: %+v", requests)
		}
	}
	if err := provider.Apply(context.Background(), "test-zone", dnsPlanRecord{ID: "telecom-id", Name: "hk.cdn.951106.xyz", Type: "A", Line: "Dianxin", Desired: []string{"9.9.9.9"}, Action: "update"}, 300); err != nil {
		t.Fatal(err)
	}
}

func TestDNSHuaweiRoutesAdmissionAndPlan(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/dns-routes" || r.Header.Get("X-Internal-Auth") != "routes-test" {
			http.Error(w, "unexpected request", http.StatusUnauthorized)
			return
		}
		routes := map[string]map[string]string{}
		for _, ip := range []string{"1.1.1.1", "1.0.0.1", "8.8.8.8", "8.8.4.4"} {
			routes[ip] = map[string]string{"tier": "t1", "line": "default_view"}
		}
		routes["9.9.9.9"] = map[string]string{"tier": "t2", "line": "Dianxin"}
		routes["208.67.222.222"] = map[string]string{"tier": "t2", "line": "Liantong"}
		routes["208.67.220.220"] = map[string]string{"tier": "unknown", "line": "Dianxin"}
		_ = json.NewEncoder(w).Encode(routes)
	}))
	defer server.Close()
	t.Setenv("CONTROL_ADDR", strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("CONTROL_INTERNAL_TOKEN", "routes-test")
	c := dnsTestConfig()
	c.Domain, c.WebsiteEnabled, c.WebsiteURL, c.MaxIPs = "cdn.951106.xyz", true, "https://status.icu.im/", 1
	items := []dnsCandidate{}
	for index, ip := range []string{"1.1.1.1", "1.0.0.1", "8.8.8.8", "8.8.4.4", "9.9.9.9", "208.67.222.222", "208.67.220.220"} {
		items = append(items, dnsCandidate{IP: ip, Country: "HK", State: "healthy", Delay: float64(20 + index)})
		items = append(items, dnsCandidate{IP: ip, Country: "HK", State: "healthy", Pool: "cf", Delay: float64(20 + index), HTTPSState: "healthy", HTTPSURL: c.WebsiteURL})
	}
	items = append(items, dnsCandidate{IP: "9.9.9.9", Country: "HK", State: "failed", Pool: "cf", HTTPSState: "failed", HTTPSURL: c.WebsiteURL})
	if err := dnsAdmitHuaweiRoutes(context.Background(), items); err != nil {
		t.Fatal(err)
	}
	dnsSelectLatency(items)
	plan := dnsBuildHuaweiPlan(c, items, nil, false)
	counts := map[string]int{}
	for _, record := range plan {
		counts[record.Line]++
		if record.Action != "create" {
			t.Fatalf("unexpected action: %+v", record)
		}
		switch record.Line {
		case "default_view":
			if !sameSet(record.Desired, []string{"1.1.1.1"}) {
				t.Fatalf("default did not respect the configured one-address limit: %+v", record)
			}
		case "Dianxin":
			if !sameSet(record.Desired, []string{"9.9.9.9"}) || strings.HasPrefix(record.Name, "sg.") {
				t.Fatalf("unexpected telecom route: %+v", record)
			}
		case "Liantong":
			if !sameSet(record.Desired, []string{"208.67.222.222"}) || strings.HasPrefix(record.Name, "sg.") {
				t.Fatalf("unexpected unicom route: %+v", record)
			}
		default:
			t.Fatalf("unexpected route: %+v", record)
		}
	}
	if counts["default_view"] != 3 || counts["Dianxin"] != 2 || counts["Liantong"] != 2 {
		t.Fatalf("missing country/URL records: %+v", plan)
	}
	t.Setenv("CONTROL_INTERNAL_TOKEN", "wrong")
	if err := dnsAdmitHuaweiRoutes(context.Background(), items); err == nil {
		t.Fatal("expected control query failure")
	}
	remote := []dnsRemoteRecord{}
	for _, record := range plan {
		remote = append(remote, dnsRemoteRecord{ID: record.Name + record.Line, Name: record.Name, Type: record.Type, Line: record.Line, Status: "ACTIVE", Values: record.Desired})
	}
	for _, record := range dnsBuildHuaweiPlan(c, items, remote, false) {
		if record.Action != "hold" || !sameSet(record.Current, record.Desired) {
			t.Fatalf("probe outage lost existing route: %+v", record)
		}
	}
}

func TestDNSHuaweiLineIsolation(t *testing.T) {
	c := dnsSingleIPTestConfig()
	items := []dnsCandidate{{IP: "1.1.1.1", Country: "HK", State: "healthy", Line: "Dianxin"}}
	remote := []dnsRemoteRecord{
		{ID: "default", Name: "hk." + c.Domain, Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"8.8.8.8"}},
		{ID: "telecom", Name: "hk." + c.Domain, Type: "A", Line: "Dianxin", Status: "ACTIVE", Values: []string{"9.9.9.9"}},
		{ID: "mobile", Name: "hk." + c.Domain, Type: "A", Line: "Yidong", Status: "ACTIVE", Values: []string{"8.8.4.4"}},
	}
	plan := dnsBuildHuaweiPlan(c, items, remote, false)
	if len(plan) != 2 || plan[0].ID != "default" || plan[0].Action != "hold" || plan[1].ID != "telecom" || plan[1].Action != "update" {
		t.Fatalf("lines mixed: %+v", plan)
	}
	changed := append([]dnsRemoteRecord(nil), remote...)
	changed[1].Values = []string{"1.0.0.1"}
	if dnsSameRemote(remote, changed, "hk."+c.Domain, "A", "Dianxin") || !dnsSameRemote(remote, changed, "hk."+c.Domain, "A", "default_view") {
		t.Fatal("concurrent change comparison mixed lines")
	}
	conflict := append(remote, dnsRemoteRecord{Name: "hk." + c.Domain, Type: "CNAME", Line: "Yidong"})
	for _, record := range dnsBuildHuaweiPlan(c, items, conflict, false) {
		if record.Action != "hold" {
			t.Fatalf("CNAME conflict was not blocked: %+v", record)
		}
	}
	for _, record := range dnsBuildHuaweiPlan(c, items, remote, true) {
		if record.Action != "hold" || !sameSet(record.Current, record.Desired) {
			t.Fatalf("uncertain evidence changed DNS: %+v", record)
		}
	}
}

func TestDNSHuaweiUsesFreshProxyHealthWithoutReplacingProbeLatency(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	for _, test := range []struct {
		status, age, hash string
		delay             any
		want              string
	}{
		{"passed", "1 minute", "", 450.0, "healthy"},
		{"failed", "1 minute", "", 20.0, "failed"},
		{"failed", "16 minutes", "", nil, "failed"},
		{"failed", "1 minute", "old", 20.0, "pending"},
		{"unknown", "1 minute", "", 20.0, "pending"},
		{"passed", "16 minutes", "", 20.0, "pending"},
		{"passed", "1 minute", "old", 20.0, "pending"},
		{"passed", "1 minute", "", nil, "pending"},
	} {
		_, err := a.db.Exec(ctx, `INSERT INTO node_ip_health(ip,samples_hash,status,checked_at,delay_ms)
 VALUES('1.1.1.1',COALESCE(NULLIF($1::text,''),(SELECT md5(string_agg(config_hash,',' ORDER BY config_hash)) FROM node_proxy_samples)),$2,now()-$3::interval,$4)
 ON CONFLICT(ip) DO UPDATE SET samples_hash=excluded.samples_hash,status=excluded.status,checked_at=excluded.checked_at,delay_ms=excluded.delay_ms`, test.hash, test.status, test.age, test.delay)
		if err != nil {
			t.Fatal(err)
		}
		items := []dnsCandidate{{IP: "1.1.1.1", State: "healthy", Delay: 1}, {IP: "8.8.8.8", State: "healthy", Pool: "cf", Delay: 12}}
		if err := a.loadDNSHuaweiNodeHealth(ctx, items, nil); err != nil {
			t.Fatal(err)
		}
		if items[0].State != test.want || items[0].Delay != 1 || items[1].State != "healthy" || items[1].Delay != 12 {
			t.Fatalf("case=%+v candidates=%+v", test, items)
		}
	}
}

func TestDNSHuaweiUnavailableCarrierUsesHealthyT1(t *testing.T) {
	c := dnsSingleIPTestConfig()
	items := []dnsCandidate{{IP: "1.1.1.1", Country: "HK", State: "healthy", Line: "default_view", Delay: 300}}
	remote := []dnsRemoteRecord{
		{ID: "telecom", Name: "hk." + c.Domain, Type: "A", Line: "Dianxin", Status: "ACTIVE", Values: []string{"8.8.8.8"}},
		{ID: "unicom", Name: "hk." + c.Domain, Type: "A", Line: "Liantong", Status: "ACTIVE", Values: []string{"9.9.9.9"}},
	}
	for _, record := range dnsBuildHuaweiPlan(c, items, remote, false) {
		if record.Line != "default_view" && (record.Action != "update" || !sameSet(record.Desired, []string{"1.1.1.1"})) {
			t.Fatalf("failed carrier kept unusable IP despite healthy T1: %+v", record)
		}
	}
	for _, record := range dnsBuildHuaweiPlan(c, nil, remote, false) {
		if record.Action != "hold" || !sameSet(record.Desired, record.Current) {
			t.Fatalf("missing all replacements cleared records: %+v", record)
		}
	}
}

func TestDNSHuaweiCountryFallbackOrderAndIsolation(t *testing.T) {
	c := dnsSingleIPTestConfig()
	remote := []dnsRemoteRecord{}
	for _, line := range []string{"default_view", "Dianxin", "Liantong"} {
		remote = append(remote, dnsRemoteRecord{ID: line, Name: "us." + c.Domain, Type: "A", Line: line, Status: "ACTIVE", Values: []string{"8.8.8.8"}})
	}
	items := []dnsCandidate{
		{IP: "1.1.1.1", Country: "HK", State: "healthy", Line: "default_view"},
		{IP: "9.9.9.9", Country: "JP", State: "healthy", Line: "default_view"},
		{IP: "1.0.0.1", Country: "HK", State: "healthy", Line: "Dianxin"},
		{IP: "208.67.222.222", Country: "HK", State: "unknown", Line: "Liantong"},
	}
	check := func(candidates []dnsCandidate, expected map[string]string) {
		t.Helper()
		for _, record := range dnsBuildHuaweiPlan(c, candidates, remote, false) {
			if record.Name != "us."+c.Domain {
				continue
			}
			if want := expected[record.Line]; want == "" {
				if record.Action != "hold" || !sameSet(record.Desired, record.Current) {
					t.Fatalf("missing fallback must hold: %+v", record)
				}
			} else if record.Action != "update" || !sameSet(record.Desired, []string{want}) {
				t.Fatalf("wrong fallback: %+v", record)
			}
		}
	}
	check(items, map[string]string{"default_view": "1.1.1.1", "Dianxin": "1.0.0.1", "Liantong": "1.1.1.1"})
	check(items[1:2], map[string]string{"default_view": "9.9.9.9", "Dianxin": "9.9.9.9", "Liantong": "9.9.9.9"})
	check(nil, nil)
}

func TestDNSHuaweiCarrierPrefersLocalT1BeforeRegionalFallback(t *testing.T) {
	c := dnsSingleIPTestConfig()
	name := "nl." + c.Domain
	items := []dnsCandidate{
		{IP: "1.1.1.1", Country: "NL", State: "healthy", Line: "default_view"},
		{IP: "1.0.0.1", Country: "NL", State: "healthy", Line: "Dianxin"},
		{IP: "8.8.8.8", Country: "JP", State: "healthy", Line: "default_view"},
		{IP: "9.9.9.9", Country: "HK", State: "healthy", Line: "Liantong"},
	}
	remote := []dnsRemoteRecord{
		{ID: "nl-u", Name: name, Type: "A", Line: "Liantong", Status: "ACTIVE", Values: []string{"8.8.8.8"}},
		{ID: "nl-t", Name: name, Type: "A", Line: "Dianxin", Status: "ACTIVE", Values: []string{"8.8.8.8"}},
	}
	want := map[string]string{"default_view": "1.1.1.1", "Dianxin": "1.0.0.1", "Liantong": "1.1.1.1"}
	for _, record := range dnsBuildHuaweiPlan(c, items, remote, false) {
		if record.Name == name {
			if !sameSet(record.Desired, []string{want[record.Line]}) {
				t.Errorf("%s chose %v, want %s", record.Line, record.Desired, want[record.Line])
			}
			delete(want, record.Line)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing local routes: %v", want)
	}
}

func TestDNSHuaweiPublishedLocalT1DuringRecheck(t *testing.T) {
	c := dnsSingleIPTestConfig()
	const current, local, fallback = "82.139.215.161", "1.1.1.1", "8.211.133.100"
	for _, country := range []string{"DE", "SG"} {
		name := strings.ToLower(country) + "." + c.Domain
		for _, tc := range []struct {
			status, published, replacement, want string
		}{
			{"rechecking", current, "", current},
			{"failed", current, "", fallback},
			{"rechecking", current, local, local},
			{"rechecking", fallback, "", fallback},
		} {
			items := []dnsCandidate{
				{IP: current, Country: country, State: tc.status, Line: "default_view"},
				{IP: fallback, Country: "HK", State: "healthy", Line: "default_view"},
			}
			if tc.replacement != "" {
				items = append(items, dnsCandidate{IP: tc.replacement, Country: country, State: "healthy", Line: "default_view"})
			}
			var remote []dnsRemoteRecord
			for _, line := range []string{"default_view", "Dianxin", "Liantong"} {
				remote = append(remote, dnsRemoteRecord{ID: line, Name: name, Type: "A", Line: line, TTL: c.TTL, Status: "ACTIVE", Values: []string{tc.published}})
			}
			seen := 0
			for _, r := range dnsBuildHuaweiPlan(c, items, remote, false) {
				if r.Name == name {
					seen++
					if !sameSet(r.Desired, []string{tc.want}) || (tc.want == tc.published && r.Action == "update") {
						t.Errorf("%s %+v: %s got %v (%s), want %s", country, tc, r.Line, r.Desired, r.Action, tc.want)
					}
				}
			}
			if seen != 3 {
				t.Fatalf("%s missing managed lines: got %d", country, seen)
			}
		}
	}
}

func TestDNSHuaweiKeepsThreeDefaultsAndAdmittedCarrierRoutes(t *testing.T) {
	items := []dnsCandidate{
		{IP: "1.1.1.1", Country: "HK", State: "healthy", Line: "default_view", Delay: 300},
		{IP: "1.0.0.1", Country: "HK", State: "healthy", Line: "default_view", Delay: 350},
		{IP: "8.8.8.8", Country: "HK", State: "healthy", Line: "default_view", Delay: 400},
		{IP: "9.9.9.9", Country: "HK", State: "healthy", Line: "Dianxin", Delay: 2000},
		{IP: "8.8.4.4", Country: "HK", State: "healthy", Line: "Liantong", Delay: 320},
	}
	dnsSelectHuaweiLatency(items)
	if items[3].State != "healthy" || items[4].State != "healthy" {
		t.Fatalf("admitted carrier rejected using another carrier's latency: %+v", items)
	}
	for _, record := range dnsBuildHuaweiPlan(dnsTestConfig(), items, nil, false) {
		if record.Line == "default_view" && len(record.Desired) != 3 {
			t.Fatalf("proxy latency discarded fallback diversity: %+v", record)
		}
	}
}
