package ipguard

import (
	"os"
	"time"
)

// V2 has no side effects unless enabled explicitly. Preview is independent of
// the published recommendation: in particular it doesn't alter claim ordering.
func preferredPolicyV2Enabled() bool { return os.Getenv("PREFERRED_POLICY_V2") == "1" }

// With five measurements, the "P95" field is the slowest successful sample.
// A gap is diagnostic: scoring it as a benefit can reward a slower Ping.
const qualityScoreV2SQL = "(0.6*q.urltest_p50_ms+0.4*q.urltest_p95_ms+0.25*q.ping_p50_ms)"

type preferredCandidateV2 struct {
	IP            string     `json:"ip"`
	Paired        int        `json:"paired"`
	Latency       float64    `json:"latency_score_ms"`
	Evidence      string     `json:"evidence"`
	Download      string     `json:"download,omitempty"`
	DownloadTrial string     `json:"download_trial,omitempty"`
	DownloadAt    *time.Time `json:"download_measured_at,omitempty"`
}

const (
	evidenceHealthy      = "healthy"
	evidenceRecheck      = "recent_failure_recheck"
	evidenceFailed       = "repeated_failure"
	evidenceInsufficient = "insufficient_pairs"
	evidenceUnavailable  = "unverified_or_offline"
)

func (c *preferredCandidateV2) classify(eligible bool, failures int) {
	switch {
	case !eligible:
		c.Evidence = evidenceUnavailable
	case failures >= 2:
		c.Evidence = evidenceFailed
	case failures == 1:
		c.Evidence = evidenceRecheck
	case c.Paired < 4:
		c.Evidence = evidenceInsufficient
	default:
		c.Evidence = evidenceHealthy
	}
}

func (c preferredCandidateV2) betterThan(other preferredCandidateV2) bool {
	if c.Evidence != evidenceHealthy {
		return false
	}
	if other.IP == "" {
		return true
	}
	if c.Paired != other.Paired {
		return c.Paired > other.Paired
	}
	if c.Latency != other.Latency {
		return c.Latency < other.Latency
	}
	return c.IP < other.IP
}

func choicesV2(countries map[string]string, candidates map[string]map[string]preferredCandidateV2) map[string]map[string]preferredCandidateV2 {
	choices := make(map[string]map[string]preferredCandidateV2)
	for ip, group := range candidates {
		code := countries[ip]
		if choices[code] == nil {
			choices[code] = make(map[string]preferredCandidateV2)
		}
		for carrier, candidate := range group {
			if candidate.betterThan(choices[code][carrier]) {
				choices[code][carrier] = candidate
			}
		}
	}
	// First find the latency/reliability leader. Then only let a fair
	// comparison overrule it: unknown/old/unrelated speed is not zero.
	for ip, group := range candidates {
		code := countries[ip]
		for carrier, candidate := range group {
			best := choices[code][carrier]
			if candidate.Evidence == evidenceHealthy && candidate.Paired == best.Paired &&
				candidate.DownloadTrial != "" && candidate.DownloadTrial == best.DownloadTrial &&
				candidate.Download == downloadPass && (best.Download == downloadSlow || best.Download == downloadIncomplete) &&
				candidate.Latency <= 1.15*best.Latency {
				choices[code][carrier] = candidate
			}
		}
	}
	return choices
}
