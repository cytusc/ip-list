package ipguard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const overrideProbe = "796faa7f-038e-4e99-92dd-3773209e7584"

func TestWebsiteExplicitProbeRequiresFreshEvidence(t *testing.T) {
	now := time.Now().UTC()
	var passed []websiteSample
	for offset := 120; offset >= 0; offset -= 30 {
		passed = append(passed, websiteSample{dnsSample: dnsSample{At: now.Add(-time.Duration(offset) * time.Second), Success: true, Delay: 20}})
	}
	probe := websiteProbe{Region: "guangzhou", Online: true, Samples: passed}
	if verdict, _ := dnsWebsiteProbeVerdictForRegions([]websiteProbe{probe}, now, dnsTestConfig(), 1); verdict.state() != "healthy" {
		t.Fatal("explicit healthy probe rejected")
	}
	if verdict, _ := dnsWebsiteProbeVerdict([]websiteProbe{probe}, now, dnsTestConfig()); verdict.state() != "unknown" {
		t.Fatal("default two-region rule changed")
	}
	for _, tc := range []struct {
		name  string
		probe websiteProbe
	}{
		{"offline", websiteProbe{Region: "guangzhou", Samples: passed}},
		{"missing", websiteProbe{Region: "guangzhou", Online: true}},
		{"stale", websiteProbe{Region: "guangzhou", Online: true, Samples: passed[:1]}},
		{"no region", websiteProbe{Online: true, Samples: passed}},
		{"latest failure", websiteProbe{Region: "guangzhou", Online: true, Samples: append(append([]websiteSample{}, passed...), websiteSample{dnsSample: dnsSample{At: now}, ErrorKind: "http"})}},
		{"certificate", websiteProbe{Region: "guangzhou", Online: true, Samples: []websiteSample{{dnsSample: dnsSample{At: now}, ErrorKind: "certificate"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if verdict, _ := dnsWebsiteProbeVerdictForRegions([]websiteProbe{tc.probe}, now, dnsTestConfig(), 1); verdict.state() == "healthy" {
				t.Fatal("missing or negative evidence admitted")
			}
		})
	}
}

func overrideCandidate(ip string) dnsCandidate {
	return dnsCandidate{websiteProbeID: overrideProbe, IP: ip, Country: "HK", Pool: "cf", State: "healthy", HTTPSState: "healthy", HTTPSURL: "https://status.icu.im/", Delay: 20}
}

func TestWebsiteExplicitProbeIsIndependentOfNodeRoutes(t *testing.T) {
	for _, routeFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(routeFailure), func(t *testing.T) {
			t.Setenv("DNS_WEBSITE_PROBE_ID", overrideProbe)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var ips []string
				if err := json.NewDecoder(r.Body).Decode(&ips); err != nil {
					t.Error(err)
				}
				if len(ips) != 1 || ips[0] != "9.9.9.9" {
					t.Errorf("website leaked into node qualification query: %v", ips)
				}
				if routeFailure {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				if r.URL.Path == "/internal/dns-t1" {
					fmt.Fprint(w, "[]")
				} else {
					fmt.Fprint(w, "{}")
				}
			}))
			defer server.Close()
			t.Setenv("CONTROL_ADDR", strings.TrimPrefix(server.URL, "http://"))
			for _, admit := range []func(context.Context, []dnsCandidate) error{dnsAdmitHuaweiRoutes, dnsAdmitT1} {
				items := []dnsCandidate{overrideCandidate("1.1.1.1"), {IP: "9.9.9.9", Country: "HK", State: "healthy"}}
				err := admit(context.Background(), items)
				if (err != nil) != routeFailure || items[0].State != "healthy" || items[1].State != "pending" {
					t.Fatalf("website/node isolation failed: items=%+v err=%v", items, err)
				}
			}
		})
	}
	t.Setenv("DNS_WEBSITE_PROBE_ID", overrideProbe)
	t.Setenv("CONTROL_ADDR", "invalid-address")
	items := []dnsCandidate{overrideCandidate("1.1.1.1")}
	if err := dnsAdmitHuaweiRoutes(context.Background(), items); err != nil || items[0].Line != "default_view" {
		t.Fatalf("website-only run unnecessarily depended on control: %v %+v", err, items)
	}
	candidate := overrideCandidate("1.1.1.1")
	candidate.websiteProbeID = ""
	if dnsIndependentWebsiteCandidate(candidate) {
		t.Fatal("environment alone bypassed HTTPS provenance")
	}
	candidate.websiteProbeID = "other-probe"
	if dnsIndependentWebsiteCandidate(candidate) {
		t.Fatal("different probe bypassed selection")
	}
	candidate = overrideCandidate("1.1.1.1")
	candidate.Pool = "grpc"
	if dnsIndependentWebsiteCandidate(candidate) {
		t.Fatal("node admitted as independent website")
	}
	t.Setenv("DNS_WEBSITE_PROBE_ID", "")
	if dnsIndependentWebsiteCandidate(overrideCandidate("1.1.1.1")) {
		t.Fatal("override active without explicit configuration")
	}
}

func TestWebsiteExplicitProbeRestoresExistingHuaweiLines(t *testing.T) {
	t.Setenv("DNS_WEBSITE_PROBE_ID", overrideProbe)
	t.Setenv("CONTROL_ADDR", "invalid-address")
	c := dnsTestConfig()
	c.WebsiteEnabled = true
	c.WebsiteURL = "https://status.icu.im/"
	c.MaxIPs = 5
	var items []dnsCandidate
	for index := 1; index <= 5; index++ {
		items = append(items, overrideCandidate(fmt.Sprintf("1.1.1.%d", index)))
	}
	if err := dnsAdmitHuaweiRoutes(context.Background(), items); err != nil {
		t.Fatal(err)
	}
	var remote []dnsRemoteRecord
	for _, line := range []string{"default_view", "Dianxin", "Liantong"} {
		remote = append(remote, dnsRemoteRecord{ID: line, Name: "url." + c.Domain, Type: "A", Line: line, Status: "ACTIVE", TTL: c.TTL, Values: []string{"8.8.4.1", "8.8.4.2", "8.8.4.3", "8.8.4.4", "8.8.4.5"}})
	}
	plan := dnsBuildHuaweiPlan(c, items, remote, false)
	updated := 0
	for _, record := range plan {
		if record.Name == "url."+c.Domain {
			updated++
			if record.Action != "update" || len(record.Desired) != 5 {
				t.Fatalf("line did not restore: %+v", record)
			}
		}
	}
	if updated != 3 {
		t.Fatalf("got %d website line plans, want 3", updated)
	}
	plan = dnsBuildHuaweiPlan(c, items[:1], remote, false)
	for _, record := range plan {
		if record.Name == "url."+c.Domain && record.Action != "hold" {
			t.Fatalf("partial evidence changed old-address protection: %+v", record)
		}
	}
}
