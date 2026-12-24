package ipguard

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDNSHostingRankUsesOnlyExactLabels(t *testing.T) {
	for want, aliases := range [][]string{
		{"Gomami", " gomami ", "GOMAMI - GoMami Networks"}, {"DMIT", "Dmit", "DMIT - DMIT Cloud Services"},
		{"腾讯", "腾讯云", "tEnCeNt", "Tencent Cloud", "TENCENT-NET-AP-CN - Tencent Building, Kejizhongyi Avenue"}, {"ISIF", "ISIF-AS ISIF OU"},
		{"阿里", "阿里云", "Alibaba", "Alibaba Cloud", "Aliyun", "ALIBABA-CN-NET - Alibaba (US) Technology Co., Ltd."},
		{"", "not-dmit", "ISIF reseller", "Gomami / DMIT", "Tencent routes", "AS906", "via 阿里云", "unlisted", "SAKURA-AS SAKURA LINK LIMITED / ISIF-AS ISIF OU", "XTOM xTom Pty Ltd", "XTOM-JAPAN xTom Japan Corporation"},
	} {
		for _, alias := range aliases {
			if rank := dnsHostingRank("HK", alias); rank != want {
				t.Fatalf("%q: got rank %d, want %d", alias, rank, want)
			}
		}
	}
	for _, region := range []string{"SG", "JP"} {
		for want, labels := range [][]string{{"xTom", "XTOM-JAPAN xTom Japan Corporation", "XTOM xTom Pty Ltd"}, {"腾讯", "Tencent Cloud"}, {"GoMami"}, {"DMIT"}, {"ISIF"}, {"阿里云"}, {"AS8888", "AS3258", "xTom Transit", "not xTom / Tencent", "XTOM-JAPAN via reseller", "unknown"}} {
			for _, label := range labels {
				if got := dnsHostingRank(region, label); got != want {
					t.Fatalf("%s %q rank=%d want=%d", region, label, got, want)
				}
			}
		}
	}
}

func TestDNSRegionalSelectionHasFiveDistinctAddressesAfterAllGates(t *testing.T) {
	c := dnsTestConfig() // legacy 10 is bounded, never overrides a smaller configured limit
	for _, country := range []string{"SG", "JP", "HK", "US", "DE"} {
		var items []dnsCandidate
		for i, provider := range []string{"other", "阿里云", "ISIF", "Tencent Cloud", "DMIT", "gomami", "GOMAMI"} {
			items = append(items, dnsCandidate{IP: fmt.Sprintf("8.8.1.%d", i+1), Country: country, Delay: float64(i + 1), State: "healthy", Provider: provider})
		}
		items = append(items, items[2], items[6], dnsCandidate{IP: "8.8.2.1", Country: country, Provider: "Gomami", State: "failed"},
			dnsCandidate{IP: "8.8.2.2", Country: country, Provider: "DMIT", State: "pending"},
			dnsCandidate{IP: "8.8.2.3", Country: country, Provider: "Gomami", State: "healthy", Delay: math.Inf(1)},
			dnsCandidate{IP: "10.1.1.1", Country: country, Provider: "DMIT", State: "healthy"},
			dnsCandidate{IP: "2001:4860:4860::8888", Country: country, Provider: "DMIT", State: "healthy"})
		key := strings.ToLower(country) + "." + c.Domain + "/A"
		want := []string{"8.8.1.3", "8.8.1.4", "8.8.1.5", "8.8.1.6", "8.8.1.7"}
		if country == "US" || country == "DE" {
			want = []string{"8.8.1.1", "8.8.1.2", "8.8.1.3", "8.8.1.4", "8.8.1.5"}
		}
		for _, limit := range []int{10, 5, 2} {
			c.MaxIPs = limit
			target := want
			if limit == 2 && country == "HK" {
				target = want[3:] // not one per company: both best-ranked HK Gomami IPs qualify
			} else if limit == 2 && (country == "JP" || country == "SG") {
				target = []string{"8.8.1.4", "8.8.1.6"} // Tencent before the two Gomami IPs in JP/SG
			} else if limit == 2 {
				target = want[:2]
			}
			for i := 0; i < 2; i++ {
				if got := dnsDesired(c, items)[key].Desired; !slices.Equal(got, target) {
					t.Fatalf("%s limit=%d got %v, want %v", country, limit, got, target)
				}
				slices.Reverse(items)
			}
		}
	}
}

