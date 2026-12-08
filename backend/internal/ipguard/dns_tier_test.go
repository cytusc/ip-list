package ipguard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mockDNSTiers(t *testing.T, selectT1 func([]string) []string, fallback ...map[string]dnsURLLatency) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("X-Internal-Auth") != "test-token" {
			http.Error(w, "unexpected request", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/internal/dns-url-latency" {
			if len(fallback) == 0 {
				t.Error("unexpected fallback query")
				http.Error(w, "unexpected fallback", http.StatusInternalServerError)
				return
			}
			if fallback[0] == nil {
				http.Error(w, "probe query unavailable", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(fallback[0])
			return
		}
		if r.URL.Path != "/internal/dns-t1" && r.URL.Path != "/internal/dns-routes" {
			http.NotFound(w, r)
			return
		}
		var ips []string
		if err := json.NewDecoder(r.Body).Decode(&ips); err != nil {
			http.Error(w, "invalid payload", http.StatusBadRequest)
			return
		}
		if selectT1 != nil {
			ips = selectT1(ips)
		}
		if r.URL.Path == "/internal/dns-routes" {
			routes := map[string]map[string]string{}
			for _, ip := range ips {
				routes[ip] = map[string]string{"tier": "t1", "line": "default_view"}
			}
			_ = json.NewEncoder(w).Encode(routes)
			return
		}
		_ = json.NewEncoder(w).Encode(ips)
	}))
	t.Cleanup(server.Close)
	t.Setenv("CONTROL_ADDR", strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("CONTROL_INTERNAL_TOKEN", "test-token")
}

func TestDNSWebsiteFallsBackToTelecomThenUnicom(t *testing.T) {
	fast, slow := 20.0, 80.0
	tests := []struct {
		name     string
		t1       []string
		delays   map[string]dnsURLLatency
		want     []string
		wantHold bool
	}{
		{"T1 preferred over faster telecom", []string{"9.9.9.9"}, nil, []string{"9.9.9.9"}, false},
		{"telecom preferred over faster unicom", nil, map[string]dnsURLLatency{
			"1.1.1.1": {Telecom: &slow, Unicom: &fast}, "9.9.9.9": {Unicom: &fast},
		}, []string{"1.1.1.1"}, false},
		{"telecom sorted by its own latency", nil, map[string]dnsURLLatency{
			"1.1.1.1": {Telecom: &slow, Unicom: &fast}, "9.9.9.9": {Telecom: &fast, Unicom: &slow},
		}, []string{"9.9.9.9"}, false},
		{"unicom when no telecom evidence", nil, map[string]dnsURLLatency{
			"1.1.1.1": {Unicom: &slow}, "9.9.9.9": {Unicom: &fast},
		}, []string{"9.9.9.9"}, false},
		{"missing results preserve DNS", nil, map[string]dnsURLLatency{}, nil, true},
		{"failed fallback query preserves DNS", nil, nil, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var fallback []map[string]dnsURLLatency
			if tc.delays != nil || tc.name == "failed fallback query preserves DNS" {
				fallback = append(fallback, tc.delays)
			}
			mockDNSTiers(t, func([]string) []string { return tc.t1 }, fallback...)
			items := []dnsCandidate{
				{IP: "1.1.1.1", Country: "HK", State: "healthy", Pool: "cf", HTTPSState: "healthy", HTTPSURL: "https://status.icu.im/", Delay: 1},
				{IP: "9.9.9.9", Country: "HK", State: "healthy", Pool: "cf", HTTPSState: "healthy", HTTPSURL: "https://status.icu.im/", Delay: 90},
				{IP: "8.8.8.8", Country: "HK", State: "healthy", Delay: 1},
			}
			err := dnsAdmitT1(context.Background(), items)
			if tc.name == "failed fallback query preserves DNS" {
				if err == nil {
					t.Fatal("expected fallback query failure")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if items[2].State != "pending" {
				t.Fatal("country DNS admitted a non-T1 fallback")
			}
			dnsSelectLatency(items)
			c := dnsTestConfig()
			c.WebsiteEnabled, c.WebsiteURL, c.MaxIPs = true, "https://status.icu.im/", 1
			remote := []dnsRemoteRecord{{ID: "url4", Name: "url." + c.Domain, Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"8.8.4.4"}}}
			plan := dnsBuildPlan(c, items, remote, nil, false)
			if len(plan) != 1 {
				t.Fatalf("unexpected plan: %+v", plan)
			}
			if tc.wantHold {
				if plan[0].Action != "hold" || !sameSet(plan[0].Desired, remote[0].Values) {
					t.Fatalf("existing records lost: %+v", plan)
				}
			} else if !sameSet(plan[0].Desired, tc.want) {
				t.Fatalf("unexpected fallback: %+v", plan)
			}
		})
	}
}

