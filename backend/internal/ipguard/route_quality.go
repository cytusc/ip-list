package ipguard

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"
)

type QualityPair struct {
	Ping  float64 `json:"ping_ms"`
	Delay int     `json:"urltest_ms"`
}

type QualityMeasurements struct {
	SpeedOnly bool              `json:"speed_only,omitempty"`
	HTTP204   bool              `json:"http_204_verified,omitempty"`
	Attempts  []downloadAttempt `json:"attempts,omitempty"`
	Pairs     []QualityPair     `json:"pairs"`
	Speeds    []float64         `json:"speeds"`
	Failures  *QualityFailures  `json:"failures,omitempty"`
}

type QualityFailures struct {
	Probe   int `json:"probe"`
	NoReply int `json:"no_reply"`
	URLTest int `json:"urltest"`
}

type qualitySummary struct {
	Paired    int     `json:"paired"`
	Ping50    float64 `json:"ping_p50_ms"`
	Ping95    float64 `json:"ping_p95_ms"`
	URL50     float64 `json:"urltest_p50_ms"`
	URL95     float64 `json:"urltest_p95_ms"`
	Gap50     float64 `json:"gap_p50_ms"`
	Gap95     float64 `json:"gap_p95_ms"`
	Downloads int     `json:"downloads"`
	Speed     float64 `json:"speed_mib_s,omitempty"`
}

func median(values []float64) float64 {
	slices.Sort(values)
	return values[(len(values)-1)/2]/2 + values[len(values)/2]/2
}

func (measurements QualityMeasurements) summarize() (qualitySummary, bool) {
	var result qualitySummary
	if !validAttempts(measurements.Attempts) {
		return result, false
	}
	if measurements.SpeedOnly {
		ok := !measurements.HTTP204 && len(measurements.Pairs) == 0 && measurements.Failures == nil && result.summarizeSpeed(measurements.Speeds)
		return result, ok
	}
	if len(measurements.Pairs) != 5 {
		return result, false
	}
	var pings, delays, gaps []float64
	for _, pair := range measurements.Pairs {
		if pair.Ping == 0 && pair.Delay == 0 {
			continue
		}
		if !(pair.Ping > 0 && pair.Ping <= 60000) || pair.Delay <= 0 || pair.Delay > 60000 {
			return result, false
		}
		pings = append(pings, pair.Ping)
		delays = append(delays, float64(pair.Delay))
		gaps = append(gaps, math.Abs(pair.Ping-float64(pair.Delay)))
	}
	result.Paired = len(pings)
	if failures := measurements.Failures; failures != nil {
		if failures.Probe < 0 || failures.Probe > 5 || failures.NoReply < 0 || failures.NoReply > 5 ||
			failures.URLTest < 0 || failures.URLTest > 5 || failures.Probe+failures.NoReply+failures.URLTest+result.Paired != 5 {
			return result, false
		}
	}
	if result.Paired < 3 {
		return result, len(measurements.Speeds) == 0 && len(measurements.Attempts) == 0
	}
	result.Ping50, result.URL50, result.Gap50 = median(pings), median(delays), median(gaps)
	result.Ping95, result.URL95, result.Gap95 = slices.Max(pings), slices.Max(delays), slices.Max(gaps)
	if len(measurements.Speeds) == 0 {
		return result, len(measurements.Attempts) == 0
	}
	// Older probes include download samples in the same report.
	ok := result.summarizeSpeed(measurements.Speeds)
	return result, ok
}

func (result *qualitySummary) summarizeSpeed(values []float64) bool {
	var speeds []float64
	if len(values) != 3 {
		return false
	}
	for _, speed := range values {
		if speed < 0 || math.IsNaN(speed) || math.IsInf(speed, 0) {
			return false
		}
		if speed > 0 {
			speeds = append(speeds, speed)
		}
	}
	result.Downloads = len(speeds)
	if len(speeds) > 0 {
		result.Speed = median(speeds)
	}
	return true
}

func validQualityEntry(ip netip.Addr) bool {
	return ip.Is4() && ip.IsGlobalUnicast() && !ip.IsPrivate()
}

