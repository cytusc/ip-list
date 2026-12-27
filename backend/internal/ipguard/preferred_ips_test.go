package ipguard

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublishedNodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes.json")
	if readPublishedNodes(path, "vless") != nil {
		t.Fatal("missing snapshot should be unknown")
	}
	nodes := map[string]map[string]string{}
	for _, code := range []string{"HK", "JP", "SG", "GB", "US"} {
		nodes[code] = map[string]string{"telecom": "1.1.1.1", "unicom": "8.8.8.8"}
	}
	save := func() {
		data, err := json.Marshal(map[string]any{"verified_at": "2026-12-14T08:00:00Z", "nodes": map[string]any{"vless": nodes}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	save()
	if got := readPublishedNodes(path, "vless"); got == nil || got.Nodes["JP"]["unicom"] != "8.8.8.8" || readPublishedNodes(path, "vmess") != nil {
		t.Fatal("incorrect protocol or carrier")
	}
	delete(nodes["JP"], "telecom")
	save()
	if got := readPublishedNodes(path, "vless"); got == nil || len(got.Nodes["JP"]) != 1 {
		t.Fatal("verified single-carrier region should remain visible")
	}
	nodes["JP"]["unknown"] = "1.1.1.1"
	save()
	if readPublishedNodes(path, "vless") != nil {
		t.Fatal("unknown carrier should be rejected")
	}
}

func TestPreferredBlacklistCheck(t *testing.T) {
	app := paginationApp(t)
	t.Setenv("CONTROL_INTERNAL_TOKEN", "test-only")
	t.Setenv("URLTEST_NODES", "")
	if _, err := app.db.Exec(context.Background(), "INSERT INTO ip_blacklist(ip) VALUES('1.1.1.1'),('8.8.8.8')"); err != nil {
		t.Fatal(err)
	}
	handler := app.InternalHandler()
	for _, tc := range []struct {
		query string
		token string
		code  int
	}{
		{"?check_ip=1.1.1.1&check_ip=9.9.9.9&check_ip=1.1.1.1", "test-only", 200},
		{"?check_ip=1.1.1.1", "", 401},
		{"?check_ip=1.1.1.1/16", "test-only", 422},
		{"?" + strings.Repeat("check_ip=1.1.1.1&", 65), "test-only", 422},
		{"?check_ip=", "test-only", 422},
	} {
		req := httptest.NewRequest("GET", "/available-ips/preferred"+tc.query, nil)
		req.Header.Set("X-Internal-Auth", tc.token)
		req.Header.Set("X-Internal-User-ID", "preferred-reader")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.code {
			t.Fatalf("%s: got %d %s", tc.query, w.Code, w.Body.String())
		}
		if w.Code == 200 && strings.TrimSpace(w.Body.String()) != `{"blocked":["1.1.1.1"],"checked":["1.1.1.1","9.9.9.9"]}` {
			t.Fatal(w.Body.String())
		}
	}
}

func TestPreferredRanking(t *testing.T) {
	var choice preferredChoice
	if got := choice.list(); got == nil || len(got) != 0 {
		t.Fatal(got)
	}
	choice.consider("c", 45)
	choice.consider("b", 61)
	choice.consider("a", 45)
	if got := choice.list(); len(got) != 1 || got[0] != "a" {
		t.Fatal(got)
	}
}

func TestPreferredConfigAllowsSingleTelecomProbe(t *testing.T) {
	const telecom = "01234567-89ab-4cde-8123-456789abcdef"
	const other = "11234567-89ab-4cde-8123-456789abcdef"
	t.Setenv("URLTEST_NODES", `{"HK":"vless://example"}`)
	t.Setenv("PING_TIER_PRIMARY_PROBE_ID", "")
	t.Setenv("PING_TIER_SECONDARY_PROBE_ID", telecom)
	cfg, ok := loadPreferredConfig(httptest.NewRecorder(), httptest.NewRequest("GET", "/available-ips/preferred", nil))
	if !ok || cfg.unicom != "" || cfg.telecom != telecom {
		t.Fatalf("single telecom probe should be accepted: %+v %v", cfg, ok)
	}
	t.Setenv("PING_TIER_PRIMARY_PROBE_ID", other)
	if cfg, ok = loadPreferredConfig(httptest.NewRecorder(), httptest.NewRequest("GET", "/available-ips/preferred", nil)); !ok || cfg.unicom != other || cfg.telecom != telecom {
		t.Fatalf("dual probe config should remain accepted: %+v %v", cfg, ok)
	}
	t.Setenv("PING_TIER_SECONDARY_PROBE_ID", "")
	if _, ok = loadPreferredConfig(httptest.NewRecorder(), httptest.NewRequest("GET", "/available-ips/preferred", nil)); ok {
		t.Fatal("missing telecom probe must stay disabled")
	}
	t.Setenv("PING_TIER_SECONDARY_PROBE_ID", telecom)
	t.Setenv("PING_TIER_PRIMARY_PROBE_ID", telecom)
	if _, ok = loadPreferredConfig(httptest.NewRecorder(), httptest.NewRequest("GET", "/available-ips/preferred", nil)); ok {
		t.Fatal("duplicate probe IDs must stay rejected")
	}
}

func vmessFixture(host string) string {
	return "vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"ps":"test","add":"example.org","id":"01234567-89ab-4cde-8123-456789abcdef","net":"ws","tls":"tls","host":"`+host+`","path":"/ws","port":"443"}`))
}

func TestVMessProbe(t *testing.T) {
	if _, err := NewURLTestProbe(vmessFixture(""), ""); err == nil {
		t.Fatal("missing WS host")
	}
	template, err := preferredProbeTemplate(vmessFixture("hk.example.org"), "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := singBoxOutbound(template, netip.MustParseAddr("192.0.2.1"), "")
	if err != nil || out["server"] != "192.0.2.1" || out["server_port"] != 443 ||
		out["tls"].(map[string]any)["server_name"] != "hk.example.org" {
		t.Fatalf("candidate and authority diverged: %v", err)
	}
	raw := "vmess://01234567-89ab-4cde-8123-456789abcdef@original.example:443?type=ws&security=tls&sni=hk.example.org&host=hk.example.org&path=%2Fws&ed=2048&alpn=http%2F1.1&fp=chrome"
	ae, err := preferredProbeTemplate(raw, "")
	if err != nil {
		t.Fatal(err)
	}
	out, err = singBoxOutbound(ae, netip.MustParseAddr("192.0.2.1"), "")
	ws := out["transport"].(map[string]any)
	if err != nil || ws["path"] != "/ws" || ws["max_early_data"] != 2048 || ws["early_data_header_name"] != "Sec-WebSocket-Protocol" {
		t.Fatalf("AEAD compatibility lost: %v", err)
	}
}

func TestPreferredWorkflow(t *testing.T) {
	app := paginationApp(t)
	handler := app.InternalHandler()
	t.Setenv("URLTEST_QUALITY_ENTRY", "")
	t.Setenv("CONTROL_INTERNAL_TOKEN", "test-only")
	t.Setenv("URLTEST_NODES", `{"HK":"hk","GB":"gb","US":"us","SG":"sg"}`)
	ctx := context.Background()
	tokens := []string{strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)}
	for index, name := range []string{"SECONDARY", "PRIMARY", "OTHER"} {
		var id string
		if err := app.db.QueryRow(ctx, `INSERT INTO latency_probes(name,token_hash) VALUES($1,$2) RETURNING id::text`,
			name, probeTokenHash(tokens[index])).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PING_TIER_"+name+"_PROBE_ID", id)
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := app.db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO node_test_samples(name,share_uri)
 SELECT name,'vless://test@'||name||':443?type=grpc&security=tls&sni='||name FROM unnest(ARRAY['hk','gb','us','sg']) name;
 INSERT INTO available_ip_snapshot(ip,country) VALUES ('1.1.1.1','HK'),('1.1.1.2','HK'),('1.1.1.3','GB'),('1.1.1.4','US'),('1.1.1.5','SG');
 INSERT INTO ip_location_overrides(ip,country,region) VALUES ('1.1.1.4','US','CA')`)
	call := func(path, token string, body any, status int) string {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/probe-agent/urltest/"+path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		if strings.HasPrefix(path, "?") {
			req = httptest.NewRequest(http.MethodGet, "/available-ips/preferred"+path, nil)
			req.Header.Set("X-Internal-Auth", "test-only")
			req.Header.Set("X-Internal-User-ID", "tester")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s: got %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	claim := func(token string, count int) URLTestTask {
		t.Helper()
		var task URLTestTask
		if err := json.Unmarshal([]byte(call("claim", token, nil, 200)), &task); err != nil || len(task.Targets) != count {
			t.Fatalf("claimed %d, want %d: %v", len(task.Targets), count, err)
		}
		return task
	}
	call("claim", "invalid", nil, 401)
	claim(tokens[2], 0)
	ct := claim(tokens[0], 5)
	claim(tokens[0], 0)
	cu := claim(tokens[1], 5)
	report := URLTestReport{ct.Batch, []URLTestSample{
		{"1.1.1.1", 43, 63, nil}, {"1.1.1.2", 51, 56, nil}, {"1.1.1.3", 200, 260, nil},
		{"1.1.1.4", 160, 290, nil}, {"1.1.1.5", 80, 121, nil},
	}}
	call("results", tokens[2], report, 403)
	call("results", tokens[1], report, 409)
	call("results", tokens[0], report, 200)
	call("results", tokens[0], report, 409)
	report.Batch = cu.Batch
	report.Samples[1] = URLTestSample{"1.1.1.2", 40, 50, nil}
	report.Samples[3] = URLTestSample{"1.1.1.4", 0, 0, nil}
	call("results", tokens[1], report, 200)
	call("?country=invalid", "", nil, 422)
	call("?protocol=other", "", nil, 422)
	call("?protocol=vmess&protocol=vless", "", nil, 422)
	t.Setenv("URLTEST_VMESS_NODES", `{"HK":"`+vmessFixture("hk.example.org")+`"}`)
	for index, token := range tokens[:2] {
		var task URLTestTask
		if err := json.Unmarshal([]byte(call("claim?protocol=vmess", token, nil, 200)), &task); err != nil || len(task.Targets) != 2 || task.Targets[0].Node != vmessFixture("hk.example.org") {
			t.Fatal("wrong VMess batch")
		}
		vmess := URLTestReport{task.Batch, []URLTestSample{{"1.1.1.1", 50, 251 - index, nil}, {"1.1.1.2", 50, 250, nil}}}
		call("results", token, vmess, 409)
		call("results?protocol=vmess", token, vmess, 200)
	}
	if got := call("?protocol=vmess", "", nil, 200); !strings.Contains(got, `"HK":{"telecom":[],"unicom":[]}`) || strings.Contains(got, "vmess://") {
		t.Fatal(got)
	}
	exec(`UPDATE vmess_urltest_results SET assigned_at=now()-interval '31 minutes'`)
	var reused URLTestTask
	if err := json.Unmarshal([]byte(call("claim?protocol=vmess&quality=entry", tokens[0], nil, 200)), &reused); err != nil || len(reused.Targets) != 0 {
		t.Fatal("repeated VMess measurement", err)
	}
	t.Setenv("URLTEST_VMESS_NODES", `{"HK":"`+vmessFixture("new.example.org")+`"}`)
	if got := call("?protocol=vmess", "", nil, 200); strings.Contains(got, "1.1.1.") {
		t.Fatal(got)
	}
	result := call("?", "", nil, 200)
	if strings.Contains(result, `"all":`) {
		t.Fatal(result)
	}
	for _, expected := range []string{`"HK":{"telecom":[],"unicom":[]}`,
		`"GB":{"telecom":[],"unicom":[]}`,
		`"US":{"telecom":[],"unicom":[]}`, `"SG":{"telecom":[],"unicom":[]}`} {
		if !strings.Contains(result, expected) {
			t.Fatalf("missing %s in %s", expected, result)
		}
	}
	if got := call("?country=fr", "", nil, 200); !strings.Contains(got, `"fallback":true`) || !strings.Contains(got, `"HK"`) || strings.Contains(got, `"GB"`) {
		t.Fatal(got)
	}
	if got := call("?country=SG", "", nil, 200); strings.Contains(got, `"HK"`) {
		t.Fatal(got)
	}
	exec(`UPDATE node_test_samples SET share_uri=share_uri||'&serviceName=new' WHERE name='gb'`)
	if got := call("?country=GB", "", nil, 200); strings.Contains(got, "1.1.1.3") {
		t.Fatal(got)
	}
	changed := claim(tokens[0], 1)
	if changed.Targets[0].IP != "1.1.1.3" || !strings.HasSuffix(changed.Targets[0].Node, "serviceName=new") {
		t.Fatal("wrong replacement template")
	}
	exec(`UPDATE urltest_results SET assigned_at=now()-interval '4 minutes' WHERE country='GB'`)
	stale := URLTestReport{changed.Batch, []URLTestSample{{"1.1.1.3", 200, 260, nil}}}
	call("results", tokens[0], stale, 409)
	stale.Batch = claim(tokens[0], 1).Batch
	call("results", tokens[0], stale, 200)
	exec(`UPDATE urltest_results SET assigned_at=now()-interval '31 minutes' WHERE ip='1.1.1.1'`)
	claim(tokens[0], 0)
	exec(`UPDATE urltest_results SET batch=gen_random_uuid() WHERE ip='1.1.1.1'`)
	claim(tokens[0], 0)
	exec(`UPDATE urltest_results SET measured_at=now()-interval '21 hours' WHERE ip='1.1.1.1'`)
	next := claim(tokens[0], 1)
	call("results", tokens[0], URLTestReport{next.Batch, []URLTestSample{{"1.1.1.1", 0, 0, nil}}}, 200)
	exec(`UPDATE urltest_results SET assigned_at=now()-interval '5 hours',measured_at=now()-interval '5 hours' WHERE ip='1.1.1.1'`)
	claim(tokens[0], 0)
	exec(`UPDATE urltest_results SET measured_at=now()-interval '7 hours' WHERE ip='1.1.1.1'`)
	claim(tokens[0], 1)
	if got := call("?country=HK", "", nil, 200); !strings.Contains(got, `"telecom":[]`) {
		t.Fatal(got)
	}
	exec(`INSERT INTO ip_blacklist(ip) VALUES('1.1.1.1');
 DELETE FROM available_ip_snapshot WHERE ip='1.1.1.2';
 UPDATE urltest_results SET measured_at=now()-interval '25 hours' WHERE country IN ('GB','SG');
 UPDATE node_test_samples SET enabled=false WHERE name='us'`)
	if got := call("?", "", nil, 200); strings.Contains(got, "1.1.1.") {
		t.Fatal(got)
	}
	t.Setenv("URLTEST_NODES", `{"HK":"hk.example.org"}`)
	exec(`UPDATE node_test_samples SET share_uri='vless://01234567-89ab-4cde-8123-456789abcdef@192.0.2.99:443?type=grpc&security=tls&sni=hk.example.org' WHERE name='hk';
 INSERT INTO available_ip_snapshot(ip,country) VALUES ('192.0.2.1','HK')`)
	t.Setenv("URLTEST_QUALITY_ENTRY", "192.0.2.1")
	var legacy URLTestTask
	if err := json.Unmarshal([]byte(call("claim?quality=1", tokens[0], nil, 200)), &legacy); err != nil || len(legacy.Targets) != 1 || legacy.Targets[0].Quality {
		t.Fatal("legacy probe must receive an ordinary task", err)
	}
	call("results", tokens[0], URLTestReport{legacy.Batch, []URLTestSample{{"192.0.2.1", 20, 50, nil}}}, 200)
	exec(`INSERT INTO available_ip_snapshot(ip,country) VALUES ('192.0.2.2','HK'),('192.0.2.3','HK'),('192.0.2.4','HK'),('192.0.2.5','HK')`)
	verifyPreferredPool(t, app)
	if err := json.Unmarshal([]byte(call("claim?quality=entry&speed=only", tokens[0], nil, 200)), &reused); err != nil || len(reused.Targets) != 0 {
		t.Fatal(err, reused)
	}
	var entryTask URLTestTask
	if err := json.Unmarshal([]byte(call("claim?quality=entry", tokens[0], nil, 200)), &entryTask); err != nil || len(entryTask.Targets) != 4 {
		t.Fatal(err, entryTask)
	}
	exec(`DELETE FROM available_ip_snapshot WHERE ip IN ('192.0.2.3','192.0.2.4','192.0.2.5')`)
	if err := json.Unmarshal([]byte(call("claim?quality=entry", tokens[0], nil, 200)), &reused); err != nil || len(reused.Targets) != 0 {
		t.Fatal("reclaimed active lease", err)
	}
	for _, target := range entryTask.Targets {
		if target.Quality != (target.IP == "192.0.2.1") {
			t.Fatal(target.IP)
		}
	}
	measurements := &QualityMeasurements{Pairs: []QualityPair{{20, 50}, {40, 45}, {30, 35}, {25, 40}, {}}, Speeds: []float64{9, 3, 6}}
	batch := URLTestReport{entryTask.Batch, []URLTestSample{{IP: "192.0.2.2", Quality: measurements}}}
	call("results?quality=entry", tokens[0], batch, 409)
	batch.Samples[0].IP = "192.0.2.1"
	batch.Samples = append(batch.Samples, URLTestSample{IP: "192.0.2.6"})
	call("results?quality=entry", tokens[0], batch, 409)
	batch.Samples[1].IP = "192.0.2.2"
	exec(`DELETE FROM available_ip_snapshot WHERE ip='192.0.2.1'`)
	call("results?quality=entry", tokens[0], batch, 409)
	exec(`INSERT INTO available_ip_snapshot(ip,country) VALUES ('192.0.2.1','HK')`)
	call("results", tokens[0], batch, 409)
	exec(`INSERT INTO ip_blacklist(ip) VALUES ('192.0.2.1')`)
	call("results?quality=entry", tokens[0], batch, 409)
	exec(`DELETE FROM ip_blacklist WHERE ip='192.0.2.1'`)
	call("results?quality=entry", tokens[0], batch, 200)
	call("results?quality=entry", tokens[0], batch, 409)
	check := func(online, eligible, fresh, verified bool) {
		t.Helper()
		got := call("?country=HK", "", nil, 200)
		var response struct {
			Quality map[string]map[string]struct {
				qualitySummary
				Online          bool
				Fresh           bool
				ServerCheckedAt *string `json:"server_checked_at"`
				Verified        bool    `json:"http_204_verified"`
				Success         float64 `json:"success_rate"`
			}
		}
		if err := json.Unmarshal([]byte(got), &response); err != nil {
			t.Fatal(err)
		}
		profile := response.Quality["192.0.2.1"]["telecom"]
		if profile.Online != online || profile.Fresh != fresh || profile.Verified != verified ||
			(profile.ServerCheckedAt != nil) != online ||
			profile.Success != 0.8 || profile.Ping95 != 40 || profile.URL95 != 50 || profile.Gap95 != 30 || profile.Ping50 != 27.5 || profile.Speed != 6 ||
			strings.Contains(got, `"telecom":["192.0.2.1"]`) != eligible {
			t.Fatal(got)
		}
	}
	exec(`UPDATE latency_probes SET last_seen=now(); INSERT INTO latency_probe_results(probe_id,ip,success,checked_at) SELECT id,'192.0.2.1',true,now() FROM latency_probes WHERE name='SECONDARY'`)
	check(true, false, true, false)
	exec(`UPDATE route_quality SET measured_at=now()-interval '30 days'; UPDATE urltest_results SET assigned_at=now()-interval '2 days' WHERE ip='192.0.2.1'`)
	check(true, false, true, false)
	claim(tokens[0], 0)
	for _, valid := range []bool{false, true} {
		if err := json.Unmarshal([]byte(call("claim?quality=entry", tokens[0], nil, 200)), &entryTask); err != nil || len(entryTask.Targets) != 1 || !entryTask.Targets[0].Quality {
			t.Fatal(err, entryTask)
		}
		sample := URLTestSample{IP: "192.0.2.1", Quality: &QualityMeasurements{Pairs: make([]QualityPair, 5), Failures: &QualityFailures{NoReply: 3, URLTest: 2}}}
		if valid {
			sample.Quality = &QualityMeasurements{HTTP204: true, Pairs: measurements.Pairs}
		}
		call("results?quality=entry", tokens[0], URLTestReport{entryTask.Batch, []URLTestSample{sample}}, 200)
		if !valid {
			exec(`UPDATE urltest_results SET assigned_at=now()-interval '31 minutes' WHERE ip='192.0.2.1'`)
			var retry URLTestTask
			if err := json.Unmarshal([]byte(call("claim?quality=entry", tokens[0], nil, 200)), &retry); err != nil || len(retry.Targets) != 0 {
				t.Fatal("zero pairs retried too early", err, retry)
			}
		}
		check(true, valid, true, valid)
		exec(`UPDATE urltest_results SET assigned_at=now()-interval '2 days' WHERE ip='192.0.2.1'`)
	}
	var pending bool
	if err := app.db.QueryRow(ctx, `SELECT recheck_requested OR measured_at<now()-interval '1 day' FROM route_quality`).Scan(&pending); err != nil || pending {
		t.Fatal(err, pending)
	}
	exec(`UPDATE route_quality SET measured_at=measured_at+interval '1 second'`)
	check(true, false, true, false)
	exec(`UPDATE route_quality SET measured_at=http_204_at`)
	check(true, true, true, true)
	exec(`UPDATE route_quality SET downloads=0,speed_mib_s=NULL`)
	var before, after string
	snapshot := func(dest *string) {
		if err := app.db.QueryRow(ctx, `SELECT (to_jsonb(q)-'downloads'-'speed_mib_s')::text FROM route_quality q`).Scan(dest); err != nil {
			t.Fatal(err)
		}
	}
	snapshot(&before)
	speedClaim := func(query string, n int) URLTestTask {
		var task URLTestTask
		if err := json.Unmarshal([]byte(call("claim?quality=entry"+query, tokens[0], nil, 200)), &task); err != nil || len(task.Targets) != n || n == 1 && !task.Targets[0].SpeedOnly {
			t.Fatal(err, task)
		}
		return task
	}
	speedClaim("", 0)
	for _, success := range []bool{false, true} {
		task := speedClaim("&speed=only", 1)
		speedClaim("&speed=1", 0)
		m := &QualityMeasurements{SpeedOnly: true, Speeds: []float64{0, 0, 0}, Attempts: []downloadAttempt{{Source: "cloudflare", Status: 429, Reason: "http"}}}
		if success {
			m.Speeds = []float64{9, 3, 6}
		}
		report := URLTestReport{task.Batch, []URLTestSample{{IP: "192.0.2.1", Quality: m}}}
		call("results?quality=entry&speed=only", tokens[0], report, 200)
		call("results?quality=entry&speed=only", tokens[0], report, 409)
		speedClaim("&speed=1", 0)
		if !success {
			exec(`UPDATE urltest_results SET last_quality_attempt=last_quality_attempt-'speed_only'-'attempts' WHERE ip='192.0.2.1'`)
		}
	}
	snapshot(&after)
	var ok bool
	if err := app.db.QueryRow(ctx, `SELECT q.downloads=3 AND q.speed_mib_s=6 AND u.last_quality_attempt->'attempts'->0->>'status'='429' FROM route_quality q JOIN urltest_results u USING(probe_id,ip)`).Scan(&ok); err != nil || !ok || before != after {
		t.Fatal(err, ok, before, after)
	}
	exec(`INSERT INTO latency_probe_results(probe_id,ip,success,checked_at) SELECT id,'192.0.2.1',false,now() FROM latency_probes WHERE name='SECONDARY'`)
	check(true, true, true, true)
	exec(`UPDATE route_quality SET measured_at=now()-interval '30 days',http_204_at=now()-interval '30 days';
 DELETE FROM latency_probe_results; UPDATE latency_probes SET last_seen=now()-interval '1 day'`)
	check(true, true, true, true)
	speedClaim("", 0)
	exec(`UPDATE node_ip_health SET status='failed' WHERE ip='192.0.2.1'`)
	check(false, false, true, true)
	exec(`UPDATE node_ip_health SET status='passed',checked_at=now()-interval '16 minutes' WHERE ip='192.0.2.1';
 UPDATE ip_health_recovery SET checked_at=now()-interval '16 minutes' WHERE ip='192.0.2.1'`)
	check(false, false, true, true)
	verifyPoolFixture(t, app.db)
	check(true, true, true, true)
	speedClaim("", 0)
	exec(`UPDATE node_test_samples SET share_uri=share_uri||'&serviceName=new' WHERE name='hk'`)
	if got := call("?country=HK", "", nil, 200); strings.Contains(got, "192.0.2.1") {
		t.Fatal(got)
	}
	claim(tokens[0], 2)
	t.Setenv("URLTEST_QUALITY_ENTRY", "")
	exec(`INSERT INTO available_ip_snapshot(ip,country)
 SELECT ('192.0.2.'||i)::inet,'HK' FROM generate_series(10,15) i;
 INSERT INTO available_ip_snapshot(ip,country) VALUES ('10.0.0.1','HK');
 INSERT INTO ip_blacklist(ip) VALUES ('192.0.2.15');
 INSERT INTO urltest_results(probe_id,ip,country,node_hash,assigned_at,measured_at,ping_ms,urltest_ms)
 SELECT u.probe_id,s.ip,u.country,u.node_hash,now(),now(),20,30
 FROM (SELECT * FROM urltest_results WHERE ip='192.0.2.1' LIMIT 1) u
 CROSS JOIN available_ip_snapshot s WHERE s.ip IN ('192.0.2.13','192.0.2.14');
 UPDATE available_ip_snapshot SET provider='DMIT',asn='AS906' WHERE ip='192.0.2.13'`)
	verifyPreferredPool(t, app)
	app.publishedNodesPath = filepath.Join(t.TempDir(), "nodes.json")
	nodes := map[string]map[string]string{}
	for _, code := range []string{"HK", "JP", "SG", "GB", "US"} {
		nodes[code] = map[string]string{"telecom": "192.0.2.14", "unicom": "192.0.2.13"}
	}
	publishedJSON, err := json.Marshal(map[string]any{"verified_at": "2026-12-14T08:00:00Z", "nodes": map[string]any{"vless": nodes}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(app.publishedNodesPath, publishedJSON, 0600); err != nil {
		t.Fatal(err)
	}
	if got := call("?published=1", "", nil, 200); !strings.Contains(got, `"provider":"DMIT"`) || !strings.Contains(got, `"asn":"AS906"`) {
		t.Fatal("missing unprofiled subscription metadata", got)
	}
	poolClaim := func(query string, count int) URLTestTask {
		t.Helper()
		var task URLTestTask
		if err := json.Unmarshal([]byte(call("claim?quality=pool"+query, tokens[0], nil, 200)), &task); err != nil || len(task.Targets) != count {
			t.Fatal(err, task)
		}
		for _, target := range task.Targets {
			if !target.Quality || target.SpeedOnly != (query != "") || target.IP == "10.0.0.1" || target.IP == "192.0.2.15" {
				t.Fatal(target)
			}
		}
		return task
	}
	poolClaim("&speed=only", 0)
	first := poolClaim("", 4)
	if first.Targets[0].IP != nodes["HK"]["telecom"] {
		t.Fatal("published telecom IP should be first", first.Targets)
	}
	report = URLTestReport{Batch: first.Batch}
	for _, target := range first.Targets {
		report.Samples = append(report.Samples, URLTestSample{IP: target.IP, Quality: &QualityMeasurements{HTTP204: true, Pairs: measurements.Pairs}})
	}
	call("results?quality=pool", tokens[0], report, 200)
	if got := call("?country=HK", "", nil, 200); strings.Count(got, `"downloads":0`) != 4 {
		t.Fatal(got)
	}
	download := poolClaim("&speed=only", 1)
	poolClaim("&speed=only", 0)
	second := poolClaim("", 1)
	if second.Targets[0].IP != nodes["HK"]["unicom"] {
		t.Fatal("expected remaining unicom IP", second.Targets)
	}
	missed := URLTestSample{IP: second.Targets[0].IP, Quality: &QualityMeasurements{Pairs: make([]QualityPair, 5)}}
	call("results?quality=pool", tokens[0], URLTestReport{second.Batch, []URLTestSample{missed}}, 200)
	// Only the ordinary result is online. It cannot substitute for a verified profile.
	exec(`UPDATE node_ip_health SET status='failed' WHERE ip<>'192.0.2.13'`)
	if got := call("?country=HK", "", nil, 200); !strings.Contains(got, `"telecom":[]`) {
		t.Fatal("ordinary delay must not replace missing 204 evidence", got)
	}
	poolClaim("", 0)
	poolClaim("&speed=only", 0)
	verifyPoolFixture(t, app.db)
	poolClaim("", 0)
	failure := URLTestSample{IP: download.Targets[0].IP, Quality: &QualityMeasurements{SpeedOnly: true, Speeds: []float64{0, 0, 0}}}
	call("results?quality=pool&speed=only", tokens[0], URLTestReport{download.Batch, []URLTestSample{failure}}, 200)
	if next := poolClaim("&speed=only", 1); next.Targets[0].IP == failure.IP {
		t.Fatal("repeated failed download")
	}
	if got := call("?country=HK", "", nil, 200); strings.Count(got, `"downloads":0`) != 4 {
		t.Fatal(got)
	}
	t.Setenv("URLTEST_NODES", "")
	claim(tokens[0], 0)
	call("?", "", nil, 503)
}

func TestEntryQuality(t *testing.T) {
	measurements := QualityMeasurements{Pairs: []QualityPair{{10, 20}, {20, 40}, {30, 60}, {}, {}}, Speeds: []float64{0, 0, 0}}
	if got, ok := measurements.summarize(); !ok || got.Downloads != 0 || got.Paired != 3 || got.Gap50 != 20 {
		t.Fatal(got)
	}
	measurements.Pairs[2] = QualityPair{}
	if _, ok := measurements.summarize(); ok {
		t.Fatal("downloads with insufficient pairs")
	}
	measurements.Speeds = nil
	if got, ok := measurements.summarize(); !ok || got.Paired != 2 {
		t.Fatal(got)
	}
	measurements.Pairs = measurements.Pairs[:4]
	if _, ok := measurements.summarize(); ok {
		t.Fatal("short report")
	}
	node := vmessFixture("hk.example.org")
	count := 0
	if _, err := MeasureEntryQuality(netip.MustParseAddr("10.0.0.1"), node, "", "", nil); err == nil {
		t.Fatal("accepted private entry")
	}
	got, err := MeasureEntryQuality(netip.MustParseAddr("192.0.2.1"), node, "", "", func() (float64, bool, error) {
		count++
		if count == 1 {
			return 0, false, context.Canceled
		}
		return 0, false, nil
	})
	if err != nil || count != 5 || len(got.Speeds) != 0 || *got.Failures != (QualityFailures{Probe: 1, NoReply: 4}) {
		t.Fatal(count, err)
	}
	if _, valid := got.summarize(); !valid {
		t.Fatal("valid failure counts rejected")
	}
	for _, failures := range []QualityFailures{{NoReply: 4}, {Probe: -1, NoReply: 4, URLTest: 2}, {URLTest: 6}} {
		got.Failures = &failures
		if _, valid := got.summarize(); valid {
			t.Fatal("invalid failure counts accepted", failures)
		}
	}
}

func TestPreferredScoreBalancesLatencyGapAndFailures(t *testing.T) {
	app := paginationApp(t)
	var best string
	if err := app.db.QueryRow(context.Background(), `
 SELECT name FROM (VALUES
 ('many failures',70.,90.,40.,3),
 ('large gap',60.,300.,240.,5),
 ('all slow',500.,510.,10.,5),
 ('balanced',62.,150.,88.,5)
 ) q(name,ping_p95_ms,urltest_p95_ms,gap_p95_ms,paired)
 ORDER BY `+qualityScoreSQL+` LIMIT 1`).Scan(&best); err != nil || best != "balanced" {
		t.Fatal(best, err)
	}
}

func verifyPreferredPool(t *testing.T, a *app) {
	t.Helper()
	if _, err := a.db.Exec(context.Background(), `INSERT INTO nodes(name,address,port,share_uri)
 SELECT 'preferred-fixture','fixture.invalid',443,'vless://test@fixture.invalid:443?security=tls&type=grpc'
 WHERE NOT EXISTS(SELECT FROM nodes WHERE name='preferred-fixture');
 INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
 SELECT 'grpc',s.ip,true,20,now(),md5(n.share_uri),'{"status":"passed"}'
 FROM available_ip_snapshot s CROSS JOIN nodes n WHERE n.name='preferred-fixture'
 ON CONFLICT(protocol,ip) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	verifyPoolFixture(t, a.db)
}

func TestPreferredProfilesSkipRepeatMeasurements(t *testing.T) {
	app := paginationApp(t)
	ctx := context.Background()
	token := strings.Repeat("x", 40)
	for _, line := range []string{"PRIMARY", "SECONDARY"} {
		var id string
		if err := app.db.QueryRow(ctx, "INSERT INTO latency_probes(name,token_hash) VALUES($1,$2) RETURNING id::text",
			line, probeTokenHash(token+line)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PING_TIER_"+line+"_PROBE_ID", id)
	}
	t.Setenv("URLTEST_NODES", `{"HK":"hk.example.org"}`)
	if _, err := app.db.Exec(ctx, `
 INSERT INTO node_test_samples(name,share_uri)
 VALUES('hk','vless://test@hk.example.org:443?type=grpc&security=tls&sni=hk.example.org');
 INSERT INTO available_ip_snapshot(ip,country)
 SELECT ('203.0.114.'||x)::inet,'HK' FROM generate_series(1,12) x;
 INSERT INTO route_quality(probe_id,ip,protocol,node_hash,measured_at,http_204_at,
 paired,ping_p50_ms,ping_p95_ms,urltest_p50_ms,urltest_p95_ms,gap_p50_ms,gap_p95_ms,downloads)
 SELECT p.id,s.ip,'vless',n.config_hash,now()-interval '25 hours',now()-interval '25 hours',
 5,20,25,30,50+(s.ip-'203.0.114.0'::inet),10,25,0
 FROM latency_probes p CROSS JOIN available_ip_snapshot s CROSS JOIN node_proxy_samples n
 WHERE p.name='SECONDARY'`); err != nil {
		t.Fatal(err)
	}
	verifyPreferredPool(t, app)
	app.publishedNodesPath = filepath.Join(t.TempDir(), "published.json")
	if err := os.WriteFile(app.publishedNodesPath, []byte(`{"verified_at":"2026-12-14T08:00:00Z","nodes":{"vless":{"HK":{"telecom":"203.0.114.10"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	claimFor := func(line, protocol string, n int) []URLTestTarget {
		t.Helper()
		req := httptest.NewRequest("POST", "/probe-agent/urltest/claim?quality=pool&protocol="+protocol, nil)
		req.Header.Set("Authorization", "Bearer "+token+line)
		w := httptest.NewRecorder()
		app.InternalHandler().ServeHTTP(w, req)
		var task URLTestTask
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &task) != nil || len(task.Targets) != n {
			t.Fatal(w.Code, w.Body.String())
		}
		return task.Targets
	}
	claim := func(n int) []URLTestTarget { return claimFor("SECONDARY", "vless", n) }
	t.Setenv("URLTEST_VMESS_NODES", `{"HK":"`+vmessFixture("hk.example.org")+`"}`)
	claimFor("SECONDARY", "vmess", 4)
	claimFor("PRIMARY", "vless", 4)
	for _, policy := range []string{"0", "1"} {
		t.Setenv("PREFERRED_POLICY_V2", policy)
		claim(0)
	}
	for _, line := range []string{"SECONDARY", "PRIMARY"} {
		req := httptest.NewRequest("GET", "/probe-agent/targets", nil)
		req.Header.Set("Authorization", "Bearer "+token+line)
		w := httptest.NewRecorder()
		app.InternalHandler().ServeHTTP(w, req)
		var response struct{ IPs []string }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.IPs == nil ||
			(line == "SECONDARY" && len(response.IPs) != 0) || (line == "PRIMARY" && len(response.IPs) != 12) {
			t.Fatal(line, w.Code, w.Body.String())
		}
	}
	if _, err := app.db.Exec(ctx, `UPDATE route_quality SET http_204_at=NULL WHERE ip IN ('203.0.114.10','203.0.114.1','203.0.114.2','203.0.114.3')`); err != nil {
		t.Fatal(err)
	}
	targets := claim(4)
	for i, ip := range []string{"203.0.114.10", "203.0.114.1", "203.0.114.2", "203.0.114.3"} {
		if targets[i].IP != ip || !targets[i].Quality {
			t.Fatal(targets)
		}
	}
	claim(0)
	if _, err := app.db.Exec(ctx, `UPDATE route_quality SET recheck_requested=true WHERE ip='203.0.114.12';
 UPDATE node_ip_health SET status='failed' WHERE ip='203.0.114.12'`); err != nil {
		t.Fatal(err)
	}
	claim(0)
	verifyPoolFixture(t, app.db)
	if targets := claim(1); targets[0].IP != "203.0.114.12" {
		t.Fatal(targets)
	}
}
