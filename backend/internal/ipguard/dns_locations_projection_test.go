package ipguard

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestDNSLocationInterval(t *testing.T) {
	if dnsLocationInterval(0, nil) != 30*time.Second ||
		dnsLocationInterval(1, nil) != 5*time.Second ||
		dnsLocationInterval(0, context.DeadlineExceeded) != 5*time.Second {
		t.Fatal("only an empty successful poll should slow down location checks")
	}
}

// Reference implementation of the former two-query path. Use the real provider
// candidate expansion as an independent oracle for website/ordinary membership.
func legacyPendingDNSLocations(ctx context.Context, a *app, c dnsConfig) ([]string, error) {
	candidates, _, err := a.dnsCandidates(ctx, c)
	if err != nil {
		return nil, err
	}
	ips, websites := []string{}, []string{}
	for _, item := range candidates {
		if item.State != "healthy" {
			continue
		}
		ips = append(ips, item.IP)
		if item.Pool == "cf" {
			websites = append(websites, item.IP)
		}
	}
	rows, err := a.db.Query(ctx, `SELECT host(s.ip) FROM (SELECT DISTINCT unnest($1::text[])::inet AS ip) s
 LEFT JOIN ip_location_overrides o ON o.ip=s.ip
 LEFT JOIN available_ip_snapshot a ON a.ip=s.ip
 LEFT JOIN dns_ip_locations l ON l.ip=s.ip
 WHERE o.ip IS NULL AND COALESCE(a.country,'')='' AND (l.ip IS NULL OR l.policy_version<>$2 OR
 l.checked_at<=now()-CASE WHEN l.country='' THEN interval '5 minutes' ELSE interval '24 hours' END)
 ORDER BY (host(s.ip)=ANY($3::text[])) DESC,l.checked_at NULLS FIRST,s.ip LIMIT 64`, ips, ipLocationPolicyVersion, websites)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := []string{}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return nil, err
		}
		pending = append(pending, ip)
	}
	return pending, rows.Err()
}

func assertPendingDNSLocations(t *testing.T, a *app, website bool, want []string) {
	t.Helper()
	c := dnsTestConfig()
	c.WebsiteEnabled = website
	got, err := a.pendingDNSLocations(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	previous, err := legacyPendingDNSLocations(context.Background(), a, c)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, previous) || !slices.Equal(got, want) {
		t.Fatalf("website=%v: got %v, previous %v, want %v", website, got, previous, want)
	}
}

func TestDNSPendingLocationProjectionPreservesKeysAndPriority(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	assertPendingDNSLocations(t, a, true, nil)
	_, err := a.db.Exec(ctx, `
 INSERT INTO available_ip_snapshot(ip,country) VALUES
 ('192.0.2.1',''),('192.0.2.1/24',''),('192.0.2.2','JP'),('192.0.2.3',''),
 ('192.0.2.4',''),('192.0.2.5',''),('192.0.2.6',''),('192.0.2.7',''),
 ('192.0.2.8',''),('192.0.2.9',''),('192.0.2.10','HK'),('192.0.2.10/24',''),
 ('192.0.2.11',''),('192.0.2.11/24',''),('192.0.2.12/24','SG'),('192.0.2.13/24',''),
 ('2001:db8::1',''),('2001:db8::1/64','');
 INSERT INTO ip_location_overrides(ip,country) VALUES ('192.0.2.3','US');
 INSERT INTO ip_blacklist(ip) VALUES ('192.0.2.4'),('192.0.2.10'),('192.0.2.11'),('192.0.2.13/24');`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.db.Exec(ctx, `INSERT INTO dns_ip_locations(ip,country,checked_at,policy_version) VALUES
 ('192.0.2.5','US',now()-interval '23 hours',$1),('192.0.2.6','',now()-interval '4 minutes',$1),
 ('192.0.2.7','JP',now(),$1::integer-1),('192.0.2.8','',now()-interval '6 minutes',$1),
 ('192.0.2.9','HK',now()-interval '25 hours',$1)`, ipLocationPolicyVersion)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.0.2.1", "192.0.2.11", "192.0.2.12", "192.0.2.9", "192.0.2.8", "192.0.2.7"}
	assertPendingDNSLocations(t, a, true, want)
	assertPendingDNSLocations(t, a, false, want)
}

func TestDNSPendingLocationProjectionLimitAfterOrdering(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	_, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip)
 SELECT '2001:db8::'::inet+i FROM generate_series(1,80) i
 UNION ALL SELECT '198.51.100.0'::inet+i FROM generate_series(1,80) i`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.db.Exec(ctx, `INSERT INTO dns_ip_locations(ip,country,checked_at,policy_version)
 SELECT '198.51.100.0'::inet+i,'',now()-interval '6 minutes',$1 FROM generate_series(1,80) i`, ipLocationPolicyVersion)
	if err != nil {
		t.Fatal(err)
	}
	firstV4 := []string{}
	for i := 1; i <= 64; i++ {
		firstV4 = append(firstV4, fmt.Sprintf("198.51.100.%d", i))
	}
	assertPendingDNSLocations(t, a, true, firstV4)
	assertPendingDNSLocations(t, a, false, firstV4)
}