func TestDNSRegionalProviderDoesNotBypassLatencyWindow(t *testing.T) {
	c := dnsTestConfig()
	c.Provider, c.MaxIPs = "cloudflare", 1
	items := []dnsCandidate{
		{IP: "8.8.8.1", Country: "SG", State: "healthy", Delay: 30, Provider: "Other"},
		{IP: "8.8.8.2", Country: "SG", State: "healthy", Delay: 40, Provider: "DMIT"},
		{IP: "8.8.8.3", Country: "SG", State: "healthy", Delay: 40.1, Provider: "Gomami"},
	}
	dnsSelectLatency(items)
	if items[2].State != "pending" || !sameSet(dnsDesired(c, items)["sg."+c.Domain+"/A"].Desired, []string{"8.8.8.2"}) {
		t.Fatalf("provider overrode CF's SG +10ms window: %+v", items)
	}
}

func TestDNSRegionalWebsiteKeepsCrossRegionSlotsAndEvidence(t *testing.T) {
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL = true, "https://site.example/"
	items := []dnsCandidate{}
	add := func(country, provider string, delay int) {
		items = append(items, dnsCandidate{IP: fmt.Sprintf("8.8.2.%d", len(items)+1), Country: country, Pool: "cf", State: "healthy", Delay: float64(delay), Provider: provider, HTTPSState: "healthy", HTTPSURL: c.WebsiteURL})
	}
	add("HK", "other", 1)
	add("JP", "other", 2)
	add("SG", "other", 3)
	add("HK", "DMIT", 4)
	add("JP", "腾讯", 5)
	add("SG", "ISIF", 6)
	add("HK", "Gomami", 7)
	add("JP", "DMIT", 8)
	add("SG", "DMIT", 9)
	add("US", "Gomami", 0)
	add("SG", "Gomami", 2)
	items[len(items)-1].HTTPSURL = "https://wrong.example/"
	add("JP", "Gomami", 1)
	items[len(items)-1].HTTPSState = "unknown"
	add("HK", "XTOM xTom Pty Ltd", 9)
	add("JP", "XTOM-JAPAN xTom Japan Corporation", 8)
	add("SG", "XTOM xTom Pty Ltd", 9)
	items = append(items, items[0])
	dnsSelectLatency(items)
	// Old delay order allocated HK=2, JP=2, SG=1. Prefer hosts only within each.
	want := []string{"8.8.2.4", "8.8.2.5", "8.8.2.7", "8.8.2.14", "8.8.2.15"}
	if got := dnsDesired(c, items)["url."+c.Domain+"/A"].Desired; !sameSet(got, want) {
		t.Fatalf("global slots, URL evidence or deduplication changed: got %v, want %v", got, want)
	}
}

func TestDNSRegionalFallbackDoesNotExportProviderPolicyToOtherCountries(t *testing.T) {
	for _, provider := range []string{"huawei", "cloudflare"} {
		c := dnsTestConfig()
		c.Provider = provider
		var items []dnsCandidate
		remote := []dnsRemoteRecord{}
		for _, country := range []string{"HK", "JP"} {
			for i := 1; i <= 7; i++ {
				second := 1
				if country == "JP" {
					second = 2
				}
				item := dnsCandidate{IP: fmt.Sprintf("8.%d.3.%d", second, i), Country: country, State: "healthy", Line: "default_view", Delay: float64(i)}
				if i >= 6 {
					item.Provider = "Gomami"
				}
				items = append(items, item)
			}
		}
		for _, dest := range []string{"de", "us", "sg", "hk", "jp"} {
			remote = append(remote, dnsRemoteRecord{ID: dest, Name: dest + "." + c.Domain, Type: "A", Line: "default_view", Status: "ACTIVE", TTL: c.TTL, Values: []string{"9.9.9.9"}})
		}
		var plan []dnsPlanRecord
		if provider == "huawei" {
			plan = dnsBuildHuaweiPlan(c, items, remote, false)
		} else {
			plan = dnsBuildPlan(c, items, remote, nil, false)
		}
		if len(plan) != 5 {
			t.Fatalf("unexpected groups: %+v", plan)
		}
		for _, r := range plan {
			index := 1
			if r.Country == "JP" || (provider == "cloudflare" && r.Country == "US") {
				index = 2
			}
			numbers := []int{1, 2, 3, 4, 5}
			if dnsPreferredRegion(r.Country) {
				numbers = []int{1, 2, 3, 6, 7}
			}
			want := []string{}
			for _, n := range numbers {
				want = append(want, fmt.Sprintf("8.%d.3.%d", index, n))
			}
			if !sameSet(r.Desired, want) {
				t.Fatalf("%s %s: got %v want %v", provider, r.Country, r.Desired, want)
			}
		}
	}
}

