package ipguard

import (
	"context"
	"fmt"
	"strings"
)

const dnsMinSpeedMiBs = 5

func dnsSpeedThreshold(country string) float64 {
	if strings.EqualFold(strings.TrimSpace(country), "SG") {
		return 3
	}
	return dnsMinSpeedMiBs
}

func dnsSpeedPassed(country string, speed float64) bool {
	return speed >= dnsSpeedThreshold(country)
}

func (a *app) filterDNSSlowIPs(ctx context.Context, items []dnsCandidate) error {
	ips := make([]string, 0, len(items))
	for _, item := range items {
		if item.Pool != "cf" && item.needsDNSMeasurements() {
			ips = append(ips, item.IP)
		}
	}
	if len(ips) == 0 {
		return nil
	}
	rows, err := a.db.Query(ctx, `SELECT host(ip),speed_mib_s,success
 FROM available_ip_speed_tests WHERE ip=ANY($1::inet[])`, ips)
	if err != nil {
		return err
	}
	type speed struct {
		value   float64
		success bool
	}
	results := map[string]speed{}
	for rows.Next() {
		var ip string
		var value float64
		var success bool
		if err = rows.Scan(&ip, &value, &success); err != nil {
			rows.Close()
			return err
		}
		results[ip] = speed{value, success}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for i := range items {
		item := &items[i]
		if item.Pool == "cf" || !item.needsDNSMeasurements() {
			continue
		}
		result, ok := results[item.IP]
		if !ok || !result.success || result.value <= 0 {
			item.State, item.Reason = "pending", "没有成功的下载测速结果，暂不进入节点 DNS"
			continue
		}
		if !dnsSpeedPassed(item.Country, result.value) {
			item.State = "pending"
			item.Reason = fmt.Sprintf("下载速度未达到节点 DNS 门槛：需 ≥%g MiB/s", dnsSpeedThreshold(item.Country))
		}
	}
	return nil
}

func (a *app) availableIPSpeedStatus(items []availableIP) error {
	for i := range items {
		result := items[i].SpeedTest
		items[i].SpeedPassed = result != nil && result.Success && dnsSpeedPassed(items[i].Country, result.SpeedMiBs)
	}
	return nil
}