func MeasureEntryQuality(ip netip.Addr, raw, iface, target string, ping func() (float64, bool, error)) (*QualityMeasurements, error) {
	if !validQualityEntry(ip) {
		return nil, errors.New("建档需要公网 IPv4 入口")
	}
	measurements := QualityMeasurements{HTTP204: true, Pairs: make([]QualityPair, 5), Failures: &QualityFailures{}}
	factory, err := NewURLTestProbe(raw, iface)
	if err != nil {
		measurements.Failures.Probe = len(measurements.Pairs)
		return &measurements, nil
	}
	for index := range measurements.Pairs {
		delay, ok, err := ping()
		if err != nil || (ok && !(delay > 0 && delay <= 60000)) {
			measurements.Failures.Probe++
			continue
		}
		if !ok {
			measurements.Failures.NoReply++
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		transport, closeProbe, err := factory(ctx, ip)
		if err != nil {
			cancel()
			measurements.Failures.Probe++
			continue
		}
		urlMS, err := MeasureProxyURLTest(ctx, transport, target)
		closeProbe()
		cancel()
		if err == nil && urlMS > 0 && urlMS <= 60000 {
			pair := &measurements.Pairs[index]
			pair.Ping, pair.Delay = delay, urlMS
		} else {
			measurements.Failures.URLTest++
		}
	}
	return &measurements, nil
}

func MeasureEntrySpeed(ip netip.Addr, raw, iface string) (*QualityMeasurements, error) {
	if !validQualityEntry(ip) {
		return nil, errors.New("补测需要公网 IPv4 入口")
	}
	m := &QualityMeasurements{SpeedOnly: true}
	factory, err := NewURLTestProbe(raw, iface)
	if err != nil {
		m.Speeds = make([]float64, 3)
		m.Attempts = []downloadAttempt{{Reason: "probe"}}
		return m, nil
	}
	m.download(ip, factory)
	return m, nil
}

type downloadAttempt struct {
	Source string `json:"source,omitempty"`
	Status int    `json:"status,omitempty"`
	Bytes  int64  `json:"bytes"`
	Reason string `json:"reason,omitempty"`
}

func validAttempts(attempts []downloadAttempt) bool {
	if len(attempts) > 6 {
		return false
	}
	var total int64
	for _, a := range attempts {
		if a.Source != "cloudflare" && a.Source != "datapacket" && !(a.Source == "" && a.Reason == "probe") {
			return false
		}
		if a.Status != 0 && (a.Status < 100 || a.Status > 599) || a.Bytes < 0 || a.Bytes > availableIPAutomaticSpeedTestBytes {
			return false
		}
		switch a.Reason {
		case "", "http", "probe", "timeout", "network", "short", "cooldown":
		default:
			return false
		}
		total += a.Bytes
	}
	return total <= 3*availableIPAutomaticSpeedTestBytes
}

var entryDownloads struct {
	sync.Mutex
	until [2]time.Time
}

func (m *QualityMeasurements) download(ip netip.Addr, factory URLTestProbeFactory) {
	entryDownloads.Lock()
	defer entryDownloads.Unlock()
	m.sampleDownloads(&entryDownloads.until, func(url string, limit int64) (availableIPSpeedResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		transport, closeProbe, err := factory(ctx, ip)
		if err != nil {
			return availableIPSpeedResult{}, errDownloadProbe
		}
		defer closeProbe()
		return downloadThroughput(ctx, transport, url, limit)
	})
}

var errDownloadProbe = errors.New("download probe")

func retryTime(now time.Time, header string) time.Time {
	until := now.Add(5 * time.Minute)
	if seconds, err := strconv.ParseUint(header, 10, 32); err == nil {
		return now.Add(time.Duration(max(seconds, 1)) * time.Second)
	}
	if at, err := http.ParseTime(header); err == nil && at.After(now) {
		return at
	}
	return until
}

func (m *QualityMeasurements) sampleDownloads(until *[2]time.Time, fetch func(string, int64) (availableIPSpeedResult, error)) {
	m.Speeds = make([]float64, 3)
	for i := range m.Speeds {
		remaining := int64(availableIPAutomaticSpeedTestBytes)
		for j, source := range [...]struct{ name, url string }{{"cloudflare", availableIPSpeedTestURL}, {"datapacket", availableIPSpeedTestFallbackURL}} {
			if time.Now().Before(until[j]) {
				if i == 0 {
					m.Attempts = append(m.Attempts, downloadAttempt{Source: source.name, Reason: "cooldown"})
				}
				continue
			}
			r, err := fetch(source.url, remaining)
			a := downloadAttempt{Source: source.name, Status: r.status, Bytes: r.bytesRead}
			switch {
			case err == nil:
				m.Speeds[i] = r.SpeedMiBs
			case errors.Is(err, errDownloadProbe):
				a.Reason = "probe"
			case r.status == 429:
				a.Reason = "http"
				until[j] = retryTime(time.Now(), r.retryAfter)
			case r.status != 0 && r.status != 200 && r.status != 206:
				a.Reason = "http"
			case errors.Is(err, context.DeadlineExceeded):
				a.Reason = "timeout"
			case r.status != 0 && r.bytesRead < availableIPSpeedTestMinBytes:
				a.Reason = "short"
			default:
				a.Reason = "network"
			}
			m.Attempts = append(m.Attempts, a)
			remaining -= r.bytesRead
			if err == nil || a.Reason == "probe" || remaining < availableIPSpeedTestMinBytes {
				break
			}
		}
	}
}
