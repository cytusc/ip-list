package ipguard

import (
	"context"
	"slices"
	"testing"
)

func TestNodeScanTargetsWithoutPing(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `INSERT INTO asns(asn_number,region_countries) VALUES(64512,ARRAY['HK']);
 INSERT INTO asn_prefixes(asn_id,prefix,country)
 SELECT id,'192.0.2.0/30'::cidr,'HK' FROM asns UNION ALL
 SELECT id,'192.0.2.0/31'::cidr,'HK' FROM asns UNION ALL
 SELECT id,'198.51.100.0/30'::cidr,'JP' FROM asns;
 INSERT INTO ip_blacklist(ip) VALUES('192.0.2.2')`); err != nil {
		t.Fatal(err)
	}
	job := scanJob{CIDRs: []string{"192.0.2.0/29", "198.51.100.0/30"}}
	check := func(want int, checked ...string) {
		t.Helper()
		total, targets, err := a.nodeScanTargets(ctx, job, checked)
		if err != nil {
			t.Fatal(err)
		}
		ips := slices.Collect(targets)
		if total != want || len(ips) != want {
			t.Fatalf("total=%d targets=%v want=%d", total, ips, want)
		}
		for _, ip := range ips {
			if ip.String() == "192.0.2.2" || !ip.Is4() {
				t.Fatalf("unsafe target %s", ip)
			}
		}
	}
	check(3)
	check(2, "192.0.2.1")
	job.Input.Country = "JP"
	check(0)
	job.Input.Country = "HK"
	job.CIDRs = []string{"192.0.2.0/31"}
	check(2)
	job.Input.ASNID = "00000000-0000-4000-8000-000000000001"
	check(0)
	job.Input.ASNID = ""
	if _, err := a.db.Exec(ctx, `UPDATE asns SET region_countries='{}'`); err != nil {
		t.Fatal(err)
	}
	check(0)
}