func TestDNSShortPoolKeepsEveryCurrentlyQualifiedAddress(t *testing.T) {
	c := dnsTestConfig()
	for n := 0; n <= 5; n++ {
		var items []dnsCandidate
		current := []string{"8.8.4.1", "8.8.4.2", "8.8.4.3", "8.8.4.4", "8.8.4.5"}
		for i, ip := range current {
			state := "failed"
			if i < n {
				state = "healthy"
			}
			items = append(items, dnsCandidate{IP: ip, Country: "JP", Line: "Dianxin", State: state, Provider: "other", Delay: float64(i + 1)})
		}
		items = append(items, dnsCandidate{IP: current[0], Country: "JP", Line: "Dianxin", State: "pending", Provider: "Gomami"})
		r := dnsBuildHuaweiPlan(c, items, []dnsRemoteRecord{{Name: "jp." + c.Domain, Type: "A", Line: "Dianxin", Status: "ACTIVE", TTL: c.TTL, Values: current}}, false)[0]
		want := current
		if !sameSet(r.Desired, want) || (n < 5 && r.Action != "hold") || (n == 5 && r.Action != "unchanged") {
			t.Fatalf("eligible=%d: %+v", n, r)
		}
	}
}

func TestDNSFallbackUsesDestinationBrandOrderWithoutChangingSourceCountry(t *testing.T) {
	c := dnsTestConfig()
	c.MaxIPs = 2
	for _, source := range []string{"HK", "JP"} {
		var items []dnsCandidate
		for i, provider := range []string{"other", "GoMami", "DMIT", "腾讯", "xTom"} {
			items = append(items, dnsCandidate{IP: fmt.Sprintf("8.8.6.%d", i+1), Provider: provider, Country: source, Line: "default_view", State: "healthy", Delay: float64(i + 1)})
		}
		var remote []dnsRemoteRecord
		for _, dest := range []string{"hk", "jp", "sg", "de"} {
			remote = append(remote, dnsRemoteRecord{ID: dest, Name: dest + "." + c.Domain, Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"8.8.6.1"}})
		}
		p := dnsBuildHuaweiPlan(c, items, remote, false)
		if len(p) != 4 {
			t.Fatalf("source=%s unexpected groups %+v", source, p)
		}
		for _, r := range p {
			want := []string{"8.8.6.1", "8.8.6.2"}
			switch r.Country {
			case "HK":
				want = []string{"8.8.6.2", "8.8.6.3"}
			case "JP", "SG":
				want = []string{"8.8.6.4", "8.8.6.5"}
			}
			if !sameSet(r.Desired, want) || (r.Country != source && !strings.Contains(r.Reason, source)) {
				t.Fatalf("%s -> %s: %+v expected %v", source, r.Country, r, want)
			}
		}
	}
}

