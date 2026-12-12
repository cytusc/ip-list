package ipguard

import (
	"context"
	"ipguard/backend/internal/websiteprobe"
	"testing"
)

func TestWebsitePoolWithoutProxySnapshot(t *testing.T) {
	app := paginationApp(t)
	ctx := context.Background()
	_, err := app.db.Exec(ctx, `INSERT INTO cf_targets(name,url) VALUES ('site','https://site.example/'),('other','https://other.example/');
 INSERT INTO cf_ip_pool(ip,available,delay_ms,http_status,checked_at)
 SELECT ip::inet,true,10,200,now() FROM unnest(ARRAY['1.1.1.1','8.8.8.8','9.9.9.9']) ip;
 INSERT INTO cf_results(target_id,ip,available,delay_ms,http_status,checked_at)
 SELECT t.id,p.ip,true,10,200,now() FROM cf_ip_pool p JOIN cf_targets t ON (t.name='other')=(p.ip='9.9.9.9');
 INSERT INTO ip_blacklist(ip) VALUES ('8.8.8.8')`)
	if err != nil {
		t.Fatal(err)
	}
	config := dnsTestConfig()
	config.WebsiteEnabled, config.WebsiteURL = true, "https://site.example/"
	candidates, _, err := app.dnsCandidates(ctx, config)
	if err != nil || len(candidates) != 1 || candidates[0].IP != "1.1.1.1" || candidates[0].Pool != "cf" {
		t.Fatalf("candidates=%+v err=%v", candidates, err)
	}
	ips, err := app.websiteProbeIPs(ctx, config.WebsiteURL)
	if err != nil || len(ips) != 1 || ips[0] != "1.1.1.1" {
		t.Fatalf("targets=%v err=%v", ips, err)
	}
	for _, ip := range []string{"1.1.1.1", "8.8.8.8", "9.9.9.9"} {
		allowed, err := app.websiteProbeResultMembers(ctx, config.WebsiteURL, []websiteprobe.Result{{IP: ip}})
		if err != nil || allowed != (ip == "1.1.1.1") {
			t.Fatalf("ip=%s allowed=%v err=%v", ip, allowed, err)
		}
	}
	config.WebsiteEnabled = false
	candidates, _, err = app.dnsCandidates(ctx, config)
	if err != nil || len(candidates) != 0 {
		t.Fatalf("node candidates=%+v err=%v", candidates, err)
	}
}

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
