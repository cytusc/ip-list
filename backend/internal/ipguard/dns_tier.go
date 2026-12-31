package ipguard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"time"
)

func dnsAdmitHuaweiRoutes(ctx context.Context, candidates []dnsCandidate) error {
	var targets []string
	for index := range candidates {
		item := &candidates[index]
		item.Line = ""
		if dnsIndependentWebsiteCandidate(*item) {
			item.Line = "default_view"
			continue
		}
		if ip, err := netip.ParseAddr(item.IP); err == nil && ip.Is4() && item.needsDNSMeasurements() {
			targets = append(targets, item.IP)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	var routes map[string]struct {
		Tier string `json:"tier"`
		Line string `json:"line"`
	}
	err := dnsControlQuery(ctx, "/internal/dns-routes", targets, &routes)
	for index := range candidates {
		item := &candidates[index]
		if dnsIndependentWebsiteCandidate(*item) {
			continue
		}
		if !item.needsDNSMeasurements() {
			continue
		}
		route := routes[item.IP]
		if err == nil && (route.Tier == "t1" && route.Line == "default_view" || route.Tier == "t2" && (route.Line == "Dianxin" || route.Line == "Liantong")) {
			item.Line = route.Line
		} else {
			item.State, item.Reason = "pending", "缺少近期 T1 或运营商 T2 达标结果，保留原解析"
		}
	}
	return err
}

func dnsAdmitT1(ctx context.Context, candidates []dnsCandidate) error {
	var targets []string
	for _, item := range candidates {
		if ip, err := netip.ParseAddr(item.IP); err == nil && ip.Is4() && item.State == "healthy" && !dnsIndependentWebsiteCandidate(item) {
			targets = append(targets, item.IP)
		}
	}
	eligible := map[string]bool{}
	var err error
	if len(targets) != 0 {
		eligible, err = dnsFetchT1(ctx, targets)
	}
	websiteT1 := false
	var websites []string
	for _, item := range candidates {
		if dnsWebsiteTierCandidate(item) && !dnsIndependentWebsiteCandidate(item) {
			websites = append(websites, item.IP)
			websiteT1 = websiteT1 || eligible[item.IP]
		}
	}
	var fallback map[string]dnsURLLatency
	if err == nil && !websiteT1 && len(websites) != 0 {
		err = dnsControlQuery(ctx, "/internal/dns-url-latency", websites, &fallback)
	}
	useTelecom := false
	for _, sample := range fallback {
		useTelecom = useTelecom || dnsValidProbeDelay(sample.Telecom)
	}
	for index := range candidates {
		item := &candidates[index]
		if dnsIndependentWebsiteCandidate(*item) {
			continue
		}
		if err == nil && !websiteT1 && dnsWebsiteTierCandidate(*item) {
			sample := fallback[item.IP]
			delay, source := sample.Unicom, "家里云联通"
			if useTelecom {
				delay, source = sample.Telecom, "本机电信"
			}
			if dnsValidProbeDelay(delay) {
				item.Delay = *delay
				item.Reason = fmt.Sprintf("网站暂无合格 T1，使用%s近期延迟 %.1f ms", source, *delay)
				continue
			}
		}
		if item.State == "healthy" && !eligible[item.IP] {
			item.State = "pending"
			item.Reason = "当前没有可用的 T1 结果（双线达标入选，双线明确失败才移出）"
		}
	}
	return err
}

func dnsIndependentWebsiteCandidate(item dnsCandidate) bool {
	probeID := dnsWebsiteProbeID()
	return probeID != "" && item.websiteProbeID == probeID && item.HTTPSURL != "" &&
		dnsWebsiteTierCandidate(item) && dnsValidProbeDelay(&item.Delay)
}

func dnsWebsiteTierCandidate(item dnsCandidate) bool {
	country := dnsCountry(item.Country)
	return item.Pool == "cf" && item.State == "healthy" && item.HTTPSState == "healthy" && (country == "hk" || country == "jp" || country == "sg")
}

type dnsURLLatency struct {
	Telecom *float64 `json:"telecom_ms"`
	Unicom  *float64 `json:"unicom_ms"`
}

func dnsValidProbeDelay(delay *float64) bool {
	return delay != nil && *delay >= 0 && !math.IsNaN(*delay) && !math.IsInf(*delay, 0)
}

func dnsFetchT1(ctx context.Context, ips []string) (map[string]bool, error) {
	var allowed []string
	if err := dnsControlQuery(ctx, "/internal/dns-t1", ips, &allowed); err != nil {
		return nil, err
	}
	result := make(map[string]bool, len(allowed))
	for _, ip := range allowed {
		result[ip] = true
	}
	return result, nil
}

func dnsControlQuery(ctx context.Context, path string, ips []string, result any) error {
	addr := os.Getenv("CONTROL_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8088"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	body, err := json.Marshal(ips)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+port+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Internal-Auth", os.Getenv("CONTROL_INTERNAL_TOKEN"))
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("DNS 探针查询 %s 返回 HTTP %d", path, response.StatusCode)
	}
	return json.NewDecoder(response.Body).Decode(result)
}