func TestDNSWebsiteFallbackRequiresHTTPS(t *testing.T) {
	fast := 10.0
	for _, state := range []string{"unknown", "failed"} {
		t.Run(state, func(t *testing.T) {
			mockDNSTiers(t, func([]string) []string { return nil }, map[string]dnsURLLatency{"1.1.1.1": {Telecom: &fast}})
			items := []dnsCandidate{{IP: "1.1.1.1", Country: "HK", State: "healthy", Pool: "cf", HTTPSState: state, HTTPSURL: "https://status.icu.im/"}}
			if err := dnsAdmitT1(context.Background(), items); err != nil {
				t.Fatal(err)
			}
			if items[0].State != "pending" {
				t.Fatalf("HTTPS %s admitted: %+v", state, items)
			}
		})
	}
}

func TestDNSAdmitsOnlyT1IncludingWebsite(t *testing.T) {
	mockDNSTiers(t, func(ips []string) []string {
		if !sameSet(ips, []string{"1.1.1.1", "8.8.8.8", "9.9.9.9", "1.0.0.1", "8.8.4.4"}) {
			t.Errorf("T1 query omitted candidates: %v", ips)
		}
		return []string{"1.1.1.1", "9.9.9.9", "8.8.4.4"}
	})
	items := []dnsCandidate{
		{IP: "1.1.1.1", Country: "HK", State: "healthy", Delay: 30},
		{IP: "8.8.8.8", Country: "HK", State: "healthy", Delay: 1},
		{IP: "9.9.9.9", Country: "HK", State: "healthy", Pool: "cf", HTTPSState: "healthy", HTTPSURL: "https://status.icu.im/"},
		{IP: "1.0.0.1", Country: "HK", State: "healthy", Pool: "cf", HTTPSState: "healthy", HTTPSURL: "https://status.icu.im/"},
		{IP: "8.8.4.4", Country: "HK", State: "healthy", Pool: "cf", HTTPSState: "unknown", HTTPSURL: "https://status.icu.im/"},
	}
	if err := dnsAdmitT1(context.Background(), items); err != nil {
		t.Fatal(err)
	}
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL = true, "https://status.icu.im/"
	plan := dnsDesired(c, items)
	if !sameSet(plan["hk."+c.Domain+"/A"].Desired, []string{"1.1.1.1"}) || !sameSet(plan["url."+c.Domain+"/A"].Desired, []string{"9.9.9.9"}) {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if items[3].State != "pending" {
		t.Fatalf("non-T1 website candidate admitted: %+v", items[3])
	}
	t.Setenv("CONTROL_INTERNAL_TOKEN", "wrong-token")
	if err := dnsAdmitT1(context.Background(), items); err == nil || items[0].State != "pending" || items[2].State != "pending" {
		t.Fatalf("T1 outage did not fail closed for all DNS: %+v, %v", items, err)
	}
	if plan := dnsDesired(c, items); len(plan) != 0 {
		t.Fatalf("T1 outage still proposed DNS records: %+v", plan)
	}
	remote := []dnsRemoteRecord{{ID: "url4", Name: "url." + c.Domain, Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"9.9.9.9"}}}
	planAfterOutage := dnsBuildPlan(c, items, remote, nil, false)
	if len(planAfterOutage) != 1 || planAfterOutage[0].Action != "hold" || !sameSet(planAfterOutage[0].Desired, remote[0].Values) {
		t.Fatalf("T1 outage did not preserve existing URL records: %+v", planAfterOutage)
	}
}
