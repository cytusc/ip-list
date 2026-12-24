package ipguard

type websiteVerdict uint8

const (
	websiteInsufficient websiteVerdict = iota
	websiteHealthy
	websiteCertificateOnly
	websiteSustainedOnly
	websiteBoth
	websiteBlacklisted
)

func (v websiteVerdict) state() string {
	switch v {
	case websiteHealthy:
		return "healthy"
	case websiteCertificateOnly, websiteSustainedOnly, websiteBoth, websiteBlacklisted:
		return "failed"
	default:
		return "unknown"
	}
}

// A certificate failure or a controlled sustained HTTPS failure is explicit
// evidence that a published address is unusable; missing or transient samples
// are never treated as explicit failure evidence.
func websiteExplicitFailure(v websiteVerdict) bool {
	return v == websiteCertificateOnly || v == websiteBoth || v == websiteSustainedOnly || v == websiteBlacklisted
}

// One candidate, one counter. Sustained is the existing >=5m failure
// corroborated by the probe's control. Both can be observed on one or more
// probes. Blacklist is a separate policy exclusion, not a failed HTTPS probe.
type websiteVerdictCounts struct {
	Total           int `json:"total"`
	Healthy         int `json:"healthy"`
	Insufficient    int `json:"insufficient"`
	CertificateOnly int `json:"certificate_only"`
	SustainedOnly   int `json:"sustained_only"`
	Both            int `json:"certificate_and_sustained"`
	Blacklisted     int `json:"blacklisted"`
}

func (s *websiteVerdictCounts) add(v websiteVerdict) {
	s.Total++
	switch v {
	case websiteHealthy:
		s.Healthy++
	case websiteCertificateOnly:
		s.CertificateOnly++
	case websiteSustainedOnly:
		s.SustainedOnly++
	case websiteBoth:
		s.Both++
	case websiteBlacklisted:
		s.Blacklisted++
	case websiteInsufficient:
		s.Insufficient++
	}
}

// Pre-publication website evidence, NOT the DNS records ultimately selected.
// HKJPSG is a subset of All (including existing website records rechecked by
// this run). Fixed fields only: never retain candidate IPs, hostnames or errors.
// A nil summary on a report means the evaluation did not complete, not zero.
type websiteProbeSummary struct {
	All    websiteVerdictCounts `json:"all"`
	HKJPSG websiteVerdictCounts `json:"hk_jp_sg"`
}

func (s *websiteProbeSummary) add(country string, v websiteVerdict) {
	s.All.add(v)
	switch dnsCountry(country) {
	case "hk", "jp", "sg":
		s.HKJPSG.add(v)
	}
}