func TestDNSPartialSetDistinguishesPureAdditionUnknownAndConfirmedSafetyEvidence(t *testing.T) {
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL = true, "https://site.example/"
	for _, website := range []bool{false, true} {
		name := "jp." + c.Domain
		pool := ""
		if website {
			name = "url." + c.Domain
			pool = "cf"
		}
		one, two, old := "1.1.1.1", "1.1.1.2", "1.1.1.3"
		items := []dnsCandidate{{IP: one, Pool: pool, Country: "JP", State: "healthy", HTTPSURL: c.WebsiteURL, HTTPSState: "healthy"}, {IP: two, Pool: pool, Country: "JP", State: "healthy", HTTPSURL: c.WebsiteURL, HTTPSState: "healthy"}}
		for _, tc := range []struct {
			current, want, retained []string
			proof                   dnsBadAddresses
		}{
			{[]string{one}, []string{one, two}, nil, nil},
			{[]string{one, old}, []string{one, two, old}, []string{old}, nil},
			{[]string{old}, []string{one, two, old}, []string{old}, dnsBadAddresses{{!website, old}: true}},
			{[]string{old}, []string{one, two}, nil, dnsBadAddresses{{website, old}: true}},
			{[]string{old, "1.1.1.4"}, []string{one, two, "1.1.1.4"}, []string{"1.1.1.4"}, dnsBadAddresses{{website, old}: true}},
		} {
			remote := []dnsRemoteRecord{{Name: name, Type: "A", Line: "default_view", TTL: c.TTL, Status: "ACTIVE", Values: tc.current}}
			p := dnsBuildPlan(c, items, remote, nil, false, tc.proof)
			r := p[slices.IndexFunc(p, func(r dnsPlanRecord) bool { return r.Name == name })]
			action := "update"
			if sameSet(tc.current, tc.want) {
				action = "hold"
			}
			if r.Action != action || !sameSet(r.Desired, tc.want) || !sameSet(r.RetainedIPs, tc.retained) {
				t.Fatalf("website=%v current=%v want=%v retained=%v: %+v", website, tc.current, tc.want, tc.retained, r)
			}
		}
	}
}

func TestDNSPublishedLabelsUseUniqueLongestOriginAndNeverOverrideManualLabels(t *testing.T) {
	a := paginationApp(t)
	c := dnsTestConfig()
	c.WebsiteEnabled = true
	c.WebsiteURL = "https://site.example/"
	ctx := context.Background()
	_, err := a.db.Exec(ctx, `
 INSERT INTO asns(asn_number,name,holder) VALUES(64512,'local label','GOMAMI - GoMami Networks'),(64513,'ISIF',''),(64514,'unused','DMIT');
 INSERT INTO asn_prefixes(asn_id,prefix)
 SELECT id,'8.8.3.0/24' FROM asns WHERE asn_number=64512;
 INSERT INTO asn_prefixes(asn_id,prefix)
 SELECT id,ip::cidr FROM asns CROSS JOIN unnest(ARRAY['8.8.3.2/32','8.8.3.3/32']) ip WHERE asn_number=64513;
 INSERT INTO asn_prefixes(asn_id,prefix) SELECT id,'8.8.3.3/32' FROM asns WHERE asn_number=64514;
 INSERT INTO networks(name,cidr,provider,asn) VALUES
 ('explicit-other','8.8.3.4/32','Unlisted company',''),('conflicting-manual-asn','8.8.3.5/32','','AS64513');
 INSERT INTO available_ip_snapshot(ip,country,provider) SELECT ('8.8.3.'||i)::inet,'HK','untrusted/synthetic cache' FROM generate_series(1,5) i;
 INSERT INTO ip_blacklist(ip) VALUES('8.8.3.6');`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"8.8.3.1": "GOMAMI - GoMami Networks", "8.8.3.2": "ISIF", "8.8.3.3": "", "8.8.3.4": "Unlisted company", "8.8.3.5": ""}
	items, _, err := a.dnsCandidates(ctx, c)
	if err != nil || len(items) != 10 {
		t.Fatalf("candidate count=%d: %v", len(items), err)
	}
	for _, item := range items {
		if item.Provider != want[item.IP] {
			t.Errorf("%s got %q want %q", item.IP, item.Provider, want[item.IP])
		}
	}
	remote := []dnsRemoteRecord{{Name: "url." + c.Domain, Type: "A", Line: "default_view", Values: []string{"8.8.3.1", "8.8.3.3", "8.8.3.6", "8.8.3.7"}}, {Name: "private." + c.Domain, Type: "A", Line: "default_view", Values: []string{"8.8.3.8"}}}
	facts, err := a.dnsPublishedFacts(ctx, c, remote)
	if err != nil || len(facts) != 4 || facts["8.8.3.3"].provider != "" || facts["8.8.3.7"].provider != want["8.8.3.1"] || !facts["8.8.3.6"].blacklisted {
		t.Fatalf("published-only facts: %+v %v", facts, err)
	}
}

