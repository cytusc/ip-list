package ipguard

import "testing"

func TestCloudflareRemoteRecordsCollapse(t *testing.T) {
	got := cloudflareRemoteRecords([]cloudflareDNSRecord{
		{ID: "1", Name: "hk.9929.kdns.fr", Type: "A", Content: "1.1.1.1", TTL: 300},
		{ID: "2", Name: "HK.9929.kdns.fr", Type: "A", Content: "2.2.2.2", TTL: 300},
		{ID: "3", Name: "url.9929.kdns.fr", Type: "CNAME", Content: "origin.951106.xyz", TTL: 300},
		{ID: "4", Name: "oss.9929.kdns.fr", Type: "A", Content: "3.3.3.3", TTL: 60},
	})
	if len(got) != 3 {
		t.Fatalf("got %d record sets, want 3: %#v", len(got), got)
	}
	if got[0].Name != "hk.9929.kdns.fr" || len(got[0].Values) != 2 {
		t.Fatalf("hk record not collapsed: %#v", got[0])
	}
	if got[1].Name != "oss.9929.kdns.fr" || got[1].TTL != 60 {
		t.Fatalf("unexpected oss record: %#v", got[1])
	}
	if got[2].Type != "CNAME" {
		t.Fatalf("CNAME missing: %#v", got[2])
	}
}

func TestCloudflareAdoptsCountryAndProtectsNonCountryNames(t *testing.T) {
	c := dnsSingleIPTestConfig()
	c.Domain = "9929.kdns.fr"
	c.Provider = "cloudflare"
	remote := []dnsRemoteRecord{
		{ID: "us", Name: "us.9929.kdns.fr", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"66.92.214.71"}},
		{ID: "cdn", Name: "cdn.9929.kdns.fr", Type: "A", Line: "default_view", Status: "ACTIVE", TTL: 300, Values: []string{"152.175.4.19"}},
	}
	plan := dnsBuildPlan(c, []dnsCandidate{
		{IP: "1.1.1.1", Country: "US", State: "healthy"},
		{IP: "2.2.2.2", Country: "HK", State: "healthy"},
	}, remote, nil, false)
	sawUS := false
	sawHK := false
	for _, record := range plan {
		switch record.Name {
		case "us.9929.kdns.fr":
			sawUS = true
			if record.Action != "update" || len(record.Desired) != 1 || record.Desired[0] != "1.1.1.1" {
				t.Fatalf("existing country record was not adopted: %#v", record)
			}
		case "cdn.9929.kdns.fr":
			t.Fatalf("non-country cdn record must not enter the plan: %#v", record)
		case "hk.9929.kdns.fr":
			sawHK = true
			if record.Action != "create" {
				t.Fatalf("new hk record should be created: %#v", record)
			}
		}
	}
	if !sawUS || !sawHK {
		t.Fatalf("missing expected plan entries: %#v", plan)
	}
}

func TestCloudflareAggregatedRecordDoesNotLookWeighted(t *testing.T) {
	c := dnsSingleIPTestConfig()
	c.Domain = "9929.kdns.fr"
	remote := cloudflareRemoteRecords([]cloudflareDNSRecord{
		{ID: "1", Name: "hk.9929.kdns.fr", Type: "A", Content: "9.9.9.9", TTL: 300},
		{ID: "2", Name: "hk.9929.kdns.fr", Type: "A", Content: "8.8.8.8", TTL: 300},
	})
	plan := dnsBuildPlan(c, []dnsCandidate{{
		IP: "1.1.1.1", Country: "hk", State: "healthy", Delay: 20,
	}}, remote, nil, false)
	for _, record := range plan {
		if record.Name == "hk.9929.kdns.fr" && record.Type == "A" {
			if record.Action == "hold" {
				t.Fatalf("aggregated CF records incorrectly held: %#v", record)
			}
			if record.Action != "update" {
				t.Fatalf("want update, got %#v", record)
			}
			return
		}
	}
	t.Fatalf("hk record not planned: %#v", plan)
}
