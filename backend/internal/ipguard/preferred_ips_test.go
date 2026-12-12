package ipguard

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

func TestPreferredRanking(t *testing.T) {
	scores := preferredScores{
		telecom: map[string]float64{"a": 45, "b": 61, "c": 45},
		unicom:  map[string]float64{"a": 88, "b": 60, "d": 55},
	}
	want := map[string][]string{"telecom": {"a", "c", "b"}, "unicom": {"d", "b", "a"}, "all": {"b", "a"}}
	if got := scores.lists(); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func vmessFixture(host string) string {
	return "vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"ps":"test","add":"example.org","id":"01234567-89ab-4cde-8123-456789abcdef","net":"ws","tls":"tls","host":"`+host+`","path":"/ws","port":"443"}`))
}

func TestVMessProbe(t *testing.T) {
	if _, err := NewURLTestProbe(vmessFixture(""), ""); err == nil {
		t.Fatal("missing WS host")
	}
	factory, err := NewURLTestProbe(vmessFixture("hk.example.org"), "")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := factory(netip.MustParseAddr("192.0.2.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	if proxy.Addr() != "192.0.2.1:443" {
		t.Fatal(proxy.Addr())
	}
}

func TestPreferredWorkflow(t *testing.T) {
	app := paginationApp(t)
	handler := app.InternalHandler()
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
		{"1.1.1.1", 43, 63}, {"1.1.1.2", 51, 56}, {"1.1.1.3", 200, 260},
		{"1.1.1.4", 160, 290}, {"1.1.1.5", 80, 121},
	}}
	call("results", tokens[2], report, 403)
	call("results", tokens[1], report, 409)
	call("results", tokens[0], report, 200)
	call("results", tokens[0], report, 409)
	report.Batch = cu.Batch
	report.Samples[1] = URLTestSample{"1.1.1.2", 40, 50}
	report.Samples[3] = URLTestSample{"1.1.1.4", 0, 0}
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
		vmess := URLTestReport{task.Batch, []URLTestSample{{"1.1.1.1", 50, 251 - index}, {"1.1.1.2", 50, 250}}}
		call("results", token, vmess, 409)
		call("results?protocol=vmess", token, vmess, 200)
	}
	if got := call("?protocol=vmess", "", nil, 200); !strings.Contains(got, `"HK":{"all":["1.1.1.2"],"telecom":["1.1.1.2"],"unicom":["1.1.1.1","1.1.1.2"]}`) || strings.Contains(got, "vmess://") {
		t.Fatal(got)
	}
	t.Setenv("URLTEST_VMESS_NODES", `{"HK":"`+vmessFixture("new.example.org")+`"}`)
	if got := call("?protocol=vmess", "", nil, 200); strings.Contains(got, "1.1.1.") {
		t.Fatal(got)
	}
	result := call("?", "", nil, 200)
	for _, expected := range []string{`"HK":{"all":["1.1.1.1"],"telecom":["1.1.1.1"],"unicom":["1.1.1.2","1.1.1.1"]}`,
		`"GB":{"all":["1.1.1.3"]`, `"US":{"all":[],"telecom":["1.1.1.4"],"unicom":[]}`, `"SG":{"all":[],"telecom":[],"unicom":[]}`} {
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
	stale := URLTestReport{changed.Batch, []URLTestSample{{"1.1.1.3", 200, 260}}}
	call("results", tokens[0], stale, 409)
	stale.Batch = claim(tokens[0], 1).Batch
	call("results", tokens[0], stale, 200)
	exec(`UPDATE urltest_results SET assigned_at=now()-interval '31 minutes' WHERE ip='1.1.1.1'`)
	next := claim(tokens[0], 1)
	call("results", tokens[0], URLTestReport{next.Batch, []URLTestSample{{"1.1.1.1", 0, 0}}}, 200)
	if got := call("?country=HK", "", nil, 200); !strings.Contains(got, `"all":[],"telecom":[]`) {
		t.Fatal(got)
	}
	exec(`INSERT INTO ip_blacklist(ip) VALUES('1.1.1.1');
 DELETE FROM available_ip_snapshot WHERE ip='1.1.1.2';
 UPDATE urltest_results SET measured_at=now()-interval '25 hours' WHERE country='GB';
 UPDATE node_test_samples SET enabled=false WHERE name='us'`)
	if got := call("?", "", nil, 200); strings.Contains(got, "1.1.1.") {
		t.Fatal(got)
	}
	t.Setenv("URLTEST_NODES", "")
	claim(tokens[0], 0)
	call("?", "", nil, 503)
}
