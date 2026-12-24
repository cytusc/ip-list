package ipguard

import (
	"fmt"
	"testing"
	"time"
)

func TestWebsiteProbeAdmission(t *testing.T) {
	now := time.Now().UTC()
	passed := []websiteSample{}
	for offset := 120; offset >= 0; offset -= 30 {
		passed = append(passed, websiteSample{dnsSample: dnsSample{At: now.Add(-time.Duration(offset) * time.Second), Success: true, Delay: 20}})
	}
	for _, test := range []struct {
		name   string
		probes []websiteProbe
		want   string
	}{
		{"two regions", []websiteProbe{{Region: "guangzhou", Online: true, Samples: passed}, {Region: "shanghai", Online: true, Samples: passed}}, "healthy"},
		{"same region", []websiteProbe{{Region: "guangzhou", Online: true, Samples: passed}, {Region: "guangzhou", Online: true, Samples: passed}}, "unknown"},
		{"one probe", []websiteProbe{{Online: true, Samples: passed}}, "unknown"},
		{"no probes", nil, "unknown"},
		{"stale", []websiteProbe{{Region: "guangzhou", Online: true, Samples: passed[:1]}, {Region: "shanghai", Online: true, Samples: passed}}, "unknown"},
		{"offline", []websiteProbe{{Online: true, Samples: passed}, {Samples: passed}}, "unknown"},
		{"offline probe does not block", []websiteProbe{{Region: "guangzhou", Online: true, Samples: passed}, {Region: "shanghai", Online: true, Samples: passed}, {Samples: passed}}, "healthy"},
		{"online probe without samples ignored", []websiteProbe{{Region: "guangzhou", Online: true, Samples: passed}, {Region: "shanghai", Online: true, Samples: passed}, {Region: "hongkong", Online: true}}, "healthy"},
		{"certificate", []websiteProbe{{Online: true, Samples: passed}, {Online: true, Samples: []websiteSample{{dnsSample: dnsSample{At: now}, ErrorKind: "certificate"}}}}, "failed"},
		{"transient", []websiteProbe{{Online: true, Samples: passed}, {Online: true, ControlOK: true, Samples: []websiteSample{{dnsSample: dnsSample{At: now}, ErrorKind: "timeout"}}}}, "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			verdict, _ := dnsWebsiteProbeVerdict(test.probes, now, dnsTestConfig())
			if state := verdict.state(); state != test.want {
				t.Fatalf("got %s, want %s", state, test.want)
			}
		})
	}
	failed := []websiteSample{}
	for offset := 330; offset >= 0; offset -= 30 {
		failed = append(failed, websiteSample{dnsSample: dnsSample{At: now.Add(-time.Duration(offset) * time.Second)}, ErrorKind: "timeout"})
	}
	for _, control := range []bool{false, true} {
		verdict, _ := dnsWebsiteProbeVerdict([]websiteProbe{{Online: true, Samples: passed}, {Online: true, ControlOK: control, Samples: failed}}, now, dnsTestConfig())
		want := "unknown"
		if control {
			want = "failed"
		}
		if state := verdict.state(); state != want {
			t.Fatalf("control=%v got %s want %s", control, state, want)
		}
		if control && !websiteExplicitFailure(verdict) {
			t.Fatalf("controlled sustained HTTPS failure must be explicit removal evidence: %v", verdict)
		}
		if !control && websiteExplicitFailure(verdict) {
			t.Fatalf("uncorroborated failure must not be explicit removal evidence: %v", verdict)
		}
	}
	for _, test := range []struct {
		verdict websiteVerdict
		want    bool
	}{
		{websiteHealthy, false},
		{websiteInsufficient, false},
		{websiteCertificateOnly, true},
		{websiteSustainedOnly, true},
		{websiteBoth, true},
		{websiteBlacklisted, true},
	} {
		if got := websiteExplicitFailure(test.verdict); got != test.want {
			t.Fatalf("explicitFailure(%v) = %v, want %v", test.verdict, got, test.want)
		}
	}
}

func TestWebsiteDNSSelectsFewHTTPSVerifiedIPs(t *testing.T) {
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL, c.MaxIPs = true, "https://status.icu.im/", 50
	items := []dnsCandidate{}
	for index := range 10 {
		items = append(items, dnsCandidate{IP: fmt.Sprintf("1.1.1.%d", index+1), Country: "HK", Pool: "cf", State: "healthy", HTTPSState: "healthy", HTTPSURL: c.WebsiteURL, Delay: float64(index + 10)})
	}
	items[0].HTTPSState = "failed"
	items[1].HTTPSState = "unknown"
	got := dnsDesired(c, items)["url."+c.Domain+"/A"].Desired
	if fmt.Sprint(got) != "[1.1.1.3 1.1.1.4 1.1.1.5 1.1.1.6 1.1.1.7]" {
		t.Fatalf("unexpected website selection: %v", got)
	}
	items[2].State = "failed"
	remote := []dnsRemoteRecord{{Name: "url." + c.Domain, Type: "A", Line: "default_view", Status: "ACTIVE", Values: []string{"1.1.1.3"}}}
	plan := dnsBuildPlan(c, items, remote, nil, false)
	if len(plan) != 1 || plan[0].Action != "update" {
		t.Fatalf("failed current IP not replaced: %+v", plan)
	}
	for index := range items {
		items[index].HTTPSState = "unknown"
	}
	plan = dnsBuildPlan(c, items, remote, nil, false)
	if len(plan) != 1 || plan[0].Action != "hold" {
		t.Fatalf("no healthy replacement must retain DNS: %+v", plan)
	}
}

func TestWebsiteProbeLongMeasurementCycle(t *testing.T) {
	now := time.Now().UTC()
	samples := []websiteSample{
		{dnsSample: dnsSample{At: now.Add(-680 * time.Second), Success: true, Delay: 20}},
		{dnsSample: dnsSample{At: now.Add(-300 * time.Second), Success: true, Delay: 20}},
	}
	probes := []websiteProbe{
		{Region: "guangzhou", Online: true, Freshness: 408 * time.Second, Samples: samples},
		{Region: "hangzhou", Online: true, Freshness: 408 * time.Second, Samples: samples},
	}
	verdict, _ := dnsWebsiteProbeVerdict(probes, now, dnsTestConfig())
	if state := verdict.state(); state != "healthy" {
		t.Fatalf("completed measurement cycles rejected: %s", state)
	}
	if v, _ := dnsWebsiteProbeVerdict(probes, now.Add(109*time.Second), dnsTestConfig()); v.state() != "unknown" {
		t.Fatalf("stale latest measurement accepted: %s", v.state())
	}
	probes[1].Online = false
	verdict, _ = dnsWebsiteProbeVerdict(probes, now, dnsTestConfig())
	if state := verdict.state(); state != "unknown" {
		t.Fatalf("offline probe must remain unknown: %s", state)
	}
}
