package ipguard

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestDNSRangeIsPerManagedLine(t *testing.T) {
	const old, next = "9.9.9.9", "8.8.8.8"
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL = true, "https://site.example/"
	for _, line := range []string{"default_view", "Dianxin", "Liantong"} {
		for _, website := range []bool{false, true} {
			name, pool := "jp."+c.Domain, ""
			if website {
				name, pool = "url."+c.Domain, "cf"
			}
			for n := 0; n <= 6; n++ {
				var items []dnsCandidate
				for i := 0; i < n; i++ {
					ip := fmt.Sprintf("8.8.8.%d", 8+i)
					x := dnsCandidate{IP: ip, Country: "JP", Line: line, Pool: pool, State: "healthy", HTTPSURL: c.WebsiteURL, HTTPSState: "healthy"}
					items = append(items, x, x)
				}
				items = append(items, dnsCandidate{IP: "8.8.8.77", Country: "JP", Line: line, Pool: pool, State: "failed", Provider: "xTom"})
				remote := []dnsRemoteRecord{{Name: name, Type: "A", Line: line, TTL: c.TTL, Status: "ACTIVE", Values: []string{old}}}
				p := dnsBuildHuaweiPlan(c, items, remote, false)
				i := slices.IndexFunc(p, func(r dnsPlanRecord) bool { return r.Name == name && r.Line == line })
				if i < 0 {
					t.Fatalf("missing line %s", line)
				}
				r := p[i]
				switch {
				case n == 0:
					if r.Action != "hold" || !slices.Equal(r.Desired, []string{old}) || len(r.RetainedIPs) != 0 {
						t.Fatal(r)
					}
				case n < 5:
					if r.Action != "update" || len(r.Desired) != n+1 || !slices.Contains(r.Desired, next) || !slices.Equal(r.RetainedIPs, []string{old}) {
						t.Fatalf("%s n=%d %+v", line, n, r)
					}
				default:
					// Full, ranked selection retains legacy deterministic replacement.
					if r.Action != "update" || len(r.Desired) != 5 || slices.Contains(r.Desired, old) || len(r.RetainedIPs) != 0 {
						t.Fatal(r)
					}
				}
				for _, other := range p {
					if other.Line != line && slices.Contains(other.Desired, old) {
						t.Fatalf("retain-only address crossed lines: %+v", other)
					}
					if slices.Contains(other.Desired, "8.8.8.77") {
						t.Fatalf("failed candidate leaked: %+v", other)
					}
				}
			}
		}
	}
}

func TestDNSRangeProtectionHolds(t *testing.T) {
	const h, u, b = "8.8.8.8", "9.9.9.9", "1.1.1.1"
	c := dnsTestConfig()
	for _, tc := range []struct {
		name     string
		cur      []string
		limit    int
		ttl      int32
		proof    dnsBadAddresses
		action   string
		desired  []string
		retained []string
		why      string
	}{
		{"no new safe changes", []string{u, h}, 5, 300, nil, "hold", []string{u, h}, nil, "没有可安全变更"},
		{"capacity trims unknown old", []string{u, b}, 2, 300, nil, "update", []string{b, h}, []string{b}, ""},
		{"old metadata", []string{u}, 5, 60, nil, "hold", []string{u}, nil, "TTL"},
		{"duplicate", []string{u, u}, 5, 300, nil, "hold", []string{u, u}, nil, "唯一的公网"},
		{"non-IP", []string{"bogus"}, 5, 300, nil, "hold", []string{"bogus"}, nil, "唯一的公网"},
		{"private", []string{"10.0.0.1"}, 5, 300, nil, "hold", []string{"10.0.0.1"}, nil, "唯一的公网"},
		{"new plus mixed evidence", []string{u, b}, 5, 300, dnsBadAddresses{{false, b}: true}, "update", []string{h, u}, []string{u}, "明确依据"},
		{"existing plus mixed evidence", []string{u, b, h}, 5, 300, dnsBadAddresses{{false, b}: true}, "update", []string{h, u}, []string{u}, "明确依据"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.MaxIPs = tc.limit
			item := dnsCandidate{IP: h, Country: "JP", Line: "default_view", State: "healthy"}
			old := dnsRemoteRecord{Name: "jp." + c.Domain, Type: "A", Line: item.Line, TTL: tc.ttl, Status: "ACTIVE", Values: tc.cur}
			r := dnsBuildHuaweiPlan(c, []dnsCandidate{item}, []dnsRemoteRecord{old}, false, tc.proof)[0]
			if r.Action != tc.action || !sameSet(r.Desired, tc.desired) || !sameSet(r.RetainedIPs, tc.retained) {
				t.Fatal(r)
			}
			if tc.action == "hold" && (len(r.RetainedIPs) != 0 || !strings.Contains(r.Reason, tc.why)) {
				t.Fatal(r)
			}
			if tc.why == "明确依据" && !strings.Contains(r.Reason, tc.why) {
				t.Fatal(r)
			}
		})
	}
}

