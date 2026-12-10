package ipguard

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestWebsiteVerdictsUseSameEvidenceInAnyProbeOrder(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	makeProbe := func(region string, length int, delay float64, success, control bool) websiteProbe {
		p := websiteProbe{Region: region, Online: true, ControlOK: control}
		for i := length; i >= 0; i-- {
			p.Samples = append(p.Samples, websiteSample{dnsSample: dnsSample{At: now.Add(-time.Duration(i) * time.Minute), Success: success, Delay: delay}})
		}
		return p
	}
	cert := makeProbe("A", 0, 0, false, false)
	cert.Samples[0].ErrorKind = "certificate"
	sustained := makeProbe("B", 5, 0, false, true)
	noControl := makeProbe("B", 5, 0, false, false)
	both := makeProbe("C", 5, 0, false, true)
	both.Samples[len(both.Samples)-1].ErrorKind = "certificate"
	oldCert := makeProbe("A", 0, 0, false, true)
	oldCert.Samples[0].ErrorKind, oldCert.Samples[0].At = "certificate", now.Add(-91*time.Second)
	h1, h2 := makeProbe("A", 2, 21, true, true), makeProbe("B", 2, 37, true, true)
	for _, tc := range []struct {
		name   string
		probes []websiteProbe
		want   websiteVerdict
		state  string
		delay  float64
	}{
		{"healthy costs unchanged", []websiteProbe{h1, h2}, websiteHealthy, "healthy", 37},
		{"one region", []websiteProbe{h1}, websiteInsufficient, "unknown", 0},
		{"no observations", nil, websiteInsufficient, "unknown", 0},
		{"unconfirmed failure", []websiteProbe{noControl, h1}, websiteInsufficient, "unknown", 0},
		{"under five minutes", []websiteProbe{makeProbe("B", 4, 0, false, true), h1}, websiteInsufficient, "unknown", 0},
		{"certificate alone", []websiteProbe{cert, noControl}, websiteCertificateOnly, "failed", 0},
		{"other cert stale", []websiteProbe{oldCert, sustained}, websiteSustainedOnly, "failed", 0},
		{"both distinct probes", []websiteProbe{cert, sustained}, websiteBoth, "failed", 0},
		{"both same probe", []websiteProbe{both}, websiteBoth, "failed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				got, delay := dnsWebsiteProbeVerdict(tc.probes, now, dnsTestConfig())
				if got != tc.want || got.state() != tc.state || delay != tc.delay {
					t.Fatalf("verdict/state/delay=%d/%s/%v, want %d/%s/%v", got, got.state(), delay, tc.want, tc.state, tc.delay)
				}
				for i, j := 0, len(tc.probes)-1; i < j; i, j = i+1, j-1 {
					tc.probes[i], tc.probes[j] = tc.probes[j], tc.probes[i]
				}
			}
		})
	}
}

func TestWebsiteHistoryCountsAreBoundedAndOptional(t *testing.T) {
	s := &websiteProbeSummary{}
	for i := range 1000 {
		s.add([]string{"HK", "jp", "SG", "US", ""}[i%5], websiteVerdict(i%6))
	}
	partition := func(c websiteVerdictCounts) int {
		return c.Healthy + c.Insufficient + c.CertificateOnly + c.SustainedOnly + c.Both + c.Blacklisted
	}
	if s.All.Total != 1000 || s.HKJPSG.Total != 600 || partition(s.All) != 1000 || partition(s.HKJPSG) != 600 {
		t.Fatalf("counts overlap or omit candidates: %+v", s)
	}
	for _, mode := range []string{"preview", "sync"} {
		r := dnsReport{Mode: mode, Candidates: []dnsCandidate{{IP: "192.0.2.5"}}, WebsiteProbeSummary: s}
		b, err := json.Marshal(dnsHistoryReport(r).compact())
		if err != nil {
			t.Fatal(err)
		}
		var got dnsReport
		if err := json.Unmarshal(b, &got); err != nil || got.WebsiteProbeSummary == nil || *got.WebsiteProbeSummary != *s || strings.Contains(string(b), "192.0.2.5") || strings.Contains(string(b), `"candidates"`) {
			t.Fatalf("history lost or leaked evidence: %s %v", b, err)
		}
		evidence, err := json.Marshal(got.WebsiteProbeSummary)
		if err != nil || len(evidence) > 512 {
			t.Fatalf("unexpected report size: %d err=%v", len(evidence), err)
		}
	}
	for _, old := range []string{`{"mode":"sync"}`, `{"mode":"preview","interrupted":true}`} {
		var r dnsReport
		if err := json.Unmarshal([]byte(old), &r); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(dnsHistoryReport(r))
		if err != nil || strings.Contains(string(b), "website_probe_summary") {
			t.Fatalf("unknown history misrepresented as zero: %s %v", b, err)
		}
	}
}

func TestWebsiteHistoryCountsSurviveRetentionAndAPI(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	s := &websiteProbeSummary{}
	s.add("HK", websiteBoth)
	s.add("US", websiteInsufficient)
	r := dnsReport{Mode: "sync", StartedAt: time.Now().UTC(), Records: []dnsPlanRecord{{Name: "fixture.invalid", Applied: true}}, Candidates: []dnsCandidate{{IP: "192.0.2.5"}}, WebsiteProbeSummary: s}
	for i := range 2 {
		if _, err := a.db.Exec(ctx, `UPDATE dns_settings SET running=true,report='{"active_started_at":"fixture"}'`); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			r.WebsiteProbeSummary = &websiteProbeSummary{}
		}
		a.finishDNSRun(ctx, a.db, r, 300, "fixture")
	}
	var detail bool
	if err := a.db.QueryRow(ctx, `SELECT report ?| ARRAY['records','candidates'] FROM dns_sync_runs ORDER BY id LIMIT 1`).Scan(&detail); err != nil || detail {
		t.Fatalf("older detail not compacted: %v err=%v", detail, err)
	}
	w := pageRequest(t, func(w http.ResponseWriter, r *http.Request) { r.SetPathValue("kind", "history"); a.listDNSItems(w, r) }, "/dns/list/history?page=1", 200)
	var rows []struct {
		Report dnsReport `json:"report"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("history API: %v count=%d", err, len(rows))
	}
	if rows[1].Report.WebsiteProbeSummary == nil || *rows[1].Report.WebsiteProbeSummary != *s || rows[1].Report.Records != nil || rows[1].Report.Candidates != nil {
		t.Fatal("older API result lost summary or exposed retired details")
	}
	if rows[0].Report.WebsiteProbeSummary == nil || rows[0].Report.WebsiteProbeSummary.All.Total != 0 {
		t.Fatal("an evaluated empty pool was not recorded as zero")
	}
}
