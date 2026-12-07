package ipguard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"time"
)

func dnsAdmitT1(ctx context.Context, candidates []dnsCandidate) error {
	var targets []string
	for _, item := range candidates {
		if ip, err := netip.ParseAddr(item.IP); err == nil && ip.Is4() && item.Pool != "cf" && item.State == "healthy" {
			targets = append(targets, item.IP)
		}
	}
	eligible := map[string]bool{}
	var err error
	if len(targets) != 0 {
		eligible, err = dnsFetchT1(ctx, targets)
	}
	for index := range candidates {
		item := &candidates[index]
		if item.Pool != "cf" && item.State == "healthy" && !eligible[item.IP] {
			item.State = "pending"
			item.Reason = "缺少家里云联通和本机电信同时达标的近期 T1 结果"
		}
	}
	return err
}

func dnsFetchT1(ctx context.Context, ips []string) (map[string]bool, error) {
	addr := os.Getenv("CONTROL_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8088"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(ips)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+port+"/internal/dns-t1", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Internal-Auth", os.Getenv("CONTROL_INTERNAL_TOKEN"))
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("T1 查询返回 HTTP %d", response.StatusCode)
	}
	var allowed []string
	if err = json.NewDecoder(response.Body).Decode(&allowed); err != nil {
		return nil, err
	}
	result := make(map[string]bool, len(allowed))
	for _, ip := range allowed {
		result[ip] = true
	}
	return result, nil
}
