package ipguard

import (
	"context"
	"strings"
	"testing"
)

func TestDNSSpeedPassed(t *testing.T) {
	for _, tc := range []struct {
		country string
		speed   float64
		want    bool
	}{
		{"SG", 2.99, false},
		{"SG", 3, true},
		{"sg", 4.99, true},
		{"HK", 4.99, false},
		{"HK", 5, true},
		{"JP", 5, true},
		{"", 4.99, false},
		{"", 10, true},
	} {
		if got := dnsSpeedPassed(tc.country, tc.speed); got != tc.want {
			t.Errorf("dnsSpeedPassed(%q, %v) = %v, want %v", tc.country, tc.speed, got, tc.want)
		}
	}
}

func TestDNSSingaporeSpeedThreshold(t *testing.T) {
	a := dnsEfficiencyApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `UPDATE available_ip_speed_tests SET speed_mib_s=3`); err != nil {
		t.Fatal(err)
	}
	items := []dnsCandidate{
		{IP: "1.1.1.1", Country: "SG", State: "healthy"},
		{IP: "8.8.8.8", Country: "HK", State: "healthy"},
	}
	if err := a.filterDNSSlowIPs(ctx, items); err != nil {
		t.Fatal(err)
	}
	if items[0].State != "healthy" || items[1].State != "pending" || !strings.Contains(items[1].Reason, "≥5 MiB/s") {
		t.Fatalf("country thresholds not applied: %+v", items)
	}
	if _, err := a.db.Exec(ctx, `UPDATE available_ip_speed_tests SET speed_mib_s=2.99`); err != nil {
		t.Fatal(err)
	}
	if err := a.filterDNSSlowIPs(ctx, items); err != nil {
		t.Fatal(err)
	}
	if items[0].State != "pending" || !strings.Contains(items[0].Reason, "≥3 MiB/s") {
		t.Fatalf("Singapore speed below threshold admitted: %+v", items[0])
	}
}

func TestDNSSingaporeSpeedRetryThreshold(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip,country) VALUES
 ('1.1.1.1','SG'),('8.8.8.8','HK'),('9.9.9.9','SG');
 INSERT INTO available_ip_speed_tests(ip,duration_ms,speed_mib_s,checked_at,success) VALUES
 ('1.1.1.1',1000,3,now()-interval '20 minutes',true),
 ('8.8.8.8',1000,3,now()-interval '20 minutes',true),
 ('9.9.9.9',1000,2.99,now()-interval '20 minutes',true)`); err != nil {
		t.Fatal(err)
	}
	installSpeedTestTemplate(t, a)
	a.runAvailableIPSpeedRound(ctx, syntheticSpeedFailure)
	rows, err := a.db.Query(ctx, `SELECT host(ip),success FROM available_ip_speed_tests`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ip string
		var success bool
		if err := rows.Scan(&ip, &success); err != nil {
			t.Fatal(err)
		}
		if success != (ip == "1.1.1.1") {
			t.Fatalf("unexpected retry: ip=%s success=%v", ip, success)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
