package ipguard

import "testing"

func TestPreferredV2RejectsDominatedAndFlakyCandidates(t *testing.T) {
	cases := []struct {
		ip       string
		pairs    int
		latency  float64
		failures int
		eligible bool
		want     string
	}{
		{"1.1.1.1", 5, 150 + 30/4., 0, true, evidenceHealthy},
		{"1.1.1.2", 5, 170 + 130/4., 0, true, evidenceHealthy},
		{"1.1.1.3", 3, 70, 0, true, evidenceInsufficient},
		{"1.1.1.4", 5, 30, 1, true, evidenceRecheck},
		{"1.1.1.5", 5, 25, 2, true, evidenceFailed},
		{"1.1.1.6", 5, 20, 0, false, evidenceUnavailable},
		{"1.1.1.7", 4, 10, 0, true, evidenceHealthy},
	}
	var chosen preferredCandidateV2
	for _, tc := range cases {
		c := preferredCandidateV2{IP: tc.ip, Paired: tc.pairs, Latency: tc.latency}
		c.classify(tc.eligible, tc.failures)
		if c.Evidence != tc.want {
			t.Fatalf("%s: %s, want %s", tc.ip, c.Evidence, tc.want)
		}
		if c.betterThan(chosen) {
			chosen = c
		}
	}
	if chosen.IP != "1.1.1.1" {
		t.Fatal(chosen)
	}
}

func TestPreferredV2DownloadMustBeSameTrialAndComparableLatency(t *testing.T) {
	countries := map[string]string{"a": "HK", "b": "HK"}
	a := preferredCandidateV2{IP: "a", Paired: 5, Latency: 100, Evidence: evidenceHealthy, DownloadTrial: "same", Download: downloadIncomplete}
	b := preferredCandidateV2{IP: "b", Paired: 5, Latency: 110, Evidence: evidenceHealthy, DownloadTrial: "same", Download: downloadPass}
	choose := func(want string) {
		t.Helper()
		if got := choicesV2(countries, map[string]map[string]preferredCandidateV2{
			"a": {"telecom": a}, "b": {"telecom": b},
		})["HK"]["telecom"].IP; got != want {
			t.Fatalf("want %s; got %s", want, got)
		}
	}
	choose("b")
	b.DownloadTrial = "different"
	choose("a")
	b.DownloadTrial = "same"
	b.Latency = 130
	choose("a")
	b.Latency = 110
	b.Paired = 4
	choose("a")
	a.Download = downloadUnknown
	b.Paired = 5
	choose("a")
}
