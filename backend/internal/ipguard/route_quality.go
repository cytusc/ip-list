package ipguard

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"slices"
	"time"
)

type QualityPair struct {
	Ping  float64 `json:"ping_ms"`
	Delay int     `json:"urltest_ms"`
}

type QualityMeasurements struct {
	Pairs    []QualityPair    `json:"pairs"`
	Speeds   []float64        `json:"speeds"`
	Failures *QualityFailures `json:"failures,omitempty"`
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
	if len(measurements.Pairs) != 5 {
		return result, false
	}
	var pings, delays, gaps, speeds []float64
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
		return result, len(measurements.Speeds) == 0
	}
	if len(measurements.Speeds) != 3 {
		return result, false
	}
	for _, speed := range measurements.Speeds {
		if speed < 0 || math.IsNaN(speed) || math.IsInf(speed, 0) {
			return result, false
		}
		if speed > 0 {
			speeds = append(speeds, speed)
		}
	}
	result.Downloads = len(speeds)
	if len(speeds) > 0 {
		result.Speed = median(speeds)
	}
	result.Ping50, result.URL50, result.Gap50 = median(pings), median(delays), median(gaps)
	result.Ping95, result.URL95, result.Gap95 = slices.Max(pings), slices.Max(delays), slices.Max(gaps)
	return result, true
}

func validQualityEntry(ip netip.Addr) bool {
	return ip.Is4() && ip.IsGlobalUnicast() && !ip.IsPrivate()
}

func MeasureEntryQuality(ip netip.Addr, raw, iface, target string, ping func() (float64, bool, error)) (*QualityMeasurements, error) {
	if !validQualityEntry(ip) {
		return nil, errors.New("建档需要公网 IPv4 入口")
	}
	measurements := QualityMeasurements{Pairs: make([]QualityPair, 5), Failures: &QualityFailures{}}
	factory, err := NewURLTestProbe(raw, iface)
	if err != nil {
		measurements.Failures.Probe = len(measurements.Pairs)
		return &measurements, nil
	}
	paired := 0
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
		proxy, err := factory(ip)
		if err != nil {
			measurements.Failures.Probe++
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		urlMS, err := MeasureProxyURLTest(ctx, proxy, target)
		cancel()
		proxy.Close()
		if err == nil && urlMS > 0 && urlMS <= 60000 {
			pair := &measurements.Pairs[index]
			pair.Ping, pair.Delay = delay, urlMS
			paired++
		} else {
			measurements.Failures.URLTest++
		}
	}
	if paired >= 3 {
		measurements.Speeds = make([]float64, 3)
		for index := range measurements.Speeds {
			proxy, err := factory(ip)
			if err != nil {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			result, err := downloadProxySpeed(ctx, proxy, availableIPSpeedTestURL, availableIPAutomaticSpeedTestBytes)
			cancel()
			proxy.Close()
			if err == nil {
				measurements.Speeds[index] = result.SpeedMiBs
			}
		}
	}
	return &measurements, nil
}
