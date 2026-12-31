package ipguard

import (
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/language"
)

type dnsConfig struct {
	WebsiteEnabled bool   `json:"website_enabled"`
	WebsiteURL     string `json:"website_url"`
	Domain         string `json:"domain"`
	Provider       string `json:"provider"`
	Enabled        bool   `json:"enabled"`
	Interval       int    `json:"interval_seconds"`
	TTL            int32  `json:"ttl"`
	MaxIPs         int    `json:"max_ips"`
	Window         int    `json:"window_minutes"`
	MinSuccess     int    `json:"min_success_percent"`
	ProbeID        string `json:"probe_id"`
	Protocol       string `json:"protocol"`
}

// Read legacy (6–50) limits at the new ceiling, without an unsolicited
// database/configuration write. An explicit lower limit still applies.
func (c *dnsConfig) normalizeAnswerLimit() {
	if c.MaxIPs > dnsMaxAnswerIPs && c.MaxIPs <= 50 {
		c.MaxIPs = dnsMaxAnswerIPs
	}
}

func (c *dnsConfig) validate() error {
	c.normalizeAnswerLimit()
	c.WebsiteURL = strings.TrimSpace(c.WebsiteURL)
	if c.WebsiteEnabled || c.WebsiteURL != "" {
		u, err := url.Parse(c.WebsiteURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(c.WebsiteURL) > 2048 {
			return fmt.Errorf("网站优选需填写实际业务的 HTTPS 检测地址，例如 https://api.example.com/，不含账号或片段")
		}
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = strings.ToLower(u.Host)
		if u.Path == "" {
			u.Path = "/"
		}
		c.WebsiteURL = u.String()
	}
	c.Domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(c.Domain), "."))
	if len(c.Domain) > 253 || !regexp.MustCompile(`^([a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`).MatchString(c.Domain) {
		return fmt.Errorf("请输入有效的托管域名，例如 9929.kdns.fr")
	}
	c.Provider = dnsProviderName(c.Provider)
	if c.Provider != "huawei" && c.Provider != "cloudflare" {
		return fmt.Errorf("DNS 服务商只能是 huawei 或 cloudflare")
	}
	if c.Interval < 60 || c.Interval > 86400 || c.TTL < 60 || c.TTL > 86400 || c.MaxIPs < 1 || c.MaxIPs > dnsMaxAnswerIPs || c.Window < 2 || c.Window > 60 || c.MinSuccess < 1 || c.MinSuccess > 100 {
		return fmt.Errorf("更新间隔和 TTL 需为 60–86400 秒，每组 1–5 个 IP，观察窗口 2–60 分钟，成功率 1–100%%")
	}
	if c.ProbeID != "" && validate.Var(c.ProbeID, "uuid") != nil {
		return fmt.Errorf("请选择有效探针")
	}
	if c.Protocol != "" && !regexp.MustCompile(`^(vless|trojan)/(ws|grpc|tcp|xhttp|httpupgrade)$`).MatchString(c.Protocol) {
		return fmt.Errorf("请选择有效协议")
	}
	return nil
}

// Use ISO alpha-2 country/territory codes, including HK/MO/TW. Reject unknown
// or numeric regions rather than accidentally creating arbitrary DNS names.
func dnsCountry(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	region, err := language.ParseRegion(code)
	if err != nil || len(code) != 2 || !region.IsCountry() || region.String() != code {
		return ""
	}
	return strings.ToLower(code)
}

type dnsSample struct {
	At      time.Time
	Success bool
	Delay   float64
}

const dnsContinuousFailureWindow = 5 * time.Minute

// Heartbeats do not prove that the probe's outbound network works. A failed
// target is actionable only if the same probe can still reach another target.
func dnsCorroborateFailure(state string, otherTargetOK bool) string {
	if (state == "failed" || state == "pending") && !otherTargetOK {
		return "unknown"
	}
	return state
}

