package ipguard

import (
	"context"
	"testing"
)

func TestDNSCandidatesUseMatchingCFTarget(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	_, err := a.db.Exec(ctx, `
INSERT INTO available_ip_snapshot(ip) VALUES('192.0.2.10'),('192.0.2.11'),('192.0.2.12');
INSERT INTO cf_targets(name,url) VALUES
 ('site','https://site.example/'),
 ('other','https://other.example/');
INSERT INTO cf_results(target_id,ip,available,delay_ms,http_status,checked_at)
SELECT t.id,v.ip::inet,v.available,10,200,now()
FROM (VALUES
 ('https://site.example/','192.0.2.10',true),
 ('https://other.example/','192.0.2.11',true),
 ('https://site.example/','192.0.2.12',false)
) v(url,ip,available)
JOIN cf_targets t ON t.url=v.url;`)
	if err != nil {
		t.Fatal(err)
	}

	c := dnsTestConfig()
	c.WebsiteEnabled = true
	c.WebsiteURL = "https://site.example/"
	candidates, _, err := a.dnsPoolCandidates(ctx, c, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 3 {
		t.Fatalf("site target candidates = %#v, want all available IPs", candidates)
	}

	c.WebsiteURL = "https://other.example/"
	candidates, _, err = a.dnsPoolCandidates(ctx, c, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 3 {
		t.Fatalf("other target candidates = %#v, want all available IPs", candidates)
	}
	if _, err := a.db.Exec(ctx, `INSERT INTO cf_ip_pool(ip,available,delay_ms,http_status,checked_at) VALUES('192.0.2.13',true,10,200,now())`); err != nil {
		t.Fatal(err)
	}
	c.WebsiteURL = "https://unscanned.example/"
	candidates, _, err = a.dnsPoolCandidates(ctx, c, true)
	if err != nil || len(candidates) != 3 {
		t.Fatalf("unscanned URL lost available candidates: %+v err=%v", candidates, err)
	}
}

func TestDNSWebsiteTargetName(t *testing.T) {
	if got := cfTargetName("https://Sub.Bycn.de/path?q=1"); got != "Sub.Bycn.de" {
		t.Fatalf("target name = %q", got)
	}
	if got := cfTargetName(""); got != "website" {
		t.Fatalf("empty target name = %q", got)
	}
}