func TestDNSRangeWorkerPreviewAndApply(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	c := dnsTestConfig()
	old := dnsRemoteRecord{ID: "de", Name: "de." + c.Domain, Type: "A", Line: "default_view", Status: "ACTIVE", TTL: c.TTL, Values: []string{"9.9.9.9"}}
	for _, mode := range []string{"preview", "sync"} {
		f := &dnsFakeProvider{records: []dnsRemoteRecord{old}}
		report := dnsReport{Mode: mode}
		if err := a.executeDNS(ctx, c, &report, f); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(report.Records, func(r dnsPlanRecord) bool { return r.Name == old.Name })
		if i < 0 {
			t.Fatal("missing managed line", report.Records)
		}
		r := report.Records[i]
		if r.Action != "update" || !sameSet(r.Desired, []string{"9.9.9.9", "8.8.8.8"}) || !slices.Equal(r.RetainedIPs, old.Values) || r.Applied != (mode == "sync") {
			t.Fatal(mode, r, report.Warning)
		}
		if mode == "preview" && len(f.writes) != 0 {
			t.Fatal("preview wrote", f.writes)
		}
		if mode == "sync" && !slices.ContainsFunc(f.writes, func(w dnsPlanRecord) bool { return w.Name == old.Name && sameSet(w.Desired, r.Desired) }) {
			t.Fatal("fake provider did not receive safe union")
		}
	}
}

func TestCloudflareRangeProtectedUpdate(t *testing.T) {
	c := dnsTestConfig()
	c.Domain = "example.test"
	old := cfRR("old", "9.9.9.9")
	item := dnsCandidate{IP: "8.8.8.8", Country: "HK", State: "healthy"}
	plan := func(rows ...cloudflareDNSRecord) dnsPlanRecord {
		p := dnsBuildPlan(c, []dnsCandidate{item}, cloudflareRemoteRecords(rows), nil, false)
		return p[slices.IndexFunc(p, func(r dnsPlanRecord) bool { return r.Name == cfFixtureName })]
	}
	r := plan(old)
	f := cfMock(t, old)
	if len(r.RetainedIPs) != 1 {
		t.Fatal(r)
	}
	if err := f.apply(r); err != nil {
		t.Fatal(err)
	}
	after, seq := f.state()
	if after["old"] != old || !slices.Equal(seq, []string{"GET", "POST 8.8.8.8", "GET"}) {
		t.Fatal(after, seq)
	}
	// Defend the provider entry point against a stale/malformed protected plan.
	malformed := r
	malformed.Desired = []string{item.IP}
	refused := cfMock(t, old)
	if err := refused.apply(malformed); err == nil {
		t.Fatal("protected plan would have removed an existing address")
	}
	if _, events := refused.state(); !slices.Equal(events, []string{"GET"}) {
		t.Fatal("mutated malformed plan", events)
	}
	for _, which := range []string{"proxy", "different TTL", "duplicate IDs per value"} {
		rows := []cloudflareDNSRecord{old}
		switch which {
		case "proxy":
			rows[0].Proxied = true
		case "different TTL":
			rows[0].TTL = 60
		default:
			dup := old
			dup.ID = "old-2"
			rows = append(rows, dup)
		}
		if p := plan(rows...); p.Action != "hold" || len(p.RetainedIPs) != 0 {
			t.Fatal(which, p)
		}
		f := cfMock(t, rows...)
		if err := f.apply(r); err == nil {
			t.Fatal("stale preview accepted", which)
		}
		_, events := f.state()
		if !slices.Equal(events, []string{"GET"}) {
			t.Fatal("changed provider metadata under a protected merge", which, events)
		}
	}
}