// Loss counts before latency trimming; continuous failures remain a stronger signal.
func dnsProbeHealth(samples []dnsSample, now time.Time, freshness time.Duration, c dnsConfig) (string, float64) {
	// Two complete sweeps keep the preceding sample available even just before
	// the next report. The latest sample must still be fresh within one sweep.
	cutoff := now.Add(-max(time.Duration(c.Window)*time.Minute, 2*freshness))
	samples = append([]dnsSample(nil), samples...)
	sort.Slice(samples, func(i, j int) bool { return samples[i].At.Before(samples[j].At) })
	valid := make([]dnsSample, 0, len(samples))
	for _, s := range samples {
		if !s.At.Before(cutoff) && !s.At.After(now) {
			valid = append(valid, s)
		}
	}
	if len(valid) < 2 || now.Sub(valid[len(valid)-1].At) > freshness || valid[len(valid)-1].At.Sub(valid[0].At) < time.Minute {
		return "unknown", 0
	}
	latest := valid[len(valid)-1]
	if !latest.Success || latest.Delay < 0 || math.IsNaN(latest.Delay) || math.IsInf(latest.Delay, 0) {
		failureStart := latest.At
		for i := len(samples) - 2; i >= 0; i-- {
			if samples[i].At.After(latest.At) {
				continue
			}
			if (samples[i].Success && samples[i].Delay >= 0 && !math.IsNaN(samples[i].Delay) && !math.IsInf(samples[i].Delay, 0)) || failureStart.Sub(samples[i].At) > freshness {
				break
			}
			failureStart = samples[i].At
		}
		if latest.At.Sub(failureStart) >= dnsContinuousFailureWindow {
			return "failed", 0
		}
	}
	for i := 1; i < len(valid); i++ {
		if valid[i].At.Sub(valid[i-1].At) > freshness {
			return "unknown", 0
		}
	}
	successes := 0
	for _, sample := range valid {
		if sample.Success && sample.Delay >= 0 && !math.IsNaN(sample.Delay) && !math.IsInf(sample.Delay, 0) {
			successes++
		}
	}
	if successes*100 < max(c.MinSuccess, 1)*len(valid) {
		return "pending", 0
	}
	delay, ok := dnsP95Mean(valid)
	if !ok {
		return "unknown", 0
	}
	return "healthy", delay
}

type nodeHealthAttempt struct {
	Protocol    string            `json:"protocol"`
	Certificate *certificateCheck `json:"certificate,omitempty"`
	Error       string            `json:"error,omitempty"`
}

type dnsCandidate struct {
	websiteProbeID  string              // set only by fresh HTTPS validation from the explicitly selected website probe
	explicitFailure bool                // current blacklist or verified TLS failure; never inferred from a missing candidate
	Line            string              `json:"line,omitempty"`
	HealthAttempts  []nodeHealthAttempt `json:"health_attempts,omitempty"`
	HealthControl   bool                `json:"-"`
	HTTPSAttempts   []string            `json:"https_attempts,omitempty"`
	HTTPSState      string              `json:"https_state,omitempty"`
	HTTPSURL        string              `json:"https_url,omitempty"`
	HTTPSReason     string              `json:"https_reason,omitempty"`
	Pool            string              `json:"pool,omitempty"`
	IP              string              `json:"ip"`
	Provider        string              `json:"provider"`
	Country         string              `json:"country"`
	State           string              `json:"state"`
	Reason          string              `json:"reason"`
	Delay           float64             `json:"delay_ms"`
}

const dnsProxyRechecking = "rechecking"

func (item dnsCandidate) needsDNSMeasurements() bool {
	return item.State == "healthy" || item.State == dnsProxyRechecking
}

type dnsPlanRecord struct {
	regionalFallback bool
	latencyOnly      []string // unranked-by-hosting selection for an unrelated fallback destination
	forHK, forJPSG   []string // same eligible fallback source, ranked for the destination policy
	Line             string   `json:"line,omitempty"`
	Name             string   `json:"name"`
	Type             string   `json:"type"`
	Country          string   `json:"country"`
	Current          []string `json:"current"`
	Desired          []string `json:"desired"`
	RetainedIPs      []string `json:"retained_ips,omitempty"` // already published; not newly eligible
	Action           string   `json:"action"`
	Applied          bool     `json:"applied"`
	Reason           string   `json:"reason"`
	ID               string   `json:"-"`
}

