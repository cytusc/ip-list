package ipguard

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"ipguard/backend/internal/websiteprobe"
)

func TestInternalWebsiteProbeRoutesRequireToken(t *testing.T) {
	handler := (&app{}).InternalHandler()
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/probe-agent/targets"},
		{http.MethodPost, "/probe-agent/results"},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(endpoint.method, endpoint.path, nil))
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s: expected token authentication, got %d", endpoint.method, endpoint.path, response.Code)
		}
	}
}

func TestWebsiteProbeTaskResultsAndDNSAdmission(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires TEST_DATABASE_URL")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(config.ConnConfig.Database, "_test") {
		t.Fatal("requires a test database")
	}
	config.MaxConns = 1
	ctx := context.Background()
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(ctx, `CREATE TEMP TABLE latency_probes(id uuid PRIMARY KEY,region text,enabled boolean,last_seen timestamptz,heartbeat_at timestamptz,interval_seconds int,concurrency int DEFAULT 32);
CREATE TEMP TABLE website_probe_results(probe_id uuid,ip inet,target_url text,success boolean,delay_ms float8,http_status int,error_kind text,checked_at timestamptz,PRIMARY KEY(probe_id,target_url,ip,checked_at));
CREATE TEMP TABLE ip_blacklist(ip inet);
CREATE TEMP TABLE available_ip_snapshot(ip inet);
CREATE TEMP TABLE dns_settings(id boolean,config jsonb,report jsonb);
INSERT INTO dns_settings VALUES(true,'{"website_enabled":true,"website_url":"https://status.icu.im/","domain":"reiiv.com"}',
'{"records":[{"name":"url.reiiv.com","type":"A","current":["1.0.0.1"],"desired":[]}]}');
INSERT INTO available_ip_snapshot VALUES('1.1.1.1'),('8.8.8.8');
INSERT INTO ip_blacklist VALUES('8.8.8.8');
INSERT INTO latency_probes(id,region,enabled,last_seen,heartbeat_at,interval_seconds) VALUES('00000000-0000-0000-0000-000000000001','guangzhou',true,now(),now(),20),
('00000000-0000-0000-0000-000000000002','shanghai',true,now(),now(),20);
INSERT INTO website_probe_results SELECT id,'1.1.1.1','https://status.icu.im/',true,20,200,'',now()-make_interval(secs=>offset_seconds)
FROM latency_probes CROSS JOIN (VALUES (680),(300)) offsets(offset_seconds);`)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{db: db}
	task, err := a.websiteProbeTask(ctx)
	if err != nil || task == nil || len(task.IPs) != 2 {
		t.Fatalf("task=%+v err=%v", task, err)
	}
	if task.IPs[0] != "1.0.0.1" || task.IPs[1] != "1.1.1.1" {
		t.Fatalf("unexpected targets: %v", task.IPs)
	}
	// Forty-two sequential targets allow 408 seconds per sweep.
	if _, err := db.Exec(ctx, `UPDATE latency_probes SET concurrency=1;
INSERT INTO available_ip_snapshot SELECT inet '1.2.3.0'+i FROM generate_series(1,40) i`); err != nil {
		t.Fatal(err)
	}
	c := dnsTestConfig()
	c.WebsiteEnabled, c.WebsiteURL = true, task.URL
	items := []dnsCandidate{{IP: "1.1.1.1", Country: "HK", Pool: "cf", State: "healthy"}, {IP: "1.0.0.1", Country: "JP", Pool: "cf", State: "healthy"}, {IP: "8.8.8.8", Country: "US", Pool: "cf", State: "healthy"}, {IP: "1.1.1.1", Country: "HK", State: "healthy"}}
	summary, err := a.checkDNSWebsite(ctx, c, items)
	if err != nil {
		t.Fatal(err)
	}
	if items[0].HTTPSState != "healthy" || items[1].State != "unknown" || items[2].State != "failed" {
		t.Fatalf("admission: %+v", items)
	}
	if summary.All != (websiteVerdictCounts{Total: 3, Healthy: 1, Insufficient: 1, Blacklisted: 1}) ||
		summary.HKJPSG != (websiteVerdictCounts{Total: 2, Healthy: 1, Insufficient: 1}) || items[3].HTTPSState != "" {
		t.Fatalf("website-only denominator or regional subset changed: %+v", summary)
	}
	report := websiteprobe.Result{IP: "1.1.1.1", URL: task.URL, DelayMS: 20, ErrorKind: "certificate", CheckedAt: time.Now().UTC()}
	request := httptest.NewRequest("POST", "/probe-agent/results", nil)
	response := httptest.NewRecorder()
	a.reportWebsiteProbeResults(response, request, "00000000-0000-0000-0000-000000000001", []websiteprobe.Result{report})
	if response.Code != 200 {
		t.Fatalf("report: %d %s", response.Code, response.Body.String())
	}
	summary, err = a.checkDNSWebsite(ctx, c, items)
	if err != nil {
		t.Fatal(err)
	}
	if items[0].State != "failed" {
		t.Fatalf("certificate did not reject IP: %+v", items[0])
	}
	if summary.All.CertificateOnly != 1 || summary.HKJPSG.CertificateOnly != 1 || summary.All.Healthy != 0 {
		t.Fatalf("certificate not captured in evaluation summary: %+v", summary)
	}
	report.IP = "8.8.8.8"
	response = httptest.NewRecorder()
	a.reportWebsiteProbeResults(response, request, "00000000-0000-0000-0000-000000000001", []websiteprobe.Result{report})
	if response.Code != 422 {
		t.Fatalf("blacklisted report accepted: %d", response.Code)
	}
}
