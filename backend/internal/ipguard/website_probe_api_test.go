package ipguard

import (
	"context"
	"encoding/json"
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
CREATE TEMP TABLE cf_targets(id uuid,url text);
CREATE TEMP TABLE cf_results(target_id uuid,ip inet,available boolean);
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
	// Exercise the real targets handler with old and new agent headers. Old
	// settings retain their original shape; capability only appears on opt-in.
	const testToken = "fake-local-website-agent-token-12345678"
	if _, err := db.Exec(ctx, `ALTER TABLE latency_probes
 ADD COLUMN token_hash bytea, ADD COLUMN token_encrypted bytea, ADD COLUMN timeout_ms int DEFAULT 1000,
 ADD COLUMN interface_name text DEFAULT 'test', ADD COLUMN mode text DEFAULT 'icmp', ADD COLUMN tcp_port int DEFAULT 443;
 CREATE TEMP TABLE shared_node_ip_pool(ip inet, available boolean);
 CREATE TEMP TABLE available_node_ip_pool(ip inet);
 CREATE TEMP TABLE cf_ip_pool(ip inet, available boolean)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE latency_probes SET token_hash=$1 WHERE id='00000000-0000-0000-0000-000000000001'`, probeTokenHash(testToken)); err != nil {
		t.Fatal(err)
	}
	for _, upgraded := range []bool{false, true} {
		features := "tcp-ping-v1,website-https-v1"
		if upgraded {
			features += "," + websiteprobe.DiagnosticsFeature
		}
		r := httptest.NewRequest(http.MethodGet, "/probe-agent/targets", nil)
		r.Header.Set("Authorization", "Bearer "+testToken)
		r.Header.Set("X-Probe-Features", features)
		w := httptest.NewRecorder()
		a.probeAgentTargets(w, r)
		var got struct {
			Website map[string]any `json:"website"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Website == nil {
			t.Fatalf("targets: %d %s", w.Code, w.Body.String())
		}
		v, has := got.Website["diagnostics_v1"]
		if has != upgraded || (has && v != true) {
			t.Fatalf("incorrect negotiation: upgraded=%v; feature=%v", upgraded, v)
		}
	}
	task, err := a.websiteProbeTask(ctx)
	if err != nil || task == nil || len(task.IPs) != 2 || task.ExpectedText != "<title>利姆萨·罗敏萨</title>" {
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
	// Use an isolated, already-open window so tests never share the process timer.
	diagnostics := &websiteDiagnosticLog{window: &websiteDiagnosticSummary{}}
	report := websiteprobe.Result{IP: "1.1.1.1", URL: task.URL, DelayMS: 20, ErrorKind: "certificate", CheckedAt: time.Now().UTC()}
	request := httptest.NewRequest("POST", "/probe-agent/results", nil)
	response := httptest.NewRecorder()
	a.reportWebsiteProbeResults(response, request, "00000000-0000-0000-0000-000000000001", []websiteprobe.Result{report}, diagnostics)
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
	// The legacy report above has no diagnostic. A repeat with a sidecar,
	// a stripped/malformed sidecar and a duplicate all retain the original
	// acknowledgement/DB and DNS semantics. Here "accepted" is not "inserted".
	for _, header := range []string{`[{"phase":"tls_handshake","ms":4,"x509":"hostname_mismatch"}]`, `not-json`} {
		request.Header.Set(websiteprobe.DiagnosticsHeader, header)
		response = httptest.NewRecorder()
		a.reportWebsiteProbeResults(response, request, "00000000-0000-0000-0000-000000000001", []websiteprobe.Result{report}, diagnostics)
		if response.Code != 200 || strings.TrimSpace(response.Body.String()) != `{"saved":1}` {
			t.Fatalf("metadata changed ack: %d %s", response.Code, response.Body.String())
		}
	}
	var stored int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM website_probe_results WHERE error_kind='certificate'`).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("diagnostics changed stored rows: %d %v", stored, err)
	}
	after, err := a.checkDNSWebsite(ctx, c, items)
	if err != nil || after.All != summary.All || after.HKJPSG != summary.HKJPSG || items[0].State != "failed" {
		t.Fatalf("diagnostics changed DNS decision: %+v %v", after, err)
	}
	report.IP = "8.8.8.8"
	response = httptest.NewRecorder()
	a.reportWebsiteProbeResults(response, request, "00000000-0000-0000-0000-000000000001", []websiteprobe.Result{report}, diagnostics)
	if response.Code != 422 {
		t.Fatalf("blacklisted report accepted: %d", response.Code)
	}
	// Concurrent reports share one durable transaction. A cancelled report
	// must neither be stored nor cancel its peers.
	cancelled, stop := context.WithCancel(ctx)
	stop()
	var writes []websiteWrite
	for i, ip := range []string{"1.0.0.1", "1.1.1.1", "1.2.3.1"} {
		report.IP, report.ErrorKind = ip, "timeout"
		report.CheckedAt = time.Now().Add(time.Second)
		body, err := json.Marshal([]websiteprobe.Result{report})
		if err != nil {
			t.Fatal(err)
		}
		requestCtx := ctx
		if i == 1 {
			requestCtx = cancelled
		}
		writes = append(writes, websiteWrite{requestCtx, "00000000-0000-0000-0000-000000000001", string(body), make(chan error, 1)})
	}
	a.flushWebsiteReports(append([]websiteWrite(nil), writes...))
	for _, write := range writes {
		if err := <-write.done; err != write.ctx.Err() {
			t.Fatal(err)
		}
	}
	var transactions int
	if err := db.QueryRow(ctx, `SELECT count(*),count(DISTINCT xmin::text) FROM website_probe_results WHERE error_kind='timeout'`).Scan(&stored, &transactions); err != nil || stored != 2 || transactions != 1 {
		t.Fatalf("stored=%d transactions=%d err=%v", stored, transactions, err)
	}
	// Rejected reports cannot appear in this accepted-failures window.
	diagnostics.mu.Lock()
	defer diagnostics.mu.Unlock()
	s := diagnostics.window
	if s == nil || s.Failures != 3 || s.X509["unknown"] != 2 || s.X509["hostname_mismatch"] != 1 || s.Phases["certificate/tls_handshake"].SumMS != 4 {
		t.Fatalf("unexpected diagnostic summary: %+v", s)
	}
}