func dnsRecordKey(name, kind string) string {
	return strings.ToLower(strings.TrimSuffix(name, ".")) + "/" + kind
}

func dnsDesired(c dnsConfig, candidates []dnsCandidate) map[string]dnsPlanRecord {
	return dnsDesiredForLine(c, candidates, "default_view")
}

func dnsDesiredForLine(c dnsConfig, candidates []dnsCandidate, line string) map[string]dnsPlanRecord {
	result := dnsDesiredGroups(c, candidates)
	sg := dnsRecordKey("sg."+c.Domain, "A")
	if hk := result[dnsRecordKey("hk."+c.Domain, "A")]; line == "default_view" && len(result[sg].Desired) == 0 && len(hk.Desired) != 0 {
		result[sg] = dnsFallbackRecord("sg."+c.Domain, "sg", hk)
	}
	return result
}

func dnsDesiredGroups(c dnsConfig, candidates []dnsCandidate) map[string]dnsPlanRecord {
	groups := map[string][]dnsCandidate{}
	for _, item := range candidates {
		ip, err := netip.ParseAddr(item.IP)
		country := dnsCountry(item.Country)
		if err != nil || !ip.Is4() || !publicMetadataPrefix(netip.PrefixFrom(ip, ip.BitLen())) || country == "" || item.State != "healthy" || item.Delay < 0 || math.IsNaN(item.Delay) || math.IsInf(item.Delay, 0) {
			continue
		}
		kind := "A"
		name := country + "." + c.Domain
		if item.Pool == "cf" {
			if c.WebsiteURL != "" && (item.HTTPSState != "healthy" || item.HTTPSURL != c.WebsiteURL) {
				continue
			}
			if !c.WebsiteEnabled || (country != "hk" && country != "jp" && country != "sg") {
				continue
			}
			name = "url." + c.Domain
		}
		key := dnsRecordKey(name, kind)
		item.Country = country
		groups[key] = append(groups[key], item)
	}
	result := map[string]dnsPlanRecord{}
	for key, items := range groups {
		parts := strings.Split(key, "/")
		r := dnsPlanRecord{Name: parts[0], Type: parts[1], Country: strings.ToUpper(strings.Split(parts[0], ".")[0]), Desired: []string{}, Current: []string{}}
		r.Desired, r.latencyOnly = dnsSelectAnswer(items, c.MaxIPs, r.Country)
		// Only HK and JP are existing sources for regional fallbacks. Do not
		// let a source's brand order leak into another destination's policy.
		if r.Country == "HK" || r.Country == "JP" {
			r.forHK, r.forJPSG = r.Desired, r.Desired
			if len(items) > min(c.MaxIPs, dnsMaxAnswerIPs) {
				if r.Country == "HK" {
					r.forJPSG, _ = dnsSelectAnswer(items, c.MaxIPs, "JP")
				} else {
					r.forHK, _ = dnsSelectAnswer(items, c.MaxIPs, "HK")
				}
			}
		}
		result[key] = r
	}
	return result
}

func dnsFallbackRecord(name, country string, source dnsPlanRecord) dnsPlanRecord {
	values := source.Desired
	switch strings.ToUpper(country) {
	case "HK":
		if len(source.forHK) > 0 {
			values = source.forHK
		}
	case "JP", "SG":
		if len(source.forJPSG) > 0 {
			values = source.forJPSG
		}
	default:
		if len(source.latencyOnly) > 0 {
			values = source.latencyOnly
		}
	}
	return dnsPlanRecord{
		regionalFallback: true,
		Name:             name, Type: "A", Country: strings.ToUpper(country),
		Desired: append([]string{}, values...), Current: []string{}, latencyOnly: source.latencyOnly, forHK: source.forHK, forJPSG: source.forJPSG,
		Reason: fmt.Sprintf("本地区暂无可用 T1 IP，使用 %s T1 IP 兜底", source.Country),
	}
}