func TestDNSRecheckingCannotWriteAnOversizeOrPartialFallback(t *testing.T) {
	c := dnsTestConfig()
	var items []dnsCandidate
	var current []string
	for i := 1; i <= 8; i++ {
		ip := fmt.Sprintf("8.8.4.%d", i)
		current = append(current, ip)
		if i <= 6 {
			items = append(items, dnsCandidate{IP: ip, Country: "JP", Line: "default_view", State: dnsProxyRechecking})
		}
		if i <= 5 {
			items = append(items, dnsCandidate{IP: fmt.Sprintf("8.8.5.%d", i), Country: "HK", Line: "default_view", State: "healthy"})
		}
	}
	var remote []dnsRemoteRecord
	for _, line := range []string{"default_view", "Dianxin", "Liantong"} {
		remote = append(remote, dnsRemoteRecord{Name: "jp." + c.Domain, Type: "A", Line: line, Status: "ACTIVE", TTL: c.TTL, Values: current})
	}
	seen := 0
	for _, r := range dnsBuildHuaweiPlan(c, items, remote, false) {
		if r.Name == "jp."+c.Domain {
			seen++
			if r.Action != "hold" || !sameSet(r.Desired, current) {
				t.Fatalf("oversize/partial write: %+v", r)
			}
		}
	}
	if seen != 3 {
		t.Fatalf("managed lines=%d", seen)
	}
}

func TestDNSPublishedExplicitPeerProofNeedsRealSNIAndCertificateTime(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	c := dnsTestConfig()
	remote := []dnsRemoteRecord{{Name: "hk." + c.Domain, Type: "A", Line: "default_view", Values: []string{"1.1.1.1"}}}
	for _, tc := range []struct {
		sni      string
		attempts int
		sha, age string
		ok       bool
	}{
		{"sample.invalid", 1, strings.Repeat("ab", 32), "1 minute", true},
		{"", 0, "", "1 minute", false}, {"sample.invalid", 1, "", "1 minute", false},
		{"sample.invalid", 1, strings.Repeat("ab", 32), "2 hours", false}, {"sample.invalid", 1, strings.Repeat("ab", 32), "-3 minutes", false},
	} {
		_, err := a.db.Exec(ctx, `UPDATE node_ip_pool SET checked_at=now(),certificate=jsonb_build_object('status','invalid','server_name',$1::text,'attempts',$2::int,'sha256',$3::text,'checked_at',now()-$4::interval) WHERE ip='1.1.1.1'`, tc.sni, tc.attempts, tc.sha, tc.age)
		if err != nil {
			t.Fatal(err)
		}
		facts, err := a.dnsPublishedFacts(ctx, c, remote)
		if err != nil || facts["1.1.1.1"].invalidNodeCert != tc.ok {
			t.Fatalf("proof=%+v facts=%+v err=%v", tc, facts, err)
		}
	}
	if _, err := a.db.Exec(ctx, `UPDATE node_ip_pool SET certificate=jsonb_set(certificate,'{checked_at}','"invalid"') WHERE ip='1.1.1.1'`); err != nil {
		t.Fatal(err)
	}
	if facts, err := a.dnsPublishedFacts(ctx, c, remote); err != nil || facts["1.1.1.1"].invalidNodeCert {
		t.Fatalf("malformed legacy cert: %+v %v", facts, err)
	}
	now := time.Now()
	if dnsVerifiedInvalidPeer(&certificateCheck{Status: "invalid", CheckedAt: now}, now) {
		t.Fatal("missing SNI was treated as a checked peer")
	}
}

func TestDNSEffectiveCapLeavesStoredPolicyFingerprintAndQueueUntouched(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	for _, cap := range []int{1, 4, 5, 10, 50} {
		if _, err := a.db.Exec(ctx, `UPDATE dns_settings SET config=jsonb_set(config,'{max_ips}',to_jsonb($1::int)),requested='preview' WHERE id`, cap); err != nil {
			t.Fatal(err)
		}
		var before, after, request string
		var stored int
		if err := a.db.QueryRow(ctx, "SELECT md5(config::text) FROM dns_settings WHERE id").Scan(&before); err != nil {
			t.Fatal(err)
		}
		c, err := a.loadDNSConfig(ctx)
		if err != nil || c.MaxIPs != min(cap, 5) {
			t.Fatalf("cap %d => %+v %v", cap, c, err)
		}
		if err := a.db.QueryRow(ctx, "SELECT md5(config::text),requested,(config->>'max_ips')::int FROM dns_settings WHERE id").Scan(&after, &request, &stored); err != nil || after != before || request != "preview" || stored != cap {
			t.Fatalf("view mutated original config or queued run: %v", err)
		}
	}
}
